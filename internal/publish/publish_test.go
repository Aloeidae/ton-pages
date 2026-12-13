package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tonaddress "github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-storage-provider/pkg/transport"

	"github.com/Aloeidae/ton-pages/internal/dns"
	"github.com/Aloeidae/ton-pages/internal/pinner"
)

type fakeProviderTransport struct {
	synced atomic.Bool
}

func (f *fakeProviderTransport) GetStorageRates(_ context.Context, _ []byte, _ uint64) (*transport.StorageRatesResponse, error) {
	return &transport.StorageRatesResponse{
		Available:        true,
		RatePerMBDay:     tlb.FromNanoTON(big.NewInt(100_000)).Nano().Bytes(),
		MinBounty:        tlb.FromNanoTON(big.NewInt(10_000)).Nano().Bytes(),
		SpaceAvailableMB: 10000,
		MinSpan:          86400,
		MaxSpan:          86400 * 30,
	}, nil
}

func (f *fakeProviderTransport) RequestStorageInfo(_ context.Context, _ []byte, _ *tonaddress.Address, _ uint64) (*transport.StorageResponse, error) {
	if f.synced.Load() {
		return &transport.StorageResponse{Status: "active"}, nil
	}
	return &transport.StorageResponse{Status: "downloading"}, nil
}

func (f *fakeProviderTransport) Close() {}

func TestPublishWizardLifecycleAndPreview(t *testing.T) {
	tmp := t.TempDir()
	siteDir := filepath.Join(tmp, "site")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		t.Fatalf("mkdir site: %v", err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "index.html"), []byte("<h1>hello ton</h1>"), 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}

	key1 := strings.Repeat("11", 32)
	key2 := strings.Repeat("22", 32)
	fakeTx := &fakeProviderTransport{}
	var dnsUpdated atomic.Bool

	pub := New(Options{
		SourceDir:     siteDir,
		Domain:        "tendytiger.ton",
		StateDir:      filepath.Join(tmp, ".ton-pages"),
		Replicas:      2,
		SPA:           true,
		ListenAddr:    "127.0.0.1:0",
		PollInterval:  50 * time.Millisecond,
		DisableSeeder: true,
	})
	pub.DiscoverFn = func(_ context.Context, _ pinner.DiscoverOptions) ([]pinner.DiscoveredProvider, error) {
		return []pinner.DiscoveredProvider{
			{PubKey: key1, URI: "ton://" + key1, Uptime: 100, Rating: 33.5, Location: &pinner.ProviderLocation{CountryISO: "ES", City: "Malaga"}},
			{PubKey: key2, URI: "ton://" + key2, Uptime: 99.9, Rating: 33.4, Location: &pinner.ProviderLocation{CountryISO: "GB", City: "London"}},
		}, nil
	}
	pub.NewPinnerFn = func(timeout time.Duration) *pinner.Client {
		c := pinner.NewClient(timeout)
		c.TONTransport = fakeTx
		return c
	}
	pub.ResolveDNSFn = func(_ context.Context, domain string, _ dns.ResolveOptions) (*dns.ResolvedDomain, error) {
		rec := &dns.ResolvedDomain{
			Domain:     domain,
			NFTAddress: "EQDZPFA1gbVbZAw4iaVZfv-FKShfnfBx5Yy9iADdbAKhyyBK",
		}
		if dnsUpdated.Load() {
			rec.SiteBagID = pub.Snapshot().BagID
		}
		return rec, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := pub.Prepare(ctx); err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	baseURL, err := pub.Start(ctx)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer pub.Close(context.Background())

	// 1. Wizard HTML loads cleanly.
	resp, err := http.Get(baseURL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(bodyBytes), "ton-pages publish") {
		t.Fatalf("unexpected wizard HTML status=%d", resp.StatusCode)
	}

	// 2. Embedded bag preview serves packed index.html with X-Ton-Bag-Id header.
	prevResp, err := http.Get(baseURL + "/preview/")
	if err != nil {
		t.Fatalf("GET /preview/: %v", err)
	}
	prevBody, _ := io.ReadAll(prevResp.Body)
	prevResp.Body.Close()
	if prevResp.StatusCode != http.StatusOK || !strings.Contains(string(prevBody), "hello ton") {
		t.Fatalf("unexpected preview response status=%d body=%q", prevResp.StatusCode, string(prevBody))
	}
	if prevResp.Header.Get("X-Ton-Bag-Id") != pub.Snapshot().BagID {
		t.Fatalf("expected X-Ton-Bag-Id=%s got %q", pub.Snapshot().BagID, prevResp.Header.Get("X-Ton-Bag-Id"))
	}

	// 3. Initial state requires wallet connection before atomic bundle is built.
	snap := pub.Snapshot()
	if !snap.NeedsWallet || snap.Stage != "connect_wallet" {
		t.Fatalf("expected connect_wallet state, got stage=%s needs_wallet=%v", snap.Stage, snap.NeedsWallet)
	}
	if len(snap.Providers) != 2 {
		t.Fatalf("expected 2 providers, got %d", len(snap.Providers))
	}

	// 4. POST /api/prepare with owner wallet builds 3-message atomic TonConnect tx.
	prepBody, _ := json.Marshal(map[string]string{
		"owner_address": "UQDJU5mtg2lV7X5tapmwNlkXDPza081RDsOanpOKEQA7Y7NN",
	})
	prepResp, err := http.Post(baseURL+"/api/prepare", "application/json", bytes.NewReader(prepBody))
	if err != nil {
		t.Fatalf("POST /api/prepare: %v", err)
	}
	var prepared StateSnapshot
	if err := json.NewDecoder(prepResp.Body).Decode(&prepared); err != nil {
		t.Fatalf("decode prepare response: %v", err)
	}
	prepResp.Body.Close()
	if prepResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /api/prepare, got %d", prepResp.StatusCode)
	}
	if prepared.Stage != "ready_to_approve" || prepared.AtomicTx == nil || len(prepared.AtomicTx.Messages) != 3 {
		t.Fatalf("expected 3 atomic messages in ready_to_approve, got stage=%s tx=%+v", prepared.Stage, prepared.AtomicTx)
	}
	if prepared.AtomicTx.Messages[0].StateInit == "" {
		t.Fatal("expected stateInit on Storage Contract V1 message 0")
	}
	if !strings.HasPrefix(prepared.ManualLinks.SiteDNS, "ton://transfer/EQDZPFA1gbVbZAw4iaVZfv-FKShfnfBx5Yy9iADdbAKhyyBK") {
		t.Fatalf("unexpected site DNS link: %s", prepared.ManualLinks.SiteDNS)
	}

	// 5. Mark submitted and simulate providers syncing + DNS flipping live.
	subResp, err := http.Post(baseURL+"/api/submitted", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /api/submitted: %v", err)
	}
	subResp.Body.Close()

	fakeTx.synced.Store(true)
	dnsUpdated.Store(true)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cur := pub.Snapshot()
		if cur.Stage == "live" && cur.DNSLive && cur.SyncedReplicas == 2 {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	final := pub.Snapshot()
	t.Fatalf("expected stage=live, got stage=%s dns_live=%v synced=%d", final.Stage, final.DNSLive, final.SyncedReplicas)
}
