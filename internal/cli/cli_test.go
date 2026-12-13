package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tonaddress "github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-storage-provider/pkg/transport"

	"github.com/Aloeidae/ton-pages/internal/bag"
	"github.com/Aloeidae/ton-pages/internal/dns"
	"github.com/Aloeidae/ton-pages/internal/pinner"
	"github.com/Aloeidae/ton-pages/internal/seeder"
	"github.com/Aloeidae/ton-pages/internal/verify"
)

func execCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestDeployHistoryRollbackVerifyAndStatusPipeline(t *testing.T) {
	p1 := pinner.NewMockProvider("prov-1", 100_000)
	defer p1.Close()
	p2 := pinner.NewMockProvider("prov-2", 150_000)
	defer p2.Close()

	var gwMu sync.RWMutex
	activeBagID := ""
	activeBody := []byte{}

	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gwMu.RLock()
		curBag := activeBagID
		curBody := activeBody
		gwMu.RUnlock()

		if r.URL.Path == "/api/v1/dns/myapp.ton" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"domain":    "myapp.ton",
				"bag_id":    curBag,
				"adnl_id":   strings.Repeat("ab", 32),
				"transport": "adnl/quic/rldp2",
			})
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Ton-Bag-Id", curBag)
		w.Header().Set("X-Ton-Transport", "adnl/quic/rldp2")
		_, _ = w.Write(curBody)
	}))
	defer gateway.Close()

	var webhookCalls int
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var plan dns.UpdatePlan
		if err := json.NewDecoder(r.Body).Decode(&plan); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gwMu.Lock()
		activeBagID = plan.BagID
		webhookCalls++
		gwMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer webhook.Close()

	stateDir := filepath.Join(t.TempDir(), ".ton-pages")
	providersArg := p1.URL() + "," + p2.URL()

	v1Dir := t.TempDir()
	v1Body := []byte("<!doctype html><h1>Release V1</h1>")
	if err := os.WriteFile(filepath.Join(v1Dir, "index.html"), v1Body, 0o644); err != nil {
		t.Fatalf("write v1: %v", err)
	}
	gwMu.Lock()
	activeBody = v1Body
	gwMu.Unlock()

	testDNSAddr := "EQDZPFA1gbVbZAw4iaVZfv-FKShfnfBx5Yy9iADdbAKhyyBK"
	code, out, errOut := execCLI(t,
		"deploy",
		"--dir", v1Dir,
		"--domain", "myapp.ton",
		"--dns-address", testDNSAddr,
		"--state-dir", stateDir,
		"--providers", providersArg,
		"--replicas", "2",
		"--spa",
		"--commit", "1111111111",
		"--dns-webhook", webhook.URL,
		"--verify-url", gateway.URL,
		"--json",
	)
	if code != 0 {
		t.Fatalf("deploy v1 exit=%d stderr=%s stdout=%s", code, errOut, out)
	}

	var dep1 deployOutput
	if err := json.Unmarshal([]byte(out), &dep1); err != nil {
		t.Fatalf("decode deploy v1: %v", err)
	}
	if dep1.ReleaseID != "rel-0001" || len(dep1.PinnedProviders) != 2 || dep1.Verify == nil || !dep1.Verify.OK {
		t.Fatalf("unexpected deploy v1 output: %+v", dep1)
	}

	v2Dir := t.TempDir()
	v2Body := []byte("<!doctype html><h1>Release V2</h1>")
	if err := os.WriteFile(filepath.Join(v2Dir, "index.html"), v2Body, 0o644); err != nil {
		t.Fatalf("write v2: %v", err)
	}
	gwMu.Lock()
	activeBody = v2Body
	gwMu.Unlock()

	code, out, errOut = execCLI(t,
		"deploy",
		"--dir", v2Dir,
		"--domain", "myapp.ton",
		"--dns-address", testDNSAddr,
		"--state-dir", stateDir,
		"--providers", providersArg,
		"--replicas", "2",
		"--commit", "2222222222",
		"--dns-webhook", webhook.URL,
		"--verify-url", gateway.URL,
		"--json",
	)
	if code != 0 {
		t.Fatalf("deploy v2 exit=%d stderr=%s stdout=%s", code, errOut, out)
	}
	var dep2 deployOutput
	if err := json.Unmarshal([]byte(out), &dep2); err != nil {
		t.Fatalf("decode deploy v2: %v", err)
	}
	if dep2.ReleaseID != "rel-0002" || dep2.BagID == dep1.BagID {
		t.Fatalf("unexpected deploy v2 output: %+v", dep2)
	}
	if webhookCalls != 2 {
		t.Fatalf("expected 2 webhook calls, got %d", webhookCalls)
	}

	code, out, errOut = execCLI(t, "history", "--domain", "myapp.ton", "--state-dir", stateDir, "--json")
	if code != 0 {
		t.Fatalf("history exit=%d stderr=%s", code, errOut)
	}
	var hist []dns.Release
	if err := json.Unmarshal([]byte(out), &hist); err != nil {
		t.Fatalf("decode history: %v", err)
	}
	if len(hist) != 2 || hist[0].ID != "rel-0002" || hist[1].ID != "rel-0001" {
		t.Fatalf("unexpected history: %+v", hist)
	}

	code, out, errOut = execCLI(t, "rollback", "--domain", "myapp.ton", "--dns-address", testDNSAddr, "--state-dir", stateDir, "--json")
	if code != 0 {
		t.Fatalf("rollback exit=%d stderr=%s", code, errOut)
	}
	var rb rollbackOutput
	if err := json.Unmarshal([]byte(out), &rb); err != nil {
		t.Fatalf("decode rollback: %v", err)
	}
	if rb.TargetRelease.BagID != dep1.BagID || rb.NewRelease == nil || rb.NewRelease.ID != "rel-0003" {
		t.Fatalf("unexpected rollback output: %+v", rb)
	}
	if rb.DNS.RegistryMessage.Operation != "RollbackRelease" {
		t.Fatalf("expected RollbackRelease op, got %s", rb.DNS.RegistryMessage.Operation)
	}
	if rb.PinHealth == nil || rb.PinHealth.ActiveReplicas != 2 {
		t.Fatalf("expected 2 active pins on rollback target, got %+v", rb.PinHealth)
	}

	gwMu.Lock()
	activeBagID = dep1.BagID
	activeBody = v1Body
	gwMu.Unlock()

	v1Hash := sha256.Sum256(v1Body)
	code, out, errOut = execCLI(t,
		"verify",
		"--domain", "myapp.ton",
		"--gateway", gateway.URL,
		"--expected-bag", dep1.BagID,
		"--expected-body-sha256", hex.EncodeToString(v1Hash[:]),
		"--json",
	)
	if code != 0 {
		t.Fatalf("verify after rollback exit=%d stderr=%s stdout=%s", code, errOut, out)
	}
	var ver verify.Report
	if err := json.Unmarshal([]byte(out), &ver); err != nil {
		t.Fatalf("decode verify: %v", err)
	}
	if !ver.OK || ver.ObservedBagID != dep1.BagID {
		t.Fatalf("unexpected verify report: %+v", ver)
	}

	statePath := filepath.Join(stateDir, "state.json")
	code, out, errOut = execCLI(t, "status", "--state", statePath, "--min-replicas", "2", "--renew-before", "72h", "--json")
	if code != 0 {
		t.Fatalf("status healthy exit=%d stderr=%s stdout=%s", code, errOut, out)
	}

	p2.SetHealthy(false)
	code, out, _ = execCLI(t, "status", "--state", statePath, "--min-replicas", "2", "--renew-before", "72h", "--json")
	if code == 0 {
		t.Fatalf("expected non-zero exit when provider degraded, stdout=%s", out)
	}
}

func TestPackVerifyPinAndDNSUpdateSubcommands(t *testing.T) {
	siteDir := t.TempDir()
	bagDir := filepath.Join(t.TempDir(), "bag")
	statePath := filepath.Join(t.TempDir(), "state.json")

	if err := os.WriteFile(filepath.Join(siteDir, "index.html"), []byte("<h1>Standalone</h1>"), 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}

	code, out, errOut := execCLI(t, "pack", "--dir", siteDir, "--out", bagDir, "--spa", "--json")
	if code != 0 {
		t.Fatalf("pack exit=%d stderr=%s", code, errOut)
	}
	var m bag.Manifest
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}

	code, out, errOut = execCLI(t, "pack", "--verify", "--out", bagDir, "--json")
	if code != 0 {
		t.Fatalf("pack --verify exit=%d stderr=%s stdout=%s", code, errOut, out)
	}

	p1 := pinner.NewMockProvider("p1", 100_000)
	defer p1.Close()
	code, out, errOut = execCLI(t,
		"pin",
		"--bag", bagDir,
		"--providers", p1.URL(),
		"--replicas", "1",
		"--state", statePath,
		"--json",
	)
	if code != 0 {
		t.Fatalf("pin exit=%d stderr=%s stdout=%s", code, errOut, out)
	}

	testDNSAddr := "EQDZPFA1gbVbZAw4iaVZfv-FKShfnfBx5Yy9iADdbAKhyyBK"
	code, out, errOut = execCLI(t,
		"dns-update",
		"--domain", "demo.ton",
		"--dns-address", testDNSAddr,
		"--bag", bagDir,
		"--site-adnl", strings.Repeat("ef", 32),
		"--wallet-version", "v5r1",
		"--tonconnect-link",
		"--json",
	)
	if code != 0 {
		t.Fatalf("dns-update exit=%d stderr=%s", code, errOut)
	}
	var plan dns.UpdatePlan
	if err := json.Unmarshal([]byte(out), &plan); err != nil {
		t.Fatalf("decode dns plan: %v", err)
	}
	if plan.BagID != m.BagID || plan.SiteRecord == nil || plan.TonConnect == nil {
		t.Fatalf("unexpected dns plan: %+v", plan)
	}

	code, out, errOut = execCLI(t,
		"deploy",
		"--dir", siteDir,
		"--domain", "demo.ton",
		"--dns-address", testDNSAddr,
		"--state-dir", filepath.Join(t.TempDir(), ".ton-pages"),
		"--spa",
		"--dry-run",
		"--json",
	)
	if code != 0 {
		t.Fatalf("dry-run deploy exit=%d stderr=%s", code, errOut)
	}
	var dryDep deployOutput
	if err := json.Unmarshal([]byte(out), &dryDep); err != nil {
		t.Fatalf("decode dry-run deploy: %v", err)
	}
	if !dryDep.DryRun || dryDep.BagID != m.BagID || dryDep.ReleaseID != "" {
		t.Fatalf("unexpected dry-run deploy output: %+v", dryDep)
	}
}

type mockTONTransport struct{}

func (mockTONTransport) GetStorageRates(_ context.Context, _ []byte, _ uint64) (*transport.StorageRatesResponse, error) {
	return &transport.StorageRatesResponse{
		Available:        true,
		RatePerMBDay:     big.NewInt(1_000_000).Bytes(),
		MinBounty:        big.NewInt(5_000_000).Bytes(),
		SpaceAvailableMB: 1024,
		MinSpan:          3600,
		MaxSpan:          86400,
	}, nil
}

func (mockTONTransport) RequestStorageInfo(_ context.Context, _ []byte, _ *tonaddress.Address, _ uint64) (*transport.StorageResponse, error) {
	return &transport.StorageResponse{Status: "active"}, nil
}

func (mockTONTransport) Close() {}

func TestDeployNativeProviderEmitsAtomicW5Bundle(t *testing.T) {
	origPinner := newPinnerClient
	newPinnerClient = func(timeout time.Duration) *pinner.Client {
		c := pinner.NewClient(timeout)
		c.TONTransport = mockTONTransport{}
		return c
	}
	defer func() { newPinnerClient = origPinner }()

	siteDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(siteDir, "index.html"), []byte("<h1>Atomic Deploy</h1>"), 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}

	providerKey := strings.Repeat("aa", 32)
	ownerAddr := "EQCD39VS5jcptHL8vMjEXrzGaRcCVYto7HUn4bpAOg8xqB2N"
	dnsAddr := "EQA0i8-CdGnF_DhUHHf92R1ONH6sIA9vLZ_WLcCIhfBBXwtG"
	regAddr := "EQBvW8Z5huBkMJYdnfAEM5JqTNkuWX3diqYENkWsIL0XggGG"

	code, out, errOut := execCLI(t,
		"deploy",
		"--dir", siteDir,
		"--domain", "atomic.ton",
		"--state-dir", filepath.Join(t.TempDir(), ".ton-pages"),
		"--providers", "provider:"+providerKey,
		"--owner-address", ownerAddr,
		"--dns-address", dnsAddr,
		"--registry-address", regAddr,
		"--replicas", "1",
		"--json",
	)
	if code != 0 {
		t.Fatalf("native deploy exit=%d stderr=%s stdout=%s", code, errOut, out)
	}

	var dep deployOutput
	if err := json.Unmarshal([]byte(out), &dep); err != nil {
		t.Fatalf("decode deploy output: %v", err)
	}
	if dep.Pin == nil || dep.Pin.Mode != pinner.ModeTONProvider || dep.Pin.StorageContract == nil {
		t.Fatalf("expected native ton-storage-provider pin result with storage contract: %+v", dep.Pin)
	}
	if dep.AtomicBundle == nil || dep.AtomicBundle.MessageCount != 4 || len(dep.AtomicBundle.Messages) != 4 {
		t.Fatalf("expected 4-message atomic_bundle (contract, site dns, storage dns, registry), got %+v", dep.AtomicBundle)
	}
	if dep.AtomicBundle.Messages[0].Address != dep.Pin.StorageContract.ContractAddress || dep.AtomicBundle.Messages[0].StateInit == "" {
		t.Fatalf("message 0 must be storage contract deploy with stateInit: %+v", dep.AtomicBundle.Messages[0])
	}
	if dep.AtomicBundle.Messages[1].Address != dnsAddr || dep.AtomicBundle.Messages[1].Payload != dep.DNS.SiteStorageRecord.BOCBase64 {
		t.Fatalf("message 1 must be DNS site storage update (0x7473): %+v", dep.AtomicBundle.Messages[1])
	}
	if dep.AtomicBundle.Messages[2].Address != dnsAddr || dep.AtomicBundle.Messages[2].Payload != dep.DNS.StorageRecord.BOCBase64 {
		t.Fatalf("message 2 must be DNS storage update: %+v", dep.AtomicBundle.Messages[2])
	}
	if dep.AtomicBundle.Messages[3].Address != regAddr || dep.AtomicBundle.Messages[3].Payload != dep.DNS.RegistryMessage.BOCBase64 {
		t.Fatalf("message 3 must be PagesRegistry DeployRelease: %+v", dep.AtomicBundle.Messages[3])
	}
	for i, msg := range dep.AtomicBundle.Messages {
		raw, err := base64.StdEncoding.DecodeString(msg.Payload)
		if err != nil || !dns.VerifyBOCCRC32C(raw) {
			t.Fatalf("atomic_bundle message %d has invalid BoC payload", i)
		}
	}
}

type cliMockSwarm struct{}

func (cliMockSwarm) ADNLID() string       { return strings.Repeat("55", 32) }
func (cliMockSwarm) ListenAddr() string   { return "127.0.0.1:0" }
func (cliMockSwarm) Stats() (uint64, int) { return 1024, 1 }
func (cliMockSwarm) Close()               {}

type cliMockSyncChecker struct{ synced bool }

func (c cliMockSyncChecker) CheckProvider(_ context.Context, _ string, totalSize int64, provider string) seeder.ProviderSyncStatus {
	if c.synced {
		return seeder.ProviderSyncStatus{Provider: provider, Status: "active", Synced: true, DownloadedBytes: totalSize, TotalBytes: totalSize, ProgressPercent: 100}
	}
	return seeder.ProviderSyncStatus{Provider: provider, Status: "downloading", Synced: false, DownloadedBytes: 0, TotalBytes: totalSize, ProgressPercent: 0}
}

func TestSeedAndPreviewSubcommands(t *testing.T) {
	siteDir := t.TempDir()
	bagDir := filepath.Join(t.TempDir(), "bag")
	if err := os.WriteFile(filepath.Join(siteDir, "index.html"), []byte("<h1>CLI Seed & Preview</h1>"), 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}
	if _, err := bag.Pack(bag.PackOptions{SourceDir: siteDir, OutDir: bagDir, SPA: true}); err != nil {
		t.Fatalf("pack bag: %v", err)
	}

	origSeed := newSeedRunner
	defer func() { newSeedRunner = origSeed }()

	newSeedRunner = func() *seeder.Runner {
		return &seeder.Runner{
			StartSwarm: func(_ context.Context, dir, _ string, _ string) (seeder.SwarmHandle, *seeder.LoadedBag, error) {
				loaded, err := seeder.LoadPackedBag(dir, nil)
				return cliMockSwarm{}, loaded, err
			},
			SyncChecker: cliMockSyncChecker{synced: true},
		}
	}

	code, out, errOut := execCLI(t, "seed", "--bag", bagDir, "--until-synced", "--providers", "p1", "--min-replicas", "1", "--duration", "2s", "--poll-interval", "10ms", "--json")
	if code != 0 {
		t.Fatalf("seed synced exit=%d stderr=%s stdout=%s", code, errOut, out)
	}
	var seedRes seeder.Result
	if err := json.Unmarshal([]byte(out), &seedRes); err != nil {
		t.Fatalf("decode seed result: %v", err)
	}
	if !seedRes.Synced || seedRes.StopReason != "synced" {
		t.Fatalf("unexpected seed result: %+v", seedRes)
	}

	newSeedRunner = func() *seeder.Runner {
		return &seeder.Runner{
			StartSwarm: func(_ context.Context, dir, _ string, _ string) (seeder.SwarmHandle, *seeder.LoadedBag, error) {
				loaded, err := seeder.LoadPackedBag(dir, nil)
				return cliMockSwarm{}, loaded, err
			},
			SyncChecker: cliMockSyncChecker{synced: false},
		}
	}
	code, out, _ = execCLI(t, "seed", "--bag", bagDir, "--until-synced", "--providers", "p1", "--duration", "40ms", "--poll-interval", "15ms", "--json")
	if code == 0 {
		t.Fatalf("expected non-zero exit on seed timeout, stdout=%s", out)
	}

	// Verify preview subcommand starts and shuts down cleanly on context cancel.
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	var stdout, stderr bytes.Buffer
	previewCode := Run(ctx, []string{"preview", "--bag", bagDir, "--listen", "127.0.0.1:0"}, &stdout, &stderr)
	if previewCode != 0 {
		t.Fatalf("preview exit=%d stderr=%s stdout=%s", previewCode, stderr.String(), stdout.String())
	}
	if !strings.Contains(stdout.String(), "Preview:") || !strings.Contains(stdout.String(), "Bag ID:") {
		t.Fatalf("unexpected preview output: %s", stdout.String())
	}
}

func TestProvidersSubcommandAndAutoProvidersIntegration(t *testing.T) {
	keys := []string{
		strings.Repeat("11", 32),
		strings.Repeat("22", 32),
		strings.Repeat("33", 32),
		strings.Repeat("44", 32),
		strings.Repeat("55", 32),
		strings.Repeat("66", 32),
	}

	registrySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		items := make([]map[string]any, 0, len(keys)+1)
		items = append(items, map[string]any{
			"status": 1,
			"pubkey": strings.Repeat("99", 32),
			"uptime": 100.0,
			"rating": 99.0,
		})
		for i, k := range keys {
			items = append(items, map[string]any{
				"status": 0,
				"pubkey": k,
				"uptime": 99.0 - float64(i)*0.2,
				"rating": 40.0 - float64(i),
				"price":  uint64(1_000_000 + i*100_000),
				"location": map[string]string{
					"country_iso": "ES",
					"city":        "Malaga",
				},
				"telemetry": map[string]float64{
					"total_provider_space": 5000,
					"used_provider_space":  1000,
				},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"providers": items})
	}))
	defer registrySrv.Close()

	code, out, errOut := execCLI(t, "providers", "--registry", registrySrv.URL, "--limit", "3", "--format", "csv")
	if code != 0 {
		t.Fatalf("providers csv exit=%d stderr=%s", code, errOut)
	}
	wantCSV := "ton://" + keys[0] + ",ton://" + keys[1] + ",ton://" + keys[2]
	if strings.TrimSpace(out) != wantCSV {
		t.Fatalf("unexpected providers csv:\ngot:  %q\nwant: %q", strings.TrimSpace(out), wantCSV)
	}

	code, out, errOut = execCLI(t, "providers", "--registry", registrySrv.URL, "--limit", "2", "--json")
	if code != 0 {
		t.Fatalf("providers json exit=%d stderr=%s", code, errOut)
	}
	var discovered []pinner.DiscoveredProvider
	if err := json.Unmarshal([]byte(out), &discovered); err != nil {
		t.Fatalf("decode providers json: %v", err)
	}
	if len(discovered) != 2 || discovered[0].PubKey != keys[0] || discovered[1].PubKey != keys[1] {
		t.Fatalf("unexpected providers json: %+v", discovered)
	}

	code, out, errOut = execCLI(t, "providers", "--registry", registrySrv.URL, "--limit", "2", "--format", "table")
	if code != 0 {
		t.Fatalf("providers table exit=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, "ton://"+keys[0]) || !strings.Contains(out, "ES/Malaga") {
		t.Fatalf("unexpected providers table output: %s", out)
	}

	origPinner := newPinnerClient
	newPinnerClient = func(timeout time.Duration) *pinner.Client {
		c := pinner.NewClient(timeout)
		c.TONTransport = mockTONTransport{}
		return c
	}
	defer func() { newPinnerClient = origPinner }()

	rawNFT := "0:d93c503581b55b640c3889a5597eff8529285f9df071e58cbd8800dd6c02a1cb"
	wantEQ, err := dns.FormatBounceableAddress(rawNFT)
	if err != nil {
		t.Fatalf("FormatBounceableAddress: %v", err)
	}

	origResolve := resolveOnChainDNS
	resolveOnChainDNS = func(_ context.Context, domain string, _ dns.ResolveOptions) (*dns.ResolvedDomain, error) {
		return &dns.ResolvedDomain{
			Domain:     domain,
			NFTAddress: wantEQ,
		}, nil
	}
	defer func() { resolveOnChainDNS = origResolve }()

	siteDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(siteDir, "index.html"), []byte("<h1>Auto Providers</h1>"), 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}

	ownerAddr := "EQCD39VS5jcptHL8vMjEXrzGaRcCVYto7HUn4bpAOg8xqB2N"
	code, out, errOut = execCLI(t,
		"deploy",
		"--dir", siteDir,
		"--domain", "tendytiger.ton",
		"--state-dir", filepath.Join(t.TempDir(), ".ton-pages"),
		"--providers", "auto",
		"--registry", registrySrv.URL,
		"--owner-address", ownerAddr,
		"--replicas", "2",
		"--global-config", "mock-config.json",
		"--tonconnect-link",
		"--json",
	)
	if code != 0 {
		t.Fatalf("deploy --providers auto exit=%d stderr=%s stdout=%s", code, errOut, out)
	}
	var dep deployOutput
	if err := json.Unmarshal([]byte(out), &dep); err != nil {
		t.Fatalf("decode deploy output: %v", err)
	}
	if dep.Pin == nil || len(dep.Pin.Probed) != 6 || len(dep.Pin.Leases) != 2 {
		t.Fatalf("expected 6 probed candidates and 2 leases for replicas=2, got %+v", dep.Pin)
	}
	if dep.DNS == nil || dep.DNS.DNSAddress != wantEQ {
		t.Fatalf("expected resolved DNS NFT address %s, got %+v", wantEQ, dep.DNS)
	}
	if !strings.HasPrefix(dep.DNSLink, "ton://transfer/"+wantEQ+"?") {
		t.Fatalf("expected ton://transfer/%s DNS link, got %s", wantEQ, dep.DNSLink)
	}

	bagDir := filepath.Join(t.TempDir(), "bag")
	if _, err := bag.Pack(bag.PackOptions{SourceDir: siteDir, OutDir: bagDir}); err != nil {
		t.Fatalf("pack: %v", err)
	}
	code, out, errOut = execCLI(t,
		"pin",
		"--bag", bagDir,
		"--auto-providers",
		"--registry", registrySrv.URL,
		"--owner-address", ownerAddr,
		"--replicas", "2",
		"--state", filepath.Join(t.TempDir(), "state.json"),
		"--json",
	)
	if code != 0 {
		t.Fatalf("pin --auto-providers exit=%d stderr=%s stdout=%s", code, errOut, out)
	}

	code, out, errOut = execCLI(t,
		"dns-update",
		"--domain", "tendytiger.ton",
		"--bag", bagDir,
		"--global-config", "mock-config.json",
		"--tonconnect-link",
		"--json",
	)
	if code != 0 {
		t.Fatalf("dns-update auto-resolve exit=%d stderr=%s", code, errOut)
	}
	var dnsPlan dns.UpdatePlan
	if err := json.Unmarshal([]byte(out), &dnsPlan); err != nil {
		t.Fatalf("decode dns-update: %v", err)
	}
	if dnsPlan.DNSAddress != wantEQ || !strings.HasPrefix(dnsPlan.PrimaryLink, "ton://transfer/"+wantEQ+"?") {
		t.Fatalf("unexpected dns-update resolved target: %+v", dnsPlan)
	}

	origSeed := newSeedRunner
	defer func() { newSeedRunner = origSeed }()
	var seedMu sync.Mutex
	var seededProviders []string
	newSeedRunner = func() *seeder.Runner {
		return &seeder.Runner{
			StartSwarm: func(_ context.Context, dir, _ string, _ string) (seeder.SwarmHandle, *seeder.LoadedBag, error) {
				loaded, err := seeder.LoadPackedBag(dir, nil)
				return cliMockSwarm{}, loaded, err
			},
			SyncChecker: &seedCaptureChecker{onCheck: func(p string) {
				seedMu.Lock()
				seededProviders = append(seededProviders, p)
				seedMu.Unlock()
			}},
		}
	}
	code, out, errOut = execCLI(t,
		"seed",
		"--bag", bagDir,
		"--until-synced",
		"--providers", "auto",
		"--registry", registrySrv.URL,
		"--min-replicas", "1",
		"--duration", "2s",
		"--poll-interval", "10ms",
		"--json",
	)
	if code != 0 {
		t.Fatalf("seed --providers auto exit=%d stderr=%s stdout=%s", code, errOut, out)
	}
	seedMu.Lock()
	gotSeeded := len(seededProviders)
	seedMu.Unlock()
	if gotSeeded != 6 {
		t.Fatalf("expected 6 discovered providers passed to seed, got %d", gotSeeded)
	}
}

type seedCaptureChecker struct {
	onCheck func(provider string)
}

func (c *seedCaptureChecker) CheckProvider(_ context.Context, _ string, totalSize int64, provider string) seeder.ProviderSyncStatus {
	if c.onCheck != nil {
		c.onCheck(provider)
	}
	return seeder.ProviderSyncStatus{Provider: provider, Status: "active", Synced: true, DownloadedBytes: totalSize, TotalBytes: totalSize, ProgressPercent: 100}
}

func TestInitAuditDomainStatusAndRollbackDNSResolution(t *testing.T) {
	// 1. Version output.
	code, out, errOut := execCLI(t, "--version")
	if code != 0 || !strings.Contains(out, Version) {
		t.Fatalf("--version exit=%d out=%q err=%q", code, out, errOut)
	}

	// 2. Init + Audit across templates.
	siteDir := filepath.Join(t.TempDir(), "starter")
	code, out, errOut = execCLI(t, "init", siteDir, "--template", "landing", "--json")
	if code != 0 {
		t.Fatalf("init exit=%d stderr=%s stdout=%s", code, errOut, out)
	}
	code, out, errOut = execCLI(t, "audit", siteDir, "--strict", "--json")
	if code != 0 {
		t.Fatalf("audit --strict on starter failed exit=%d stderr=%s stdout=%s", code, errOut, out)
	}

	// Inject external stylesheet and confirm audit fails.
	badHTML := `<!doctype html><link rel="stylesheet" href="https://fonts.googleapis.com/css2?family=Inter" />`
	if err := os.WriteFile(filepath.Join(siteDir, "index.html"), []byte(badHTML), 0o644); err != nil {
		t.Fatalf("write bad html: %v", err)
	}
	code, _, _ = execCLI(t, "audit", siteDir)
	if code == 0 {
		t.Fatalf("expected non-zero exit when site loads external clearnet stylesheet")
	}

	// 3. Domain status queries on-chain DNS + Storage Contract V1.
	origResolve := resolveOnChainDNS
	origInspect := inspectStorageContract
	defer func() {
		resolveOnChainDNS = origResolve
		inspectStorageContract = origInspect
	}()

	bagID := strings.Repeat("ab", 32)
	contractAddr := "EQBvW8Z5huBkMJYdnfAEM5JqTNkuWX3diqYENkWsIL0XggGG"
	nftAddr := "EQDZPFA1gbVbZAw4iaVZfv-FKShfnfBx5Yy9iADdbAKhyyBK"
	ownerAddr := "EQCD39VS5jcptHL8vMjEXrzGaRcCVYto7HUn4bpAOg8xqB2N"

	resolveOnChainDNS = func(_ context.Context, domain string, _ dns.ResolveOptions) (*dns.ResolvedDomain, error) {
		return &dns.ResolvedDomain{
			Domain:       domain,
			NFTAddress:   nftAddr,
			OwnerAddress: ownerAddr,
			SiteBagID:    bagID,
			StorageBagID: bagID,
		}, nil
	}
	inspectStorageContract = func(_ context.Context, addr string, _ dns.ResolveOptions) (*pinner.OnChainContractStatus, error) {
		return &pinner.OnChainContractStatus{
			ContractAddress:   addr,
			Deployed:          true,
			BagID:             bagID,
			OwnerAddress:      ownerAddr,
			BalanceNanoton:    500_000_000,
			DailyBurnNanoton:  10_000_000,
			EstimatedDaysLeft: 50,
			Providers: []pinner.OnChainProviderStatus{
				{
					ProviderKeyHex:   strings.Repeat("11", 32),
					RatePerMBNanoton: 5_000_000,
					MaxSpanSec:       86400,
					LastProofAt:      1700000000,
				},
			},
		}, nil
	}

	code, out, errOut = execCLI(t, "status", "myapp.ton", "--contract", contractAddr, "--json")
	if code != 0 {
		t.Fatalf("status myapp.ton exit=%d stderr=%s stdout=%s", code, errOut, out)
	}
	var ds domainStatusOutput
	if err := json.Unmarshal([]byte(out), &ds); err != nil {
		t.Fatalf("decode domain status: %v", err)
	}
	if ds.EffectiveBagID != bagID || ds.StorageContract == nil || !ds.StorageContract.Deployed || ds.StorageContract.EstimatedDaysLeft != 50 {
		t.Fatalf("unexpected domain status output: %+v", ds)
	}

	code, out, errOut = execCLI(t, "status", "myapp.ton", "--contract", contractAddr)
	if code != 0 || !strings.Contains(out, "Est. Days Left:   50.0 days") || !strings.Contains(out, nftAddr) {
		t.Fatalf("unexpected text domain status: code=%d err=%s out=%s", code, errOut, out)
	}

	// 4. Rollback with --global-config resolves on-chain DNS NFT address automatically.
	stateDir := filepath.Join(t.TempDir(), ".ton-pages")
	hist := dns.NewHistoryStore()
	hist.RecordDeploy(dns.Release{Domain: "myapp.ton", BagID: strings.Repeat("11", 32), CreatedAt: 1000})
	hist.RecordDeploy(dns.Release{Domain: "myapp.ton", BagID: strings.Repeat("22", 32), CreatedAt: 2000})
	if err := dns.SaveHistory(filepath.Join(stateDir, dns.HistoryFileName), hist); err != nil {
		t.Fatalf("save history: %v", err)
	}
	code, out, errOut = execCLI(t, "rollback", "--domain", "myapp.ton", "--state-dir", stateDir, "--global-config", "mock.json", "--skip-pin-check", "--json")
	if code != 0 {
		t.Fatalf("rollback with --global-config exit=%d stderr=%s stdout=%s", code, errOut, out)
	}
	var rb rollbackOutput
	if err := json.Unmarshal([]byte(out), &rb); err != nil {
		t.Fatalf("decode rollback: %v", err)
	}
	if rb.DNS == nil || rb.DNS.DNSAddress != nftAddr {
		t.Fatalf("expected rollback to resolve DNS NFT %s, got %+v", nftAddr, rb.DNS)
	}
}
