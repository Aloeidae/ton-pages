package dns

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

func TestCategoryKeyHashes(t *testing.T) {
	wantStorage := sha256.Sum256([]byte("storage"))
	wantSite := sha256.Sum256([]byte("site"))

	if got := StorageCategoryHex(); got != hex.EncodeToString(wantStorage[:]) {
		t.Fatalf("storage category mismatch: got %s, want %x", got, wantStorage)
	}
	if got := SiteCategoryHex(); got != hex.EncodeToString(wantSite[:]) {
		t.Fatalf("site category mismatch: got %s, want %x", got, wantSite)
	}
	if got := StorageCategoryHex(); got != "49a25f9feefaffecad0fcd30c50dc9331cff8b55ece53def6285c09e17e6f5d7" {
		t.Fatalf("unexpected TEP-81 storage key: %s", got)
	}
	if got := SiteCategoryHex(); got != "fbae041b02c41ed0fd8a4efb039bc780dd6af4a1f0c420f42561ae705dda43fe" {
		t.Fatalf("unexpected TEP-81 site key: %s", got)
	}
}

func TestNormalizeDomain(t *testing.T) {
	valid := map[string]string{
		"MyApp.TON":       "myapp.ton",
		"sub.my-app.ton.": "sub.my-app.ton",
		"  a1.ton  ":      "a1.ton",
	}
	for in, want := range valid {
		got, err := NormalizeDomain(in)
		if err != nil {
			t.Fatalf("NormalizeDomain(%q) error: %v", in, err)
		}
		if got != want {
			t.Fatalf("NormalizeDomain(%q) = %q, want %q", in, got, want)
		}
	}

	invalid := []string{"", "example.com", ".ton", "-bad.ton", "bad-.ton", "my_app.ton", "a..ton"}
	for _, in := range invalid {
		if _, err := NormalizeDomain(in); err == nil {
			t.Fatalf("NormalizeDomain(%q) expected error", in)
		}
	}
}

func TestBuildUpdatePlanBOCAndLinks(t *testing.T) {
	bagID := strings.Repeat("ab", 32)
	siteADNL := strings.Repeat("cd", 32)

	plan, err := BuildUpdatePlan(UpdateOptions{
		Domain:            "MyApp.ton",
		BagID:             bagID,
		SiteADNL:          siteADNL,
		DNSAddress:        "EQDnsItemAddress123",
		RegistryAddress:   "EQRegistryAddress456",
		WalletVersion:     "v5r1",
		AmountNanoton:     75_000_000,
		IncludeTonConnect: true,
	})
	if err != nil {
		t.Fatalf("BuildUpdatePlan: %v", err)
	}

	if plan.Domain != "myapp.ton" {
		t.Fatalf("unexpected normalized domain: %s", plan.Domain)
	}
	if plan.StorageRecord.CategoryKeyHex != StorageCategoryHex() {
		t.Fatalf("unexpected storage category key: %s", plan.StorageRecord.CategoryKeyHex)
	}
	if plan.SiteRecord == nil || plan.SiteRecord.CategoryKeyHex != SiteCategoryHex() {
		t.Fatalf("expected site record with site category key")
	}

	for name, hexStr := range map[string]string{
		"storage":  plan.StorageRecord.BOCHex,
		"site":     plan.SiteRecord.BOCHex,
		"registry": plan.RegistryMessage.BOCHex,
	} {
		raw, err := hex.DecodeString(hexStr)
		if err != nil {
			t.Fatalf("%s decode boc hex: %v", name, err)
		}
		if !VerifyBOCCRC32C(raw) {
			t.Fatalf("%s boc failed magic/crc32c check", name)
		}
	}

	parsed, err := url.Parse(plan.PrimaryLink)
	if err != nil {
		t.Fatalf("parse primary link: %v", err)
	}
	if parsed.Scheme != "ton" || parsed.Host != "transfer" || parsed.Path != "/EQDnsItemAddress123" {
		t.Fatalf("unexpected ton transfer link: %s", plan.PrimaryLink)
	}
	if parsed.Query().Get("amount") != "75000000" {
		t.Fatalf("unexpected amount query param: %s", parsed.Query().Get("amount"))
	}
	binBytes, err := base64.RawURLEncoding.DecodeString(parsed.Query().Get("bin"))
	if err != nil {
		t.Fatalf("decode bin query param: %v", err)
	}
	if !VerifyBOCCRC32C(binBytes) {
		t.Fatalf("decoded bin query param is not a valid CRC32-C BOC")
	}

	if plan.TonConnect == nil || len(plan.TonConnect.Messages) != 3 {
		t.Fatalf("expected 3 tonconnect messages (storage, site, registry), got %+v", plan.TonConnect)
	}
	if !strings.HasPrefix(plan.TonConnect.UniversalLink, "https://app.tonkeeper.com/transfer/EQDnsItemAddress123?") {
		t.Fatalf("unexpected universal link: %s", plan.TonConnect.UniversalLink)
	}
}

func TestHistoryStoreDeployAndRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), HistoryFileName)
	store := NewHistoryStore()

	bag1 := strings.Repeat("11", 32)
	bag2 := strings.Repeat("22", 32)

	r1 := store.RecordDeploy(Release{
		Domain:    "app.ton",
		BagID:     bag1,
		CommitSHA: "aaaa111",
		Providers: []string{"http://p1", "http://p2"},
		CreatedAt: 1000,
	})
	r2 := store.RecordDeploy(Release{
		Domain:    "app.ton",
		BagID:     bag2,
		CommitSHA: "bbbb222",
		Providers: []string{"http://p1", "http://p2"},
		CreatedAt: 2000,
	})

	if r1.ID != "rel-0001" || r2.ID != "rel-0002" {
		t.Fatalf("unexpected release ids: %s, %s", r1.ID, r2.ID)
	}

	if err := SaveHistory(path, store); err != nil {
		t.Fatalf("save history: %v", err)
	}
	loaded, err := LoadHistory(path)
	if err != nil {
		t.Fatalf("load history: %v", err)
	}

	active, ok := loaded.Active("app.ton")
	if !ok || active.ID != "rel-0002" {
		t.Fatalf("expected rel-0002 active, got %+v (ok=%v)", active, ok)
	}

	target, err := loaded.FindRollbackTarget("app.ton", "")
	if err != nil {
		t.Fatalf("find default rollback target: %v", err)
	}
	if target.ID != "rel-0001" || target.BagID != bag1 {
		t.Fatalf("unexpected default rollback target: %+v", target)
	}

	byPrefix, err := loaded.FindRollbackTarget("app.ton", bag1[:12])
	if err != nil || byPrefix.ID != "rel-0001" {
		t.Fatalf("find rollback target by bag prefix failed: %+v err=%v", byPrefix, err)
	}

	rb := loaded.RecordRollback("app.ton", *target, target.Providers, "ton://transfer/app.ton", 3000)
	if rb.ID != "rel-0003" || rb.BagID != bag1 || rb.RollbackFrom != "rel-0002" {
		t.Fatalf("unexpected rollback release: %+v", rb)
	}
	list := loaded.List("app.ton", 10)
	if len(list) != 3 || list[0].Status != "active" || list[1].Status != "rolled_back" || list[2].Status != "superseded" {
		t.Fatalf("unexpected history statuses: %+v", list)
	}
}
