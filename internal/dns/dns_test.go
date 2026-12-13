package dns

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tonaddress "github.com/xssnick/tonutils-go/address"
	tondns "github.com/xssnick/tonutils-go/ton/dns"
	"github.com/xssnick/tonutils-go/ton/nft"
	"github.com/xssnick/tonutils-go/tvm/cell"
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

func TestBuildUpdatePlanBOCParityWithTonutilsGo(t *testing.T) {
	bagID := strings.Repeat("ab", 32)
	siteADNL := strings.Repeat("cd", 32)
	dnsAddr := "EQCD39VS5jcptHL8vMjEXrzGaRcCVYto7HUn4bpAOg8xqB2N"
	regAddr := "EQA0i8-CdGnF_DhUHHf92R1ONH6sIA9vLZ_WLcCIhfBBXwtG"

	plan, err := BuildUpdatePlan(UpdateOptions{
		Domain:            "MyApp.ton",
		BagID:             bagID,
		SiteADNL:          siteADNL,
		DNSAddress:        dnsAddr,
		RegistryAddress:   regAddr,
		WalletVersion:     "v5r1",
		AmountNanoton:     75_000_000,
		QueryID:           777,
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
	if plan.SiteStorageRecord != nil {
		t.Fatalf("expected site_storage_record to be nil when site_adnl is explicitly set")
	}

	// Build a second plan without site_adnl to verify SiteStorageRecord (0x7473) is emitted.
	storageOnlyPlan, err := BuildUpdatePlan(UpdateOptions{
		Domain:            "MyApp.ton",
		BagID:             bagID,
		DNSAddress:        dnsAddr,
		RegistryAddress:   regAddr,
		WalletVersion:     "v5r1",
		AmountNanoton:     75_000_000,
		QueryID:           777,
		IncludeTonConnect: true,
	})
	if err != nil {
		t.Fatalf("BuildUpdatePlan without site_adnl: %v", err)
	}
	if storageOnlyPlan.SiteStorageRecord == nil || storageOnlyPlan.SiteStorageRecord.CategoryKeyHex != SiteCategoryHex() {
		t.Fatalf("expected site_storage_record with site category key")
	}
	if storageOnlyPlan.SiteRecord != nil {
		t.Fatalf("expected site_record nil when site_adnl omitted")
	}

	for name, hexStr := range map[string]string{
		"storage":      plan.StorageRecord.BOCHex,
		"site":         plan.SiteRecord.BOCHex,
		"site_storage": storageOnlyPlan.SiteStorageRecord.BOCHex,
		"registry":     plan.RegistryMessage.BOCHex,
	} {
		raw, err := hex.DecodeString(hexStr)
		if err != nil {
			t.Fatalf("%s decode boc hex: %v", name, err)
		}
		if !VerifyBOCCRC32C(raw) {
			t.Fatalf("%s boc failed magic/crc32c/cell check", name)
		}
	}

	// Verify exact TEP-81 cell hash parity with tonutils-go/ton/dns.
	bagBytes, _ := hex.DecodeString(bagID)
	adnlBytes, _ := hex.DecodeString(siteADNL)
	siteKey := sha256.Sum256([]byte("site"))

	wantSiteStorageCell := cell.BeginCell().
		MustStoreUInt(0x4eb1f0f9, 32).
		MustStoreUInt(777, 64).
		MustStoreSlice(siteKey[:], 256).
		MustStoreRef(cell.BeginCell().
			MustStoreUInt(0x7473, 16).
			MustStoreSlice(bagBytes, 256).
			EndCell()).
		EndCell()

	gotSiteStorageRaw, _ := hex.DecodeString(storageOnlyPlan.SiteStorageRecord.BOCHex)
	gotSiteStorageCell, err := ParseBOC(gotSiteStorageRaw)
	if err != nil {
		t.Fatalf("parse site storage boc: %v", err)
	}
	if !bytes.Equal(gotSiteStorageCell.Hash(), wantSiteStorageCell.Hash()) {
		t.Fatalf("site storage cell hash mismatch: got %x, want %x", gotSiteStorageCell.Hash(), wantSiteStorageCell.Hash())
	}

	wantSiteADNLCell := cell.BeginCell().
		MustStoreUInt(0x4eb1f0f9, 32).
		MustStoreUInt(777, 64).
		MustStoreSlice(siteKey[:], 256).
		MustStoreRef(cell.BeginCell().
			MustStoreUInt(0xad01, 16).
			MustStoreSlice(adnlBytes, 256).
			MustStoreUInt(0, 8).
			EndCell()).
		EndCell()

	gotSiteADNLRaw, _ := hex.DecodeString(plan.SiteRecord.BOCHex)
	gotSiteADNLCell, err := ParseBOC(gotSiteADNLRaw)
	if err != nil {
		t.Fatalf("parse site adnl boc: %v", err)
	}
	if !bytes.Equal(gotSiteADNLCell.Hash(), wantSiteADNLCell.Hash()) {
		t.Fatalf("site adnl cell hash mismatch: got %x, want %x", gotSiteADNLCell.Hash(), wantSiteADNLCell.Hash())
	}

	parsed, err := url.Parse(plan.PrimaryLink)
	if err != nil {
		t.Fatalf("parse primary link: %v", err)
	}
	if parsed.Scheme != "ton" || parsed.Host != "transfer" || parsed.Path != "/"+dnsAddr {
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
		t.Fatalf("expected 3 tonconnect messages (site, storage, registry), got %+v", plan.TonConnect)
	}
	if storageOnlyPlan.TonConnect == nil || len(storageOnlyPlan.TonConnect.Messages) != 3 {
		t.Fatalf("expected 3 tonconnect messages (site_storage, storage, registry), got %+v", storageOnlyPlan.TonConnect)
	}
	if !strings.HasPrefix(plan.TonConnect.UniversalLink, "https://app.tonkeeper.com/transfer/"+dnsAddr+"?") {
		t.Fatalf("unexpected universal link: %s", plan.TonConnect.UniversalLink)
	}

	// Verify TonConnectPayload serializes camelCase validUntil.
	tcRaw, err := json.Marshal(plan.TonConnect)
	if err != nil {
		t.Fatalf("marshal tonconnect: %v", err)
	}
	if !strings.Contains(string(tcRaw), `"validUntil":`) || strings.Contains(string(tcRaw), `"valid_until"`) {
		t.Fatalf("expected camelCase validUntil in TonConnectPayload JSON: %s", string(tcRaw))
	}

	// Verify missing DNS NFT address fails instead of falling back to bare domain name.
	if _, err := BuildUpdatePlan(UpdateOptions{Domain: "myapp.ton", BagID: bagID}); err == nil {
		t.Fatalf("expected error when DNSAddress and OnChain.NFTAddress are both empty")
	}
}

func TestParseDomainRecordsAndLiteserverSpec(t *testing.T) {
	bagBytes, _ := hex.DecodeString(strings.Repeat("12", 32))
	adnlBytes, _ := hex.DecodeString(strings.Repeat("34", 32))
	walletAddr := tonaddress.MustParseAddr("EQCD39VS5jcptHL8vMjEXrzGaRcCVYto7HUn4bpAOg8xqB2N")

	records := cell.NewDict(256)
	siteKey := sha256.Sum256([]byte("site"))
	storageKey := sha256.Sum256([]byte("storage"))
	walletKey := sha256.Sum256([]byte("wallet"))

	_ = records.Set(
		cell.BeginCell().MustStoreSlice(siteKey[:], 256).EndCell(),
		cell.BeginCell().MustStoreRef(
			cell.BeginCell().MustStoreUInt(uint64(TagDNSADNLAddr), 16).MustStoreSlice(adnlBytes, 256).MustStoreUInt(0, 8).EndCell(),
		).EndCell(),
	)
	_ = records.Set(
		cell.BeginCell().MustStoreSlice(storageKey[:], 256).EndCell(),
		cell.BeginCell().MustStoreRef(
			cell.BeginCell().MustStoreUInt(uint64(TagDNSStorageAddr), 16).MustStoreSlice(bagBytes, 256).EndCell(),
		).EndCell(),
	)
	_ = records.Set(
		cell.BeginCell().MustStoreSlice(walletKey[:], 256).EndCell(),
		cell.BeginCell().MustStoreRef(
			cell.BeginCell().MustStoreUInt(0x9fd3, 16).MustStoreAddr(walletAddr).EndCell(),
		).EndCell(),
	)

	resolved := ParseDomainRecords("myapp.ton", &tondns.Domain{Records: records})
	if resolved.SiteRecordType != "adnl" || resolved.SiteADNL != strings.Repeat("34", 32) {
		t.Fatalf("unexpected site record: %+v", resolved)
	}
	if resolved.StorageBagID != strings.Repeat("12", 32) || resolved.EffectiveBagID() != strings.Repeat("12", 32) {
		t.Fatalf("unexpected storage record: %+v", resolved)
	}
	if resolved.WalletAddress != walletAddr.String() {
		t.Fatalf("unexpected wallet address: %s", resolved.WalletAddress)
	}

	// Test site record pointing directly to TON Storage BagID (0x7473).
	storageSiteDict := cell.NewDict(256)
	_ = storageSiteDict.Set(
		cell.BeginCell().MustStoreSlice(siteKey[:], 256).EndCell(),
		cell.BeginCell().MustStoreRef(
			cell.BeginCell().MustStoreUInt(uint64(TagDNSStorageAddr), 16).MustStoreSlice(bagBytes, 256).EndCell(),
		).EndCell(),
	)
	resStorageSite := ParseDomainRecords("static.ton", &tondns.Domain{Records: storageSiteDict})
	if resStorageSite.SiteRecordType != "storage" || resStorageSite.SiteBagID != strings.Repeat("12", 32) || resStorageSite.EffectiveBagID() != strings.Repeat("12", 32) {
		t.Fatalf("unexpected storage site record: %+v", resStorageSite)
	}

	// EffectiveBagID must prefer SiteBagID over StorageBagID to match Tonutils-Proxy and Tonnet-Browser.
	both := &ResolvedDomain{
		SiteBagID:    strings.Repeat("aa", 32),
		StorageBagID: strings.Repeat("bb", 32),
	}
	if both.EffectiveBagID() != strings.Repeat("aa", 32) {
		t.Fatalf("expected EffectiveBagID to prefer SiteBagID, got %s", both.EffectiveBagID())
	}

	addr, key, err := ParseLiteserverSpec("1.2.3.4:12345:abcDEF==")
	if err != nil || addr != "1.2.3.4:12345" || key != "abcDEF==" {
		t.Fatalf("unexpected liteserver parse: addr=%q key=%q err=%v", addr, key, err)
	}
	if _, _, err := ParseLiteserverSpec("bad-spec"); err == nil {
		t.Fatalf("expected invalid liteserver error")
	}
	if _, err := ValidateTONAddress(walletAddr.String()); err != nil {
		t.Fatalf("ValidateTONAddress valid addr failed: %v", err)
	}
	if _, err := ValidateTONAddress("not-a-ton-address"); err == nil {
		t.Fatalf("expected ValidateTONAddress error")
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

func TestBuildAtomicBundleMessageOrderAndValidBOCs(t *testing.T) {
	bagID := strings.Repeat("aa", 32)
	dnsAddr := "EQCD39VS5jcptHL8vMjEXrzGaRcCVYto7HUn4bpAOg8xqB2N"
	regAddr := "EQA0i8-CdGnF_DhUHHf92R1ONH6sIA9vLZ_WLcCIhfBBXwtG"
	storageContractAddr := "EQBvW8Z5huBkMJYdnfAEM5JqTNkuWX3diqYENkWsIL0XggGG"

	plan, err := BuildUpdatePlan(UpdateOptions{
		Domain:          "bundle.ton",
		BagID:           bagID,
		DNSAddress:      dnsAddr,
		RegistryAddress: regAddr,
		WalletVersion:   "v5r1",
		AmountNanoton:   50_000_000,
	})
	if err != nil {
		t.Fatalf("BuildUpdatePlan: %v", err)
	}

	bodyBOC := cell.BeginCell().MustStoreUInt(0x3dc680ae, 32).EndCell().ToBOC()
	stateInitBOC := cell.BeginCell().MustStoreUInt(0x11223344, 32).EndCell().ToBOC()
	storageMsg := &TonConnectMessage{
		Address:   storageContractAddr,
		Amount:    "150000000",
		Payload:   base64.StdEncoding.EncodeToString(bodyBOC),
		StateInit: base64.StdEncoding.EncodeToString(stateInitBOC),
	}

	fixedNow := func() time.Time { return time.Unix(1_700_000_000, 0).UTC() }

	bundle, err := BuildAtomicBundle(storageMsg, plan, true, fixedNow)
	if err != nil {
		t.Fatalf("BuildAtomicBundle: %v", err)
	}
	if bundle.MessageCount != 4 || len(bundle.Messages) != 4 {
		t.Fatalf("expected 4 messages (storage contract, site dns, storage dns, registry), got %d", len(bundle.Messages))
	}
	if bundle.ValidUntil != 1_700_000_600 {
		t.Fatalf("unexpected validUntil: %d", bundle.ValidUntil)
	}
	bundleJSON, err := json.Marshal(bundle)
	if err != nil {
		t.Fatalf("marshal atomic bundle: %v", err)
	}
	if !strings.Contains(string(bundleJSON), `"validUntil":1700000600`) || strings.Contains(string(bundleJSON), `"valid_until"`) {
		t.Fatalf("expected camelCase validUntil in AtomicBundle JSON: %s", string(bundleJSON))
	}

	// Message 0 must be Storage Contract V1 deploy with stateInit + valid body BoC.
	if bundle.Messages[0].Address != storageContractAddr || bundle.Messages[0].StateInit == "" {
		t.Fatalf("message 0 must target storage contract with stateInit: %+v", bundle.Messages[0])
	}
	siRaw, err := base64.StdEncoding.DecodeString(bundle.Messages[0].StateInit)
	if err != nil || !VerifyBOCCRC32C(siRaw) {
		t.Fatalf("message 0 stateInit is not a valid BoC: err=%v", err)
	}

	// Message 1 must be .ton DNS site storage record update (0x7473).
	if bundle.Messages[1].Address != dnsAddr || bundle.Messages[1].StateInit != "" || bundle.Messages[1].Payload != plan.SiteStorageRecord.BOCBase64 {
		t.Fatalf("message 1 must target DNS address with site storage payload: %+v", bundle.Messages[1])
	}

	// Message 2 must be .ton DNS storage record update.
	if bundle.Messages[2].Address != dnsAddr || bundle.Messages[2].StateInit != "" || bundle.Messages[2].Payload != plan.StorageRecord.BOCBase64 {
		t.Fatalf("message 2 must target DNS address with storage payload: %+v", bundle.Messages[2])
	}

	// Message 3 must be PagesRegistry DeployRelease message.
	if bundle.Messages[3].Address != regAddr || bundle.Messages[3].Payload != plan.RegistryMessage.BOCBase64 {
		t.Fatalf("message 3 must target PagesRegistry: %+v", bundle.Messages[3])
	}

	for i, msg := range bundle.Messages {
		raw, err := base64.StdEncoding.DecodeString(msg.Payload)
		if err != nil {
			t.Fatalf("message %d base64 decode: %v", i, err)
		}
		if !VerifyBOCCRC32C(raw) {
			t.Fatalf("message %d payload is not a valid BoC", i)
		}
	}

	// Without registry address, bundle should have exactly 3 messages (contract, site dns, storage dns).
	bundleNoReg, err := BuildAtomicBundle(storageMsg, plan, false, fixedNow)
	if err != nil {
		t.Fatalf("BuildAtomicBundle without registry: %v", err)
	}
	if bundleNoReg.MessageCount != 3 || len(bundleNoReg.Messages) != 3 {
		t.Fatalf("expected 3 messages without registry, got %d", len(bundleNoReg.Messages))
	}
}

func TestRawDNSAddressNormalizationAndOnChainNFTFallback(t *testing.T) {
	rawNFT := "0:d93c503581b55b640c3889a5597eff8529285f9df071e58cbd8800dd6c02a1cb"
	parsedRaw, err := ValidateTONAddress(rawNFT)
	if err != nil {
		t.Fatalf("ValidateTONAddress raw: %v", err)
	}
	wantEQ := parsedRaw.Bounce(true).String()
	if !strings.HasPrefix(wantEQ, "EQ") {
		t.Fatalf("expected EQ bounceable address, got %s", wantEQ)
	}

	gotEQ, err := FormatBounceableAddress(rawNFT)
	if err != nil || gotEQ != wantEQ {
		t.Fatalf("FormatBounceableAddress = %q err=%v, want %q", gotEQ, err, wantEQ)
	}
	if !AddressesEqual(rawNFT, wantEQ) || !AddressesEqual(wantEQ, parsedRaw.Bounce(false).String()) {
		t.Fatalf("AddressesEqual failed across raw/EQ/UQ forms")
	}

	// Verify non-bounceable UQ input is also normalized to bounceable EQ for contract target.
	uqInput := parsedRaw.Bounce(false).String()
	planFromRaw, err := BuildUpdatePlan(UpdateOptions{
		Domain:            "tendytiger.ton",
		BagID:             strings.Repeat("45", 32),
		DNSAddress:        rawNFT,
		IncludeTonConnect: true,
	})
	if err != nil {
		t.Fatalf("BuildUpdatePlan raw dns address: %v", err)
	}
	if planFromRaw.DNSAddress != wantEQ {
		t.Fatalf("expected DNSAddress %s, got %s", wantEQ, planFromRaw.DNSAddress)
	}
	if !strings.HasPrefix(planFromRaw.PrimaryLink, "ton://transfer/"+wantEQ+"?") {
		t.Fatalf("expected ton://transfer/%s link, got %s", wantEQ, planFromRaw.PrimaryLink)
	}

	planFromUQ, err := BuildUpdatePlan(UpdateOptions{
		Domain:     "tendytiger.ton",
		BagID:      strings.Repeat("45", 32),
		DNSAddress: uqInput,
	})
	if err != nil {
		t.Fatalf("BuildUpdatePlan UQ dns address: %v", err)
	}
	if planFromUQ.DNSAddress != wantEQ {
		t.Fatalf("expected UQ normalized to %s, got %s", wantEQ, planFromUQ.DNSAddress)
	}

	resolved := ParseDomainRecords("tendytiger.ton", &tondns.Domain{
		Records:            cell.NewDict(256),
		ItemEditableClient: nft.NewItemEditableClient(nil, parsedRaw.Bounce(false)),
	})
	if resolved.NFTAddress != wantEQ {
		t.Fatalf("expected resolved NFTAddress %s, got %s", wantEQ, resolved.NFTAddress)
	}

	planFromOnChain, err := BuildUpdatePlan(UpdateOptions{
		Domain:  "tendytiger.ton",
		BagID:   strings.Repeat("45", 32),
		OnChain: resolved,
	})
	if err != nil {
		t.Fatalf("BuildUpdatePlan on-chain fallback: %v", err)
	}
	if planFromOnChain.DNSAddress != wantEQ {
		t.Fatalf("expected on-chain NFTAddress fallback %s, got %s", wantEQ, planFromOnChain.DNSAddress)
	}
	if !strings.HasPrefix(planFromOnChain.PrimaryLink, "ton://transfer/"+wantEQ+"?") {
		t.Fatalf("expected ton://transfer/%s link from on-chain fallback, got %s", wantEQ, planFromOnChain.PrimaryLink)
	}
}
