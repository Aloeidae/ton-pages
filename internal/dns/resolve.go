package dns

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	tonaddress "github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/liteclient"
	"github.com/xssnick/tonutils-go/ton"
	tondns "github.com/xssnick/tonutils-go/ton/dns"
)

const (
	DefaultMainnetGlobalConfig = "https://ton-blockchain.github.io/global.config.json"
	DefaultResolveTimeout      = 15 * time.Second
)

type ResolveOptions struct {
	GlobalConfig string
	Liteserver   string
	Timeout      time.Duration
}

type ResolvedDomain struct {
	Domain         string `json:"domain"`
	NFTAddress     string `json:"nft_address,omitempty"`
	SiteRecordType string `json:"site_record_type,omitempty"`
	SiteBagID      string `json:"site_bag_id,omitempty"`
	SiteADNL       string `json:"site_adnl,omitempty"`
	StorageBagID   string `json:"storage_bag_id,omitempty"`
	WalletAddress  string `json:"wallet_address,omitempty"`
	OwnerAddress   string `json:"owner_address,omitempty"`
}

func (r *ResolvedDomain) EffectiveBagID() string {
	if r == nil {
		return ""
	}
	if r.SiteBagID != "" {
		return r.SiteBagID
	}
	return r.StorageBagID
}

func LoadGlobalConfig(ctx context.Context, pathOrURL string) (*liteclient.GlobalConfig, error) {
	src := strings.TrimSpace(pathOrURL)
	if src == "" {
		src = DefaultMainnetGlobalConfig
	}
	if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
		cfg, err := liteclient.GetConfigFromUrl(ctx, src)
		if err != nil {
			return nil, fmt.Errorf("fetch global config %q: %w", src, err)
		}
		return cfg, nil
	}
	cfg, err := liteclient.GetConfigFromFile(src)
	if err != nil {
		return nil, fmt.Errorf("load global config file %q: %w", src, err)
	}
	return cfg, nil
}

func ParseLiteserverSpec(spec string) (addr string, pubKeyBase64 string, err error) {
	cleaned := strings.TrimSpace(spec)
	if cleaned == "" {
		return "", "", errors.New("liteserver spec is empty")
	}
	parts := strings.Split(cleaned, ":")
	if len(parts) < 3 {
		return "", "", fmt.Errorf("invalid liteserver %q: expected host:port:base64_pubkey", spec)
	}
	pubKeyBase64 = strings.TrimSpace(parts[len(parts)-1])
	addr = strings.TrimSpace(strings.Join(parts[:len(parts)-1], ":"))
	if addr == "" || pubKeyBase64 == "" {
		return "", "", fmt.Errorf("invalid liteserver %q: host:port and pubkey are required", spec)
	}
	return addr, pubKeyBase64, nil
}

func ConnectLiteClient(ctx context.Context, opts ResolveOptions) (*liteclient.ConnectionPool, ton.APIClientWrapped, *liteclient.GlobalConfig, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultResolveTimeout
	}
	connCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	pool := liteclient.NewConnectionPool()
	var cfg *liteclient.GlobalConfig

	if ls := strings.TrimSpace(opts.Liteserver); ls != "" {
		addr, pubKey, err := ParseLiteserverSpec(ls)
		if err != nil {
			return nil, nil, nil, err
		}
		if err := pool.AddConnection(connCtx, addr, pubKey); err != nil {
			return nil, nil, nil, fmt.Errorf("connect liteserver %s: %w", addr, err)
		}
	} else {
		var err error
		cfg, err = LoadGlobalConfig(connCtx, opts.GlobalConfig)
		if err != nil {
			return nil, nil, nil, err
		}
		if err := pool.AddConnectionsFromConfig(connCtx, cfg); err != nil {
			return nil, nil, nil, fmt.Errorf("connect liteservers from global config: %w", err)
		}
	}

	api := ton.NewAPIClient(pool).WithRetry(2)
	return pool, api, cfg, nil
}

func ParseDomainRecords(domain string, d *tondns.Domain) *ResolvedDomain {
	out := &ResolvedDomain{Domain: domain}
	if d == nil {
		return out
	}
	if d.ItemEditableClient != nil && d.ItemClient != nil {
		if nftAddr := d.GetNFTAddress(); nftAddr != nil {
			out.NFTAddress = nftAddr.Bounce(true).String()
		}
	}
	if d.Records == nil {
		return out
	}

	if siteVal, inStorage := d.GetSiteRecord(); len(siteVal) == 32 {
		hexVal := hex.EncodeToString(siteVal)
		if inStorage {
			out.SiteRecordType = "storage"
			out.SiteBagID = hexVal
		} else {
			out.SiteRecordType = "adnl"
			out.SiteADNL = hexVal
		}
	}

	if bagHex := extractStorageBagID(d); bagHex != "" {
		out.StorageBagID = bagHex
	}

	if wallet := d.GetWalletRecord(); wallet != nil {
		out.WalletAddress = wallet.String()
	}

	return out
}

func extractStorageBagID(d *tondns.Domain) string {
	rec := d.GetRecord("storage")
	if rec == nil {
		return ""
	}
	loader, err := rec.BeginParse()
	if err != nil {
		return ""
	}
	if loader.RefsNum() > 0 {
		ref, err := loader.LoadRef()
		if err != nil {
			return ""
		}
		loader = ref
	}
	tag, err := loader.LoadUInt(16)
	if err != nil || tag != uint64(TagDNSStorageAddr) {
		return ""
	}
	bagBytes, err := loader.LoadSlice(256)
	if err != nil || len(bagBytes) != 32 {
		return ""
	}
	return hex.EncodeToString(bagBytes)
}

func ResolveOnChain(ctx context.Context, rawDomain string, opts ResolveOptions) (*ResolvedDomain, error) {
	domain, err := NormalizeDomain(rawDomain)
	if err != nil {
		return nil, err
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultResolveTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	pool, api, _, err := ConnectLiteClient(reqCtx, opts)
	if err != nil {
		return nil, err
	}
	defer pool.Stop()

	stickyCtx := pool.StickyContext(reqCtx)
	root, err := tondns.GetRootContractAddr(stickyCtx, api)
	if err != nil {
		return nil, fmt.Errorf("resolve TON DNS root contract: %w", err)
	}

	dnsClient := tondns.NewDNSClient(api, root)
	dom, err := dnsClient.Resolve(stickyCtx, domain)
	if err != nil {
		return nil, fmt.Errorf("resolve %s on-chain: %w", domain, err)
	}

	res := ParseDomainRecords(domain, dom)
	if dom.ItemEditableClient != nil {
		if nftData, nftErr := dom.GetNFTData(stickyCtx); nftErr == nil && nftData != nil && nftData.OwnerAddress != nil {
			res.OwnerAddress = nftData.OwnerAddress.String()
		}
	}
	return res, nil
}

func ResolveDomainNFTAddress(ctx context.Context, rawDomain string, opts ResolveOptions) (string, error) {
	resolved, err := ResolveOnChain(ctx, rawDomain, opts)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(resolved.NFTAddress) == "" {
		return "", fmt.Errorf("domain %s resolved without an NFT contract address", resolved.Domain)
	}
	return resolved.NFTAddress, nil
}

func ValidateTONAddress(raw string) (*tonaddress.Address, error) {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return nil, errors.New("TON address is empty")
	}
	if addr, err := tonaddress.ParseAddr(cleaned); err == nil {
		return addr, nil
	}
	if strings.Contains(cleaned, ":") {
		if addr, err := tonaddress.ParseRawAddr(cleaned); err == nil {
			return addr, nil
		}
	}
	return nil, fmt.Errorf("invalid TON address %q", raw)
}

func FormatBounceableAddress(raw string) (string, error) {
	addr, err := ValidateTONAddress(raw)
	if err != nil {
		return "", err
	}
	return addr.Bounce(true).String(), nil
}

func FormatRawAddress(raw string) (string, error) {
	addr, err := ValidateTONAddress(raw)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d:%x", addr.Workchain(), addr.Data()), nil
}

func AddressesEqual(a, b string) bool {
	addrA, errA := ValidateTONAddress(a)
	if errA != nil {
		return false
	}
	addrB, errB := ValidateTONAddress(b)
	if errB != nil {
		return false
	}
	return addrA.Workchain() == addrB.Workchain() && bytes.Equal(addrA.Data(), addrB.Data())
}
