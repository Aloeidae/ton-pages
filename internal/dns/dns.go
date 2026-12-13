package dns

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

const (
	// TEP-81 change_dns_record opcode and TL-B DNS record tags.
	OpChangeDNSRecord uint32 = 0x4eb1f0f9
	TagDNSStorageAddr uint16 = 0x7473
	TagDNSADNLAddr    uint16 = 0xad01

	// PagesRegistry contract opcodes matching contracts/pages_registry.tolk.
	OpRegistryDeployRelease   uint32 = 0x50475201
	OpRegistryRollbackRelease uint32 = 0x50475202
	OpRegistryTransferOwner   uint32 = 0x50475203

	DefaultDNSAmountNanoton uint64 = 50_000_000
	DefaultWalletVersion           = "v5r1"
)

type UpdateOptions struct {
	Domain            string
	BagID             string
	SiteADNL          string
	DNSAddress        string
	RegistryAddress   string
	WalletVersion     string
	AmountNanoton     uint64
	QueryID           uint64
	IncludeTonConnect bool
	Rollback          bool
	OnChain           *ResolvedDomain
	Now               func() time.Time
}

type RecordPayload struct {
	Category        string `json:"category"`
	CategoryKeyHex  string `json:"category_key_hex"`
	OpCodeHex       string `json:"op_code_hex"`
	ValueHex        string `json:"value_hex"`
	BOCHex          string `json:"boc_hex"`
	BOCBase64       string `json:"boc_base64"`
	BOCBase64URL    string `json:"boc_base64url"`
	TonTransferLink string `json:"ton_transfer_link"`
}

type RegistryMessage struct {
	ContractAddress string `json:"contract_address"`
	Operation       string `json:"operation"`
	OpCodeHex       string `json:"op_code_hex"`
	DomainHashHex   string `json:"domain_hash_hex"`
	BagID           string `json:"bag_id"`
	BOCHex          string `json:"boc_hex"`
	BOCBase64       string `json:"boc_base64"`
	TonTransferLink string `json:"ton_transfer_link"`
}

type TonConnectMessage struct {
	Address   string `json:"address"`
	Amount    string `json:"amount"`
	Payload   string `json:"payload"`
	StateInit string `json:"stateInit,omitempty"`
}

type TonConnectPayload struct {
	UniversalLink string              `json:"universal_link"`
	ValidUntil    int64               `json:"validUntil"`
	Messages      []TonConnectMessage `json:"messages"`
}

type AtomicBundle struct {
	WalletVersion string              `json:"wallet_version"`
	ValidUntil    int64               `json:"validUntil"`
	MessageCount  int                 `json:"message_count"`
	Messages      []TonConnectMessage `json:"messages"`
}

type UpdatePlan struct {
	Domain            string             `json:"domain"`
	DomainHash        string             `json:"domain_hash"`
	BagID             string             `json:"bag_id"`
	SiteADNL          string             `json:"site_adnl,omitempty"`
	WalletVersion     string             `json:"wallet_version"`
	DNSAddress        string             `json:"dns_address"`
	AmountNanoton     uint64             `json:"amount_nanoton"`
	StorageRecord     RecordPayload      `json:"storage_record"`
	SiteStorageRecord *RecordPayload     `json:"site_storage_record,omitempty"`
	SiteRecord        *RecordPayload     `json:"site_record,omitempty"`
	RegistryMessage   RegistryMessage    `json:"registry_message"`
	PrimaryLink       string             `json:"primary_link"`
	OnChain           *ResolvedDomain    `json:"on_chain,omitempty"`
	TonConnect        *TonConnectPayload `json:"tonconnect,omitempty"`
}

func NormalizeDomain(raw string) (string, error) {
	d := strings.ToLower(strings.TrimSpace(raw))
	d = strings.TrimSuffix(d, ".")
	if d == "" {
		return "", errors.New("domain is required")
	}
	if !strings.HasSuffix(d, ".ton") {
		return "", fmt.Errorf("domain %q must end with .ton", raw)
	}
	labels := strings.Split(d, ".")
	if len(labels) < 2 {
		return "", fmt.Errorf("domain %q must have a label before .ton", raw)
	}
	for _, lbl := range labels {
		if len(lbl) == 0 || len(lbl) > 63 {
			return "", fmt.Errorf("invalid label %q in domain %q", lbl, raw)
		}
		if lbl[0] == '-' || lbl[len(lbl)-1] == '-' {
			return "", fmt.Errorf("label %q cannot start or end with hyphen", lbl)
		}
		for i := 0; i < len(lbl); i++ {
			ch := lbl[i]
			valid := (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-'
			if !valid {
				return "", fmt.Errorf("invalid character %q in domain %q", ch, raw)
			}
		}
	}
	return d, nil
}

func DomainHash(domain string) ([32]byte, error) {
	norm, err := NormalizeDomain(domain)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256([]byte(norm)), nil
}

func CategoryKey(name string) [32]byte {
	return sha256.Sum256([]byte(name))
}

func CategoryKeyHex(name string) string {
	sum := CategoryKey(name)
	return hex.EncodeToString(sum[:])
}

func StorageCategoryHex() string {
	return CategoryKeyHex("storage")
}

func SiteCategoryHex() string {
	return CategoryKeyHex("site")
}

func BuildUpdatePlan(opts UpdateOptions) (*UpdatePlan, error) {
	domain, err := NormalizeDomain(opts.Domain)
	if err != nil {
		return nil, err
	}
	bagBytes, bagHex, err := decodeHex32(opts.BagID, "bag_id")
	if err != nil {
		return nil, err
	}

	var siteBytes []byte
	var siteHex string
	if strings.TrimSpace(opts.SiteADNL) != "" {
		siteBytes, siteHex, err = decodeHex32(opts.SiteADNL, "site_adnl")
		if err != nil {
			return nil, err
		}
	}

	walletVer := strings.TrimSpace(opts.WalletVersion)
	if walletVer == "" {
		walletVer = DefaultWalletVersion
	}
	amount := opts.AmountNanoton
	if amount == 0 {
		amount = DefaultDNSAmountNanoton
	}
	rawDNSAddr := strings.TrimSpace(opts.DNSAddress)
	if rawDNSAddr == "" && opts.OnChain != nil {
		rawDNSAddr = strings.TrimSpace(opts.OnChain.NFTAddress)
	}
	if rawDNSAddr == "" {
		return nil, fmt.Errorf("DNS NFT contract address for %s is unresolved: pass --dns-address <EQ...> or --global-config to resolve on-chain", domain)
	}
	dnsTarget, err := FormatBounceableAddress(rawDNSAddr)
	if err != nil {
		return nil, fmt.Errorf("invalid DNS NFT address %q: %w", rawDNSAddr, err)
	}

	var registryTarget string
	if rawReg := strings.TrimSpace(opts.RegistryAddress); rawReg != "" {
		registryTarget, err = FormatBounceableAddress(rawReg)
		if err != nil {
			return nil, fmt.Errorf("invalid registry address %q: %w", rawReg, err)
		}
	}

	storageKey := CategoryKey("storage")
	storageValCell := cell.BeginCell().
		MustStoreUInt(uint64(TagDNSStorageAddr), 16).
		MustStoreSlice(bagBytes, 256).
		EndCell()
	storageBOC := buildChangeDNSRecordBOC(opts.QueryID, storageKey, storageValCell)
	storageRec := makeRecordPayload("storage", storageKey, bagHex, storageBOC, dnsTarget, amount)

	siteKey := CategoryKey("site")
	var siteStorageRec *RecordPayload
	var siteRec *RecordPayload
	if siteHex != "" {
		siteValCell := cell.BeginCell().
			MustStoreUInt(uint64(TagDNSADNLAddr), 16).
			MustStoreSlice(siteBytes, 256).
			MustStoreUInt(0, 8).
			EndCell()
		siteBOC := buildChangeDNSRecordBOC(opts.QueryID, siteKey, siteValCell)
		rec := makeRecordPayload("site", siteKey, siteHex, siteBOC, dnsTarget, amount)
		siteRec = &rec
	} else {
		// TEP-81 "site" record pointing to a TON Storage BagID (0x7473), read by Tonutils-Proxy and Tonnet-Browser.
		siteStorageBOC := buildChangeDNSRecordBOC(opts.QueryID, siteKey, storageValCell)
		rec := makeRecordPayload("site", siteKey, bagHex, siteStorageBOC, dnsTarget, amount)
		siteStorageRec = &rec
	}

	domHash := sha256.Sum256([]byte(domain))
	regOp := OpRegistryDeployRelease
	regOpName := "DeployRelease"
	if opts.Rollback {
		regOp = OpRegistryRollbackRelease
		regOpName = "RollbackRelease"
	}
	regCell := cell.BeginCell().
		MustStoreUInt(uint64(regOp), 32).
		MustStoreUInt(opts.QueryID, 64).
		MustStoreSlice(domHash[:], 256).
		MustStoreSlice(bagBytes, 256).
		EndCell()
	regBOC := regCell.ToBOC()
	regB64 := base64.StdEncoding.EncodeToString(regBOC)
	regB64URL := base64.RawURLEncoding.EncodeToString(regBOC)
	regLink := ""
	if registryTarget != "" {
		regLink = formatTonTransferLink(registryTarget, amount, regB64URL)
	}
	regMsg := RegistryMessage{
		ContractAddress: registryTarget,
		Operation:       regOpName,
		OpCodeHex:       fmt.Sprintf("0x%08x", regOp),
		DomainHashHex:   hex.EncodeToString(domHash[:]),
		BagID:           bagHex,
		BOCHex:          hex.EncodeToString(regBOC),
		BOCBase64:       regB64,
		TonTransferLink: regLink,
	}

	primaryLink := storageRec.TonTransferLink
	universalBOCURL := storageRec.BOCBase64URL
	if siteStorageRec != nil {
		primaryLink = siteStorageRec.TonTransferLink
		universalBOCURL = siteStorageRec.BOCBase64URL
	}

	plan := &UpdatePlan{
		Domain:            domain,
		DomainHash:        hex.EncodeToString(domHash[:]),
		BagID:             bagHex,
		SiteADNL:          siteHex,
		WalletVersion:     walletVer,
		DNSAddress:        dnsTarget,
		AmountNanoton:     amount,
		StorageRecord:     storageRec,
		SiteStorageRecord: siteStorageRec,
		SiteRecord:        siteRec,
		RegistryMessage:   regMsg,
		PrimaryLink:       primaryLink,
		OnChain:           opts.OnChain,
	}

	if opts.IncludeTonConnect {
		nowFn := opts.Now
		if nowFn == nil {
			nowFn = func() time.Time { return time.Now().UTC() }
		}
		msgs := make([]TonConnectMessage, 0, 3)
		if siteRec != nil {
			msgs = append(msgs, TonConnectMessage{
				Address: dnsTarget,
				Amount:  strconv.FormatUint(amount, 10),
				Payload: siteRec.BOCBase64,
			})
		} else if siteStorageRec != nil {
			msgs = append(msgs, TonConnectMessage{
				Address: dnsTarget,
				Amount:  strconv.FormatUint(amount, 10),
				Payload: siteStorageRec.BOCBase64,
			})
		}
		msgs = append(msgs, TonConnectMessage{
			Address: dnsTarget,
			Amount:  strconv.FormatUint(amount, 10),
			Payload: storageRec.BOCBase64,
		})
		if registryTarget != "" {
			msgs = append(msgs, TonConnectMessage{
				Address: registryTarget,
				Amount:  strconv.FormatUint(amount, 10),
				Payload: regMsg.BOCBase64,
			})
		}
		plan.TonConnect = &TonConnectPayload{
			UniversalLink: formatTonkeeperLink(dnsTarget, amount, universalBOCURL),
			ValidUntil:    nowFn().Add(10 * time.Minute).Unix(),
			Messages:      msgs,
		}
	}

	return plan, nil
}

// BuildAtomicBundle combines Storage Contract V1 deployment and .ton DNS update messages
// into a single TonConnect multi-message payload for Wallet W5 / Tonkeeper single-click signing.
func BuildAtomicBundle(storageContractMsg *TonConnectMessage, plan *UpdatePlan, includeRegistry bool, now func() time.Time) (*AtomicBundle, error) {
	if storageContractMsg == nil {
		return nil, errors.New("storage contract message is required")
	}
	if strings.TrimSpace(storageContractMsg.Address) == "" || strings.TrimSpace(storageContractMsg.Payload) == "" {
		return nil, errors.New("storage contract message must include address and payload")
	}
	if strings.TrimSpace(storageContractMsg.StateInit) == "" {
		return nil, errors.New("storage contract message must include stateInit")
	}
	if plan == nil {
		return nil, errors.New("dns update plan is required")
	}
	if strings.TrimSpace(plan.StorageRecord.BOCBase64) == "" {
		return nil, errors.New("dns storage record payload is empty")
	}
	if _, err := ValidateTONAddress(plan.DNSAddress); err != nil {
		return nil, fmt.Errorf("dns plan has invalid DNS NFT address %q: %w", plan.DNSAddress, err)
	}

	nowFn := now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	walletVer := strings.TrimSpace(plan.WalletVersion)
	if walletVer == "" {
		walletVer = DefaultWalletVersion
	}

	msgs := make([]TonConnectMessage, 0, 4)
	msgs = append(msgs, *storageContractMsg)
	if plan.SiteRecord != nil && strings.TrimSpace(plan.SiteRecord.BOCBase64) != "" {
		msgs = append(msgs, TonConnectMessage{
			Address: plan.DNSAddress,
			Amount:  strconv.FormatUint(plan.AmountNanoton, 10),
			Payload: plan.SiteRecord.BOCBase64,
		})
	} else if plan.SiteStorageRecord != nil && strings.TrimSpace(plan.SiteStorageRecord.BOCBase64) != "" {
		msgs = append(msgs, TonConnectMessage{
			Address: plan.DNSAddress,
			Amount:  strconv.FormatUint(plan.AmountNanoton, 10),
			Payload: plan.SiteStorageRecord.BOCBase64,
		})
	}
	msgs = append(msgs, TonConnectMessage{
		Address: plan.DNSAddress,
		Amount:  strconv.FormatUint(plan.AmountNanoton, 10),
		Payload: plan.StorageRecord.BOCBase64,
	})
	if includeRegistry && strings.TrimSpace(plan.RegistryMessage.BOCBase64) != "" && strings.TrimSpace(plan.RegistryMessage.ContractAddress) != "" {
		msgs = append(msgs, TonConnectMessage{
			Address: plan.RegistryMessage.ContractAddress,
			Amount:  strconv.FormatUint(plan.AmountNanoton, 10),
			Payload: plan.RegistryMessage.BOCBase64,
		})
	}

	return &AtomicBundle{
		WalletVersion: walletVer,
		ValidUntil:    nowFn().Add(10 * time.Minute).Unix(),
		MessageCount:  len(msgs),
		Messages:      msgs,
	}, nil
}

func SendWebhook(ctx context.Context, webhookURL string, plan *UpdatePlan) error {
	if strings.TrimSpace(webhookURL) == "" {
		return errors.New("webhook URL is empty")
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		return fmt.Errorf("marshal update plan: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("dns webhook returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// Matches TON DNS NFT Item contract and tonutils-go/ton/dns BuildSetSiteRecordPayload.
func buildChangeDNSRecordBOC(queryID uint64, key [32]byte, valueCell *cell.Cell) []byte {
	msgCell := cell.BeginCell().
		MustStoreUInt(uint64(OpChangeDNSRecord), 32).
		MustStoreUInt(queryID, 64).
		MustStoreSlice(key[:], 256).
		MustStoreRef(valueCell).
		EndCell()
	return msgCell.ToBOC()
}

func makeRecordPayload(category string, key [32]byte, valHex string, boc []byte, target string, amount uint64) RecordPayload {
	b64 := base64.StdEncoding.EncodeToString(boc)
	b64URL := base64.RawURLEncoding.EncodeToString(boc)
	return RecordPayload{
		Category:        category,
		CategoryKeyHex:  hex.EncodeToString(key[:]),
		OpCodeHex:       fmt.Sprintf("0x%08x", OpChangeDNSRecord),
		ValueHex:        valHex,
		BOCHex:          hex.EncodeToString(boc),
		BOCBase64:       b64,
		BOCBase64URL:    b64URL,
		TonTransferLink: formatTonTransferLink(target, amount, b64URL),
	}
}

func formatTonTransferLink(target string, amount uint64, binBase64URL string) string {
	q := url.Values{}
	q.Set("amount", strconv.FormatUint(amount, 10))
	q.Set("bin", binBase64URL)
	return "ton://transfer/" + url.PathEscape(target) + "?" + q.Encode()
}

func formatTonkeeperLink(target string, amount uint64, binBase64URL string) string {
	q := url.Values{}
	q.Set("amount", strconv.FormatUint(amount, 10))
	q.Set("bin", binBase64URL)
	return "https://app.tonkeeper.com/transfer/" + url.PathEscape(target) + "?" + q.Encode()
}

func decodeHex32(raw, field string) ([]byte, string, error) {
	cleaned := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "0x"))
	if len(cleaned) != 64 {
		return nil, "", fmt.Errorf("%s must be 64 hex characters, got %d", field, len(cleaned))
	}
	b, err := hex.DecodeString(cleaned)
	if err != nil {
		return nil, "", fmt.Errorf("invalid %s hex: %w", field, err)
	}
	return b, cleaned, nil
}
