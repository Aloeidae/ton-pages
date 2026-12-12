package pinner

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aloeidae/ton-pages/internal/bag"
)

func buildTestBag(t *testing.T) (*bag.Manifest, string) {
	t.Helper()
	src := t.TempDir()
	out := filepath.Join(t.TempDir(), "bag")
	if err := os.WriteFile(filepath.Join(src, "index.html"), []byte("<h1>hello ton</h1>"), 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}
	m, err := bag.Pack(bag.PackOptions{SourceDir: src, OutDir: out})
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	return m, out
}

func TestPinPriceFilteringAndBackupSpillover(t *testing.T) {
	m, bagDir := buildTestBag(t)

	pCheapFail := NewMockProvider("p-fail", 100_000)
	pCheapFail.SetFailUpload(true)
	defer pCheapFail.Close()

	pGood1 := NewMockProvider("p-good-1", 200_000)
	defer pGood1.Close()

	pGood2 := NewMockProvider("p-good-2", 300_000)
	defer pGood2.Close()

	pExpensive := NewMockProvider("p-expensive", 5_000_000)
	defer pExpensive.Close()

	pUnhealthy := NewMockProvider("p-down", 50_000)
	pUnhealthy.SetHealthy(false)
	defer pUnhealthy.Close()

	client := NewClient(5 * time.Second)
	res, err := client.Pin(context.Background(), PinOptions{
		BagID:           m.BagID,
		BagDir:          bagDir,
		TotalSize:       m.TotalSize,
		ChunkCount:      m.ChunkCount,
		HeaderHash:      m.HeaderHash,
		Providers:       []string{pCheapFail.URL(), pGood1.URL(), pGood2.URL(), pExpensive.URL(), pUnhealthy.URL()},
		Replicas:        2,
		MaxPriceNanoton: 20_000_000,
		LeaseDays:       30,
	})
	if err != nil {
		t.Fatalf("pin failed: %v", err)
	}
	if len(res.Leases) != 2 {
		t.Fatalf("expected 2 leases, got %d", len(res.Leases))
	}
	if len(res.Failures) != 1 {
		t.Fatalf("expected 1 spillover failure, got %d", len(res.Failures))
	}
	if !pGood1.HasBag(m.BagID) || !pGood2.HasBag(m.BagID) {
		t.Fatalf("expected both healthy affordable providers to hold bag")
	}
	if pExpensive.HasBag(m.BagID) {
		t.Fatalf("expensive provider should have been filtered out")
	}
}

func TestPinDryRunAndQuorumErrors(t *testing.T) {
	m, bagDir := buildTestBag(t)

	p1 := NewMockProvider("p1", 100_000)
	defer p1.Close()
	p2 := NewMockProvider("p2", 200_000)
	defer p2.Close()

	client := NewClient(5 * time.Second)
	dryRes, err := client.Pin(context.Background(), PinOptions{
		BagID:     m.BagID,
		BagDir:    bagDir,
		TotalSize: m.TotalSize,
		Providers: []string{p2.URL(), p1.URL()},
		Replicas:  2,
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("dry-run pin failed: %v", err)
	}
	if !dryRes.DryRun || len(dryRes.Selected) != 2 {
		t.Fatalf("unexpected dry-run result: %+v", dryRes)
	}
	if dryRes.Selected[0] != p1.URL() {
		t.Fatalf("expected cheapest provider first, got %v", dryRes.Selected)
	}
	if p1.HasBag(m.BagID) || p2.HasBag(m.BagID) {
		t.Fatalf("dry-run should not upload bag")
	}

	pTamper := NewMockProvider("p-tamper", 100_000)
	pTamper.TamperBagID = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	defer pTamper.Close()

	_, err = client.Pin(context.Background(), PinOptions{
		BagID:     m.BagID,
		BagDir:    bagDir,
		TotalSize: m.TotalSize,
		Providers: []string{p1.URL(), pTamper.URL()},
		Replicas:  2,
	})
	if err == nil {
		t.Fatalf("expected quorum error when provider returns mismatched bag_id")
	}
}

func TestStateAndStatusHealthChecks(t *testing.T) {
	m, bagDir := buildTestBag(t)

	p1 := NewMockProvider("p1", 100_000)
	defer p1.Close()
	p2 := NewMockProvider("p2", 100_000)
	defer p2.Close()

	client := NewClient(5 * time.Second)
	res, err := client.Pin(context.Background(), PinOptions{
		BagID:      m.BagID,
		BagDir:     bagDir,
		TotalSize:  m.TotalSize,
		ChunkCount: m.ChunkCount,
		Providers:  []string{p1.URL(), p2.URL()},
		Replicas:   2,
		LeaseDays:  30,
	})
	if err != nil {
		t.Fatalf("pin: %v", err)
	}

	statePath := filepath.Join(t.TempDir(), "state.json")
	st := NewState()
	st.UpsertBag(m.BagID, "app.ton", m.TotalSize, m.ChunkCount, res.Leases, time.Now().UTC().Unix())
	if err := SaveState(statePath, st); err != nil {
		t.Fatalf("save state: %v", err)
	}

	loaded, err := LoadState(statePath)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}

	report := client.CheckStatus(context.Background(), loaded, StatusOptions{
		MinReplicas: 2,
		RenewBefore: 72 * time.Hour,
	})
	if !report.Healthy || report.HealthyBags != 1 || report.DegradedBags != 0 {
		t.Fatalf("expected healthy status, got %+v", report)
	}

	p2.SetBagExpiry(m.BagID, time.Now().UTC().Add(12*time.Hour).Unix())
	expiringReport := client.CheckStatus(context.Background(), loaded, StatusOptions{
		MinReplicas: 2,
		RenewBefore: 72 * time.Hour,
	})
	if expiringReport.Healthy || expiringReport.ExpiringBags != 1 {
		t.Fatalf("expected expiring lease warning, got %+v", expiringReport)
	}

	p2.SetHealthy(false)
	degradedReport := client.CheckStatus(context.Background(), loaded, StatusOptions{
		MinReplicas: 2,
		RenewBefore: 72 * time.Hour,
	})
	if degradedReport.Healthy || degradedReport.DegradedBags != 1 {
		t.Fatalf("expected degraded status when replica offline, got %+v", degradedReport)
	}
}
