package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Aloeidae/ton-pages/internal/bag"
	"github.com/Aloeidae/ton-pages/internal/dns"
	"github.com/Aloeidae/ton-pages/internal/pinner"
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

	code, out, errOut := execCLI(t,
		"deploy",
		"--dir", v1Dir,
		"--domain", "myapp.ton",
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

	code, out, errOut = execCLI(t, "rollback", "--domain", "myapp.ton", "--state-dir", stateDir, "--json")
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

	code, out, errOut = execCLI(t,
		"dns-update",
		"--domain", "demo.ton",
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
