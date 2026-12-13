package seeder

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xssnick/tonutils-go/tvm/cell"

	"github.com/Aloeidae/ton-pages/internal/bag"
	"github.com/Aloeidae/ton-pages/internal/pinner"
)

type mockSwarmHandle struct {
	adnlID     string
	listenAddr string
	uploaded   uint64
	peers      int
	closed     atomic.Bool
}

func (m *mockSwarmHandle) ADNLID() string       { return m.adnlID }
func (m *mockSwarmHandle) ListenAddr() string   { return m.listenAddr }
func (m *mockSwarmHandle) Stats() (uint64, int) { return m.uploaded, m.peers }
func (m *mockSwarmHandle) Close()               { m.closed.Store(true) }

type scriptedSyncChecker struct {
	mu      sync.Mutex
	scripts map[string][]ProviderSyncStatus
	calls   map[string]int
}

func (s *scriptedSyncChecker) CheckProvider(_ context.Context, _ string, _ int64, provider string) ProviderSyncStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.calls == nil {
		s.calls = make(map[string]int)
	}
	idx := s.calls[provider]
	s.calls[provider] = idx + 1
	seq := s.scripts[provider]
	if len(seq) == 0 {
		return ProviderSyncStatus{Provider: provider, Status: "unknown"}
	}
	if idx >= len(seq) {
		return seq[len(seq)-1]
	}
	return seq[idx]
}

func packTestBag(t *testing.T) (string, *bag.Manifest) {
	t.Helper()
	siteDir := t.TempDir()
	bagDir := filepath.Join(t.TempDir(), "bag")

	if err := os.WriteFile(filepath.Join(siteDir, "index.html"), []byte("<!doctype html><h1>Seeder Test</h1>"), 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}
	// Create multi-piece asset so multiple TON Storage pieces are verified.
	blob := bytes.Repeat([]byte("ton-storage-seed-data-"), 4096)
	if err := os.WriteFile(filepath.Join(siteDir, "bundle.bin"), blob, 0o644); err != nil {
		t.Fatalf("write blob: %v", err)
	}

	m, err := bag.Pack(bag.PackOptions{
		SourceDir: siteDir,
		OutDir:    bagDir,
		ChunkSize: 16 * 1024,
	})
	if err != nil {
		t.Fatalf("pack test bag: %v", err)
	}
	return bagDir, m
}

func TestLoadPackedBagServesVerifiedPieces(t *testing.T) {
	bagDir, m := packTestBag(t)

	loaded, err := LoadPackedBag(bagDir, nil)
	if err != nil {
		t.Fatalf("LoadPackedBag: %v", err)
	}
	if !loaded.Torrent.IsCompleted() {
		t.Fatalf("expected loaded torrent to report completed")
	}
	if got := loaded.Store.GetTorrentByOverlay(loaded.OverlayID); got != loaded.Torrent {
		t.Fatalf("overlay lookup did not return loaded torrent")
	}

	if err := loaded.Torrent.Start(true, false, false); err != nil {
		t.Fatalf("Start torrent: %v", err)
	}
	defer func() {
		loaded.Torrent.Stop()
		loaded.Torrent.Wait()
	}()

	piecesNum := loaded.Torrent.Info.PiecesNum()
	if int64(piecesNum) != m.ChunkCount || piecesNum < 2 {
		t.Fatalf("unexpected piece count: got %d, manifest=%d", piecesNum, m.ChunkCount)
	}

	for i := uint32(0); i < piecesNum; i++ {
		piece, err := loaded.Torrent.GetPiece(i)
		if err != nil {
			t.Fatalf("GetPiece(%d): %v", i, err)
		}
		proofCell, err := cell.FromBOC(piece.Proof)
		if err != nil {
			t.Fatalf("parse piece %d proof boc: %v", i, err)
		}
		if err := bag.VerifyTONMerkleProof(loaded.Torrent.Info.RootHash, proofCell, i, piecesNum, piece.Data); err != nil {
			t.Fatalf("verify piece %d proof: %v", i, err)
		}
	}
}

func TestRunnerUntilSyncedExitsEarlyOnTransition(t *testing.T) {
	bagDir, m := packTestBag(t)
	handle := &mockSwarmHandle{
		adnlID:     strings.Repeat("ab", 32),
		listenAddr: "127.0.0.1:17777",
		uploaded:   uint64(m.TotalSize),
		peers:      2,
	}

	checker := &scriptedSyncChecker{
		scripts: map[string][]ProviderSyncStatus{
			"p1": {
				{Provider: "p1", Status: "downloading", DownloadedBytes: 0, TotalBytes: m.TotalSize, ProgressPercent: 0, Synced: false},
				{Provider: "p1", Status: "downloading", DownloadedBytes: m.TotalSize / 2, TotalBytes: m.TotalSize, ProgressPercent: 50, Synced: false},
				{Provider: "p1", Status: "active", DownloadedBytes: m.TotalSize, TotalBytes: m.TotalSize, ProgressPercent: 100, Synced: true},
			},
			"p2": {
				{Provider: "p2", Status: "downloading", DownloadedBytes: 0, TotalBytes: m.TotalSize, ProgressPercent: 0, Synced: false},
				{Provider: "p2", Status: "active", DownloadedBytes: m.TotalSize, TotalBytes: m.TotalSize, ProgressPercent: 100, Synced: true},
			},
		},
	}

	runner := &Runner{
		StartSwarm: func(_ context.Context, dir, _ string, _ string) (SwarmHandle, *LoadedBag, error) {
			loaded, err := LoadPackedBag(dir, nil)
			if err != nil {
				return nil, nil, err
			}
			return handle, loaded, nil
		},
		SyncChecker: checker,
	}

	res, err := runner.Run(context.Background(), Options{
		BagDir:       bagDir,
		ListenAddr:   ":0",
		Duration:     5 * time.Second,
		UntilSynced:  true,
		Providers:    []string{"p1", "p2"},
		MinReplicas:  2,
		PollInterval: 15 * time.Millisecond,
		Timeout:      1 * time.Second,
	})
	if err != nil {
		t.Fatalf("expected clean sync exit, got error: %v", err)
	}
	if !res.Synced || res.SyncedReplicas != 2 || res.StopReason != "synced" {
		t.Fatalf("unexpected sync result: %+v", res)
	}
	if res.PollCount != 3 {
		t.Fatalf("expected 3 polls for 0%% -> 50%% -> 100%% transition, got %d", res.PollCount)
	}
	if !handle.closed.Load() {
		t.Fatalf("expected swarm handle to be closed on exit")
	}
}

func TestRunnerUntilSyncedTimeoutReturnsError(t *testing.T) {
	bagDir, m := packTestBag(t)
	handle := &mockSwarmHandle{
		adnlID:     strings.Repeat("cd", 32),
		listenAddr: ":0",
	}

	checker := &scriptedSyncChecker{
		scripts: map[string][]ProviderSyncStatus{
			"p1": {
				{Provider: "p1", Status: "downloading", DownloadedBytes: m.TotalSize / 4, TotalBytes: m.TotalSize, ProgressPercent: 25, Synced: false},
			},
		},
	}

	runner := &Runner{
		StartSwarm: func(_ context.Context, dir, _ string, _ string) (SwarmHandle, *LoadedBag, error) {
			loaded, err := LoadPackedBag(dir, nil)
			if err != nil {
				return nil, nil, err
			}
			return handle, loaded, nil
		},
		SyncChecker: checker,
	}

	res, err := runner.Run(context.Background(), Options{
		BagDir:       bagDir,
		Duration:     60 * time.Millisecond,
		UntilSynced:  true,
		Providers:    []string{"p1"},
		MinReplicas:  1,
		PollInterval: 20 * time.Millisecond,
	})
	if err == nil {
		t.Fatalf("expected timeout error when provider never syncs")
	}
	if res == nil || res.Synced || res.StopReason != "timeout" {
		t.Fatalf("unexpected timeout result: %+v", res)
	}
	if !handle.closed.Load() {
		t.Fatalf("expected swarm handle to be closed on timeout")
	}
}

func TestRunnerFixedDurationStopsCleanly(t *testing.T) {
	bagDir, _ := packTestBag(t)
	handle := &mockSwarmHandle{
		adnlID:     strings.Repeat("ef", 32),
		listenAddr: ":0",
	}

	runner := &Runner{
		StartSwarm: func(_ context.Context, dir, _ string, _ string) (SwarmHandle, *LoadedBag, error) {
			loaded, err := LoadPackedBag(dir, nil)
			if err != nil {
				return nil, nil, err
			}
			return handle, loaded, nil
		},
	}

	res, err := runner.Run(context.Background(), Options{
		BagDir:   bagDir,
		Duration: 30 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("fixed duration seed failed: %v", err)
	}
	if res.StopReason != "duration_elapsed" || res.UntilSynced {
		t.Fatalf("unexpected fixed duration result: %+v", res)
	}
	if !handle.closed.Load() {
		t.Fatalf("expected swarm handle to be closed")
	}
}

func TestDefaultHTTPProviderSyncTransition(t *testing.T) {
	bagDir, m := packTestBag(t)
	var polls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := polls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		resp := pinner.BagRemoteStatus{
			BagID:      m.BagID,
			TotalBytes: m.TotalSize,
		}
		if n == 1 {
			resp.Status = "downloading"
			resp.DownloadedBytes = 0
		} else {
			resp.Status = "active"
			resp.DownloadedBytes = m.TotalSize
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	handle := &mockSwarmHandle{
		adnlID:     strings.Repeat("11", 32),
		listenAddr: ":0",
	}
	runner := &Runner{
		StartSwarm: func(_ context.Context, dir, _ string, _ string) (SwarmHandle, *LoadedBag, error) {
			loaded, err := LoadPackedBag(dir, nil)
			if err != nil {
				return nil, nil, err
			}
			return handle, loaded, nil
		},
	}

	res, err := runner.Run(context.Background(), Options{
		BagDir:       bagDir,
		Duration:     3 * time.Second,
		UntilSynced:  true,
		Providers:    []string{srv.URL},
		MinReplicas:  1,
		PollInterval: 15 * time.Millisecond,
		Timeout:      1 * time.Second,
	})
	if err != nil {
		t.Fatalf("expected HTTP provider sync transition to succeed: %v", err)
	}
	if !res.Synced || res.PollCount < 2 || len(res.Providers) != 1 || res.Providers[0].ProgressPercent != 100 {
		t.Fatalf("unexpected HTTP sync result: %+v", res)
	}
}

func TestResolvePublicIP(t *testing.T) {
	ip, err := ResolvePublicIP(":0", "203.0.113.10")
	if err != nil || ip == nil || ip.String() != "203.0.113.10" {
		t.Fatalf("expected explicit public IP, got ip=%v err=%v", ip, err)
	}
	ip, err = ResolvePublicIP("203.0.113.20:3333", "")
	if err != nil || ip == nil || ip.String() != "203.0.113.20" {
		t.Fatalf("expected listen public IP, got ip=%v err=%v", ip, err)
	}
	ip, err = ResolvePublicIP(":0", "")
	if err != nil || ip != nil {
		t.Fatalf("expected nil public IP for :0 (NAT outbound), got ip=%v err=%v", ip, err)
	}
	ip, err = ResolvePublicIP("127.0.0.1:3333", "")
	if err != nil || ip != nil {
		t.Fatalf("expected nil public IP for loopback, got ip=%v err=%v", ip, err)
	}
	if _, err := ResolvePublicIP(":0", "not-an-ip"); err == nil {
		t.Fatalf("expected error for invalid --public-ip")
	}
	if _, err := ResolvePublicIP(":0", "0.0.0.0"); err == nil {
		t.Fatalf("expected error for unspecified --public-ip")
	}
}
