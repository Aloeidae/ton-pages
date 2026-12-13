package pinner

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	tonaddress "github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/adnl"
	"github.com/xssnick/tonutils-go/adnl/dht"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-storage-provider/pkg/contract"
	"github.com/xssnick/tonutils-storage-provider/pkg/transport"
	storageprovider "github.com/xssnick/tonutils-storage/provider"

	"github.com/Aloeidae/ton-pages/internal/bag"
	"github.com/Aloeidae/ton-pages/internal/dns"
)

const (
	// Extra balance attached to a new TON Storage Contract V1 for deploy gas and proof overhead.
	DefaultContractGasReserveNanoton uint64 = 100_000_000
	OpModifyStorageProviders         uint32 = 0x3dc680ae
)

type TONProviderTransport interface {
	GetStorageRates(ctx context.Context, providerKey []byte, size uint64) (*transport.StorageRatesResponse, error)
	RequestStorageInfo(ctx context.Context, providerKey []byte, contractAddr *tonaddress.Address, byteToProof uint64) (*transport.StorageResponse, error)
	Close()
}

type ContractProvidersFetcher func(ctx context.Context, contractAddr *tonaddress.Address, globalConfig string) ([]contract.ProviderDataV1, error)

type OnChainProviderStatus struct {
	ProviderKeyHex   string `json:"provider_key_hex"`
	RatePerMBNanoton uint64 `json:"rate_per_mb_nanoton"`
	MaxSpanSec       uint32 `json:"max_span_sec"`
	LastProofAt      int64  `json:"last_proof_at"`
	ByteToProof      uint64 `json:"byte_to_proof"`
	Nonce            uint64 `json:"nonce"`
}

type OnChainContractStatus struct {
	ContractAddress       string                  `json:"contract_address"`
	Deployed              bool                    `json:"deployed"`
	BagID                 string                  `json:"bag_id,omitempty"`
	RootHash              string                  `json:"root_hash,omitempty"`
	OwnerAddress          string                  `json:"owner_address,omitempty"`
	TotalSize             uint64                  `json:"total_size,omitempty"`
	PieceSize             uint64                  `json:"piece_size,omitempty"`
	BalanceNanoton        uint64                  `json:"balance_nanoton"`
	DailyBurnNanoton      uint64                  `json:"daily_burn_nanoton"`
	EstimatedDaysLeft     float64                 `json:"estimated_days_left"`
	Providers             []OnChainProviderStatus `json:"providers,omitempty"`
}

type ADNLProviderTransport struct {
	priv   ed25519.PrivateKey
	gate   *adnl.Gateway
	dht    *dht.Client
	client *transport.Client
}

func NewADNLProviderTransport(ctx context.Context, globalConfig string) (*ADNLProviderTransport, error) {
	cfg, err := dns.LoadGlobalConfig(ctx, globalConfig)
	if err != nil {
		return nil, err
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate ephemeral adnl key: %w", err)
	}
	gate := adnl.NewGateway(priv)
	if err := gate.StartClient(); err != nil {
		for i := range priv {
			priv[i] = 0
		}
		return nil, fmt.Errorf("start adnl gateway client: %w", err)
	}
	dhtClient, err := dht.NewClientFromConfig(gate, cfg)
	if err != nil {
		_ = gate.Close()
		for i := range priv {
			priv[i] = 0
		}
		return nil, fmt.Errorf("create dht client: %w", err)
	}
	return &ADNLProviderTransport{
		priv:   priv,
		gate:   gate,
		dht:    dhtClient,
		client: transport.NewClient(gate, dhtClient),
	}, nil
}

func (a *ADNLProviderTransport) GetStorageRates(ctx context.Context, providerKey []byte, size uint64) (*transport.StorageRatesResponse, error) {
	return a.client.GetStorageRates(ctx, providerKey, size)
}

func (a *ADNLProviderTransport) RequestStorageInfo(ctx context.Context, providerKey []byte, contractAddr *tonaddress.Address, byteToProof uint64) (*transport.StorageResponse, error) {
	return a.client.RequestStorageInfo(ctx, providerKey, contractAddr, byteToProof)
}

func (a *ADNLProviderTransport) Close() {
	if a.dht != nil {
		a.dht.Close()
	}
	if a.gate != nil {
		_ = a.gate.Close()
	}
	for i := range a.priv {
		a.priv[i] = 0
	}
}

type StorageContractProviderEntry struct {
	ProviderKeyHex      string `json:"provider_key_hex"`
	MaxSpan             uint32 `json:"max_span"`
	RatePerMBDayNanoton uint64 `json:"rate_per_mb_day_nanoton"`
	EstimatedCostNanoton uint64 `json:"estimated_cost_nanoton"`
}

type StorageContractPayload struct {
	ContractAddress      string                         `json:"contract_address"`
	OwnerAddress         string                         `json:"owner_address"`
	BagID                string                         `json:"bag_id"`
	RootHash             string                         `json:"root_hash"`
	TotalSize            uint64                         `json:"total_size"`
	PieceSize            uint32                         `json:"piece_size"`
	LeaseDays            int                            `json:"lease_days"`
	FundingAmountNanoton uint64                         `json:"funding_amount_nanoton"`
	OpCodeHex            string                         `json:"op_code_hex"`
	Providers            []StorageContractProviderEntry `json:"providers"`
	BodyBOCHex           string                         `json:"body_boc_hex"`
	BodyBOCBase64        string                         `json:"body_boc_base64"`
	BodyBOCBase64URL     string                         `json:"body_boc_base64url"`
	StateInitBOCHex      string                         `json:"state_init_boc_hex"`
	StateInitBOCBase64   string                         `json:"state_init_boc_base64"`
	StateInitBOCBase64URL string                        `json:"state_init_boc_base64url"`
	TonTransferLink      string                         `json:"ton_transfer_link"`
	TonkeeperLink        string                         `json:"tonkeeper_link"`
	TonConnectMessage    dns.TonConnectMessage          `json:"tonconnect_message"`
}

func ParseTONProviderKey(spec string) (keyBytes []byte, normalizedHex string, ok bool) {
	s := strings.TrimSpace(spec)
	for _, prefix := range []string{"ton-provider://", "ton-provider:", "provider://", "provider:", "ton://"} {
		if strings.HasPrefix(strings.ToLower(s), prefix) {
			s = s[len(prefix):]
			break
		}
	}
	s = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "0x")
	if len(s) != 64 {
		return nil, "", false
	}
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 {
		return nil, "", false
	}
	return b, s, true
}

func isHTTPProvider(spec string) bool {
	s := strings.ToLower(strings.TrimSpace(spec))
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

func (c *Client) pinTONProviders(ctx context.Context, opts PinOptions, bagID string, providers []string, replicas, leaseDays int) (*PinResult, error) {
	totalSize := opts.TotalSize
	pieceSize := opts.PieceSize
	rootHashHex := strings.ToLower(strings.TrimSpace(opts.RootHash))

	if opts.BagDir != "" {
		ti, _, err := bag.LoadTorrentInfo(opts.BagDir)
		if err != nil {
			return nil, fmt.Errorf("load torrent info for storage contract: %w", err)
		}
		if totalSize <= 0 {
			totalSize = int64(ti.FileSize)
		}
		if pieceSize <= 0 {
			pieceSize = int64(ti.PieceSize)
		}
		if rootHashHex == "" {
			rootHashHex = hex.EncodeToString(ti.RootHash)
		}
	}
	if totalSize <= 0 {
		return nil, errors.New("total_size is required for TON Storage provider pinning (pass --bag <dir>)")
	}
	if pieceSize <= 0 {
		pieceSize = bag.DefaultChunkSize
	}

	tr := c.TONTransport
	var closeTransport func()
	if tr == nil {
		adnlTr, err := NewADNLProviderTransport(ctx, opts.GlobalConfig)
		if err != nil {
			return nil, fmt.Errorf("initialize TON Storage provider ADNL transport: %w", err)
		}
		tr = adnlTr
		closeTransport = adnlTr.Close
	}
	if closeTransport != nil {
		defer closeTransport()
	}

	type probedTON struct {
		probed   ProbedProvider
		keyBytes []byte
		keyHex   string
		offer    storageprovider.Offer
	}

	results := make([]probedTON, len(providers))
	var wg sync.WaitGroup
	for i, spec := range providers {
		wg.Add(1)
		go func(idx int, rawSpec string) {
			defer wg.Done()
			keyBytes, keyHex, ok := ParseTONProviderKey(rawSpec)
			if !ok {
				results[idx] = probedTON{
					probed: ProbedProvider{
						URL:      rawSpec,
						Eligible: false,
						Reason:   "invalid TON Storage provider key (expected 64 hex chars)",
					},
				}
				return
			}

			start := time.Now()
			probeCtx, cancel := context.WithTimeout(ctx, c.probeTimeout())
			ratesResp, err := tr.GetStorageRates(probeCtx, keyBytes, uint64(totalSize))
			cancel()
			latency := time.Since(start).Milliseconds()

			p := ProbedProvider{
				URL:       "provider:" + keyHex,
				LatencyMs: latency,
			}
			if err != nil {
				p.Eligible = false
				p.Reason = err.Error()
				results[idx] = probedTON{probed: p, keyBytes: keyBytes, keyHex: keyHex}
				return
			}

			rateNano := new(big.Int).SetBytes(ratesResp.RatePerMBDay)
			minBountyNano := new(big.Int).SetBytes(ratesResp.MinBounty)
			rates := &storageprovider.ProviderRates{
				Available:        ratesResp.Available,
				RatePerMBDay:     tlb.FromNanoTON(rateNano),
				MinBounty:        tlb.FromNanoTON(minBountyNano),
				SpaceAvailableMB: ratesResp.SpaceAvailableMB,
				MinSpan:          ratesResp.MinSpan,
				MaxSpan:          ratesResp.MaxSpan,
				Size:             uint64(totalSize),
			}

			offer := storageprovider.CalculateBestProviderOffer(rates)
			estCost := mulUint64Saturating(bigIntToUint64(offer.PerDayNano), uint64(leaseDays))
			availBytes := mulInt64Saturating(int64(ratesResp.SpaceAvailableMB), 1024*1024)
			healthy := ratesResp.Available

			p.Info = ProviderInfo{
				ProviderID:           keyHex,
				Address:              tonaddress.NewAddress(0, 0, keyBytes).String(),
				Healthy:              &healthy,
				Status:               boolStatus(ratesResp.Available),
				PricePerMBDayNanoton: bigIntToUint64(offer.RatePerMBNano),
				MinSpanSec:           int64(ratesResp.MinSpan),
				MaxSpanSec:           int64(offer.Span),
				AvailableBytes:       availBytes,
			}
			p.EstimatedPriceNanoton = estCost

			switch {
			case !ratesResp.Available:
				p.Eligible = false
				p.Reason = "provider reports unavailable"
			case availBytes > 0 && totalSize > availBytes:
				p.Eligible = false
				p.Reason = fmt.Sprintf("insufficient free space (%d < %d)", availBytes, totalSize)
			case opts.MaxPriceNanoton > 0 && estCost > opts.MaxPriceNanoton:
				p.Eligible = false
				p.Reason = fmt.Sprintf("estimated cost %d exceeds max %d nanoton", estCost, opts.MaxPriceNanoton)
			default:
				p.Eligible = true
			}

			results[idx] = probedTON{
				probed:   p,
				keyBytes: keyBytes,
				keyHex:   keyHex,
				offer:    offer,
			}
		}(i, spec)
	}
	wg.Wait()

	probed := make([]ProbedProvider, len(results))
	eligible := make([]probedTON, 0, len(results))
	for i, r := range results {
		probed[i] = r.probed
		if r.probed.Eligible {
			eligible = append(eligible, r)
		}
	}

	sort.Slice(eligible, func(i, j int) bool {
		if eligible[i].probed.EstimatedPriceNanoton != eligible[j].probed.EstimatedPriceNanoton {
			return eligible[i].probed.EstimatedPriceNanoton < eligible[j].probed.EstimatedPriceNanoton
		}
		return eligible[i].keyHex < eligible[j].keyHex
	})

	result := &PinResult{
		Mode:     ModeTONProvider,
		BagID:    bagID,
		DryRun:   opts.DryRun,
		Replicas: replicas,
		Probed:   probed,
	}

	if len(eligible) < replicas {
		for _, e := range eligible {
			result.Selected = append(result.Selected, e.probed.URL)
		}
		firstReason := ""
		for _, p := range probed {
			if !p.Eligible && p.Reason != "" {
				firstReason = p.Reason
				break
			}
		}
		if firstReason != "" {
			return result, fmt.Errorf("insufficient eligible TON Storage providers: found %d, need %d (first probe error: %s)", len(eligible), replicas, firstReason)
		}
		return result, fmt.Errorf("insufficient eligible TON Storage providers: found %d, need %d", len(eligible), replicas)
	}

	chosen := eligible[:replicas]
	for _, ch := range chosen {
		result.Selected = append(result.Selected, ch.probed.URL)
	}

	if opts.DryRun {
		return result, nil
	}

	if rootHashHex == "" {
		return result, errors.New("root_hash is required to build TON Storage V1 contract payload (pass --bag <dir>)")
	}
	ownerAddr, err := dns.ValidateTONAddress(opts.OwnerAddress)
	if err != nil {
		return result, fmt.Errorf("--owner-address is required for on-chain TON Storage contract payload: %w", err)
	}

	entries := make([]StorageContractProviderEntry, 0, len(chosen))
	for _, ch := range chosen {
		entries = append(entries, StorageContractProviderEntry{
			ProviderKeyHex:       ch.keyHex,
			MaxSpan:              ch.offer.Span,
			RatePerMBDayNanoton:  bigIntToUint64(ch.offer.RatePerMBNano),
			EstimatedCostNanoton: ch.probed.EstimatedPriceNanoton,
		})
	}

	entries = c.mergeOnChainContractProviders(
		ctx,
		bagID,
		rootHashHex,
		uint64(totalSize),
		uint32(pieceSize),
		ownerAddr,
		entries,
		leaseDays,
		opts.GlobalConfig,
	)

	contractPayload, err := BuildStorageContractPayload(
		bagID,
		rootHashHex,
		uint64(totalSize),
		uint32(pieceSize),
		ownerAddr,
		entries,
		leaseDays,
	)
	if err != nil {
		return result, err
	}
	result.StorageContract = contractPayload

	nowTs := c.now().Unix()
	expiresAt := nowTs + int64(leaseDays)*86400
	for _, e := range entries {
		result.Leases = append(result.Leases, ProviderLease{
			Mode:                ModeTONProvider,
			ProviderURL:         "provider:" + e.ProviderKeyHex,
			ProviderID:          e.ProviderKeyHex,
			ContractAddress:     contractPayload.ContractAddress,
			OwnerAddress:        ownerAddr.String(),
			Status:              "pending_funding",
			PriceNanoton:        e.EstimatedCostNanoton,
			RatePerMBDayNanoton: e.RatePerMBDayNanoton,
			MaxSpan:             e.MaxSpan,
			PinnedAt:            nowTs,
			ExpiresAt:           expiresAt,
		})
	}

	return result, nil
}

// BuildTONStorageContract builds a Storage Contract V1 payload and lease records from
// already-probed provider entries without re-probing ADNL/DHT.
func (c *Client) BuildTONStorageContract(
	ctx context.Context,
	opts PinOptions,
	entries []StorageContractProviderEntry,
) (*StorageContractPayload, []ProviderLease, error) {
	bagID := strings.ToLower(strings.TrimSpace(opts.BagID))
	if !bag.IsValidBagID(bagID) {
		return nil, nil, fmt.Errorf("invalid bag id %q", opts.BagID)
	}
	leaseDays := opts.LeaseDays
	if leaseDays <= 0 {
		leaseDays = DefaultLeaseDays
	}
	totalSize := opts.TotalSize
	pieceSize := opts.PieceSize
	rootHashHex := strings.ToLower(strings.TrimSpace(opts.RootHash))
	if opts.BagDir != "" && (totalSize <= 0 || pieceSize <= 0 || rootHashHex == "") {
		ti, _, err := bag.LoadTorrentInfo(opts.BagDir)
		if err != nil {
			return nil, nil, fmt.Errorf("load torrent info for storage contract: %w", err)
		}
		if totalSize <= 0 {
			totalSize = int64(ti.FileSize)
		}
		if pieceSize <= 0 {
			pieceSize = int64(ti.PieceSize)
		}
		if rootHashHex == "" {
			rootHashHex = hex.EncodeToString(ti.RootHash)
		}
	}
	if totalSize <= 0 {
		return nil, nil, errors.New("total_size is required for TON Storage contract payload")
	}
	if pieceSize <= 0 {
		pieceSize = bag.DefaultChunkSize
	}
	if rootHashHex == "" {
		return nil, nil, errors.New("root_hash is required to build TON Storage V1 contract payload")
	}
	ownerAddr, err := dns.ValidateTONAddress(opts.OwnerAddress)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid owner address: %w", err)
	}
	if len(entries) == 0 {
		return nil, nil, errors.New("at least one storage provider entry is required")
	}

	merged := c.mergeOnChainContractProviders(
		ctx,
		bagID,
		rootHashHex,
		uint64(totalSize),
		uint32(pieceSize),
		ownerAddr,
		entries,
		leaseDays,
		opts.GlobalConfig,
	)

	payload, err := BuildStorageContractPayload(
		bagID,
		rootHashHex,
		uint64(totalSize),
		uint32(pieceSize),
		ownerAddr,
		merged,
		leaseDays,
	)
	if err != nil {
		return nil, nil, err
	}

	nowTs := c.now().Unix()
	expiresAt := nowTs + int64(leaseDays)*86400
	leases := make([]ProviderLease, 0, len(merged))
	for _, e := range merged {
		leases = append(leases, ProviderLease{
			Mode:                ModeTONProvider,
			ProviderURL:         "provider:" + e.ProviderKeyHex,
			ProviderID:          e.ProviderKeyHex,
			ContractAddress:     payload.ContractAddress,
			OwnerAddress:        ownerAddr.String(),
			Status:              "pending_funding",
			PriceNanoton:        e.EstimatedCostNanoton,
			RatePerMBDayNanoton: e.RatePerMBDayNanoton,
			MaxSpan:             e.MaxSpan,
			PinnedAt:            nowTs,
			ExpiresAt:           expiresAt,
		})
	}
	return payload, leases, nil
}

// MergeStorageContractProviders preserves existing on-chain V1 providers when updating
// an already-deployed Storage Contract V1 (whose 0x3dc680ae op replaces the full provider dict).
func MergeStorageContractProviders(
	existing []contract.ProviderDataV1,
	desired []StorageContractProviderEntry,
	totalSize uint64,
	leaseDays int,
) []StorageContractProviderEntry {
	if len(existing) == 0 {
		return desired
	}
	merged := make([]StorageContractProviderEntry, 0, len(existing)+len(desired))
	seen := make(map[string]struct{}, len(existing)+len(desired))

	// Keep existing entries with their on-chain (MaxSpan, RatePerMB) so proof state is not reset.
	for _, ex := range existing {
		if len(ex.Key) != 32 {
			continue
		}
		keyHex := hex.EncodeToString(ex.Key)
		rateNano := bigIntToUint64(ex.RatePerMB.Nano())
		est := EstimateLeaseCostNanoton(int64(totalSize), leaseDays, rateNano)
		merged = append(merged, StorageContractProviderEntry{
			ProviderKeyHex:       keyHex,
			MaxSpan:              ex.MaxSpan,
			RatePerMBDayNanoton:  rateNano,
			EstimatedCostNanoton: est,
		})
		seen[keyHex] = struct{}{}
	}
	for _, d := range desired {
		keyHex := strings.ToLower(strings.TrimSpace(d.ProviderKeyHex))
		if _, exists := seen[keyHex]; exists {
			continue
		}
		seen[keyHex] = struct{}{}
		merged = append(merged, d)
	}
	return merged
}

func (c *Client) mergeOnChainContractProviders(
	ctx context.Context,
	bagIDHex, rootHashHex string,
	totalSize uint64,
	pieceSize uint32,
	ownerAddr *tonaddress.Address,
	desired []StorageContractProviderEntry,
	leaseDays int,
	globalConfig string,
) []StorageContractProviderEntry {
	fetcher := c.FetchContractProviders
	if fetcher == nil {
		if strings.TrimSpace(globalConfig) == "" {
			return desired
		}
		fetcher = fetchOnChainContractProviders
	}
	contractAddr, err := DeriveStorageContractV1Address(bagIDHex, rootHashHex, totalSize, pieceSize, ownerAddr)
	if err != nil {
		return desired
	}
	fetchCtx, cancel := context.WithTimeout(ctx, c.probeTimeout())
	defer cancel()
	existing, err := fetcher(fetchCtx, contractAddr, globalConfig)
	if err != nil || len(existing) == 0 {
		return desired
	}
	return MergeStorageContractProviders(existing, desired, totalSize, leaseDays)
}

func DeriveStorageContractV1Address(
	bagIDHex, rootHashHex string,
	totalSize uint64,
	pieceSize uint32,
	ownerAddr *tonaddress.Address,
) (*tonaddress.Address, error) {
	if ownerAddr == nil {
		return nil, errors.New("owner address is required")
	}
	bagBytes, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(bagIDHex)))
	if err != nil || len(bagBytes) != 32 {
		return nil, fmt.Errorf("invalid bag_id %q", bagIDHex)
	}
	rootBytes, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(rootHashHex)))
	if err != nil || len(rootBytes) != 32 {
		return nil, fmt.Errorf("invalid root_hash %q", rootHashHex)
	}
	addr, _, _, err := contract.PrepareV1DeployData(bagBytes, rootBytes, totalSize, pieceSize, ownerAddr, nil)
	if err != nil {
		return nil, err
	}
	return addr, nil
}

func fetchOnChainContractProviders(ctx context.Context, contractAddr *tonaddress.Address, globalConfig string) ([]contract.ProviderDataV1, error) {
	pool, api, _, err := dns.ConnectLiteClient(ctx, dns.ResolveOptions{GlobalConfig: globalConfig, Timeout: 10 * time.Second})
	if err != nil {
		return nil, err
	}
	defer pool.Stop()

	stickyCtx := pool.StickyContext(ctx)
	master, err := api.CurrentMasterchainInfo(stickyCtx)
	if err != nil {
		return nil, err
	}
	providers, _, err := contract.GetProvidersV1(stickyCtx, api, master, contractAddr)
	if err != nil {
		return nil, err
	}
	return providers, nil
}

func InspectStorageContractV1(ctx context.Context, contractAddrStr string, opts dns.ResolveOptions) (*OnChainContractStatus, error) {
	contractAddr, err := dns.ValidateTONAddress(contractAddrStr)
	if err != nil {
		return nil, err
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = dns.DefaultResolveTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	pool, api, _, err := dns.ConnectLiteClient(reqCtx, opts)
	if err != nil {
		return nil, err
	}
	defer pool.Stop()

	stickyCtx := pool.StickyContext(reqCtx)
	master, err := api.CurrentMasterchainInfo(stickyCtx)
	if err != nil {
		return nil, fmt.Errorf("get masterchain info: %w", err)
	}

	out := &OnChainContractStatus{
		ContractAddress: contractAddr.Bounce(true).String(),
	}

	providers, balance, err := contract.GetProvidersV1(stickyCtx, api, master, contractAddr)
	if err != nil {
		if errors.Is(err, contract.ErrNotDeployed) {
			return out, nil
		}
		return nil, err
	}
	out.Deployed = true
	out.BalanceNanoton = bigIntToUint64(balance.Nano())

	info, infoErr := contract.GetStorageInfoV1(stickyCtx, api, master, contractAddr)
	if infoErr == nil && info != nil {
		out.BagID = hex.EncodeToString(info.TorrentHash)
		out.RootHash = hex.EncodeToString(info.MerkleHash)
		out.TotalSize = info.Size
		out.PieceSize = info.ChunkSize
		if info.OwnerAddr != nil {
			out.OwnerAddress = info.OwnerAddr.String()
		}
	}

	var dailyBurn uint64
	out.Providers = make([]OnChainProviderStatus, 0, len(providers))
	for _, pr := range providers {
		rateNano := bigIntToUint64(pr.RatePerMB.Nano())
		if out.TotalSize > 0 {
			dailyBurn = addUint64Saturating(dailyBurn, EstimateLeaseCostNanoton(int64(out.TotalSize), 1, rateNano))
		} else {
			dailyBurn = addUint64Saturating(dailyBurn, rateNano)
		}
		out.Providers = append(out.Providers, OnChainProviderStatus{
			ProviderKeyHex:   hex.EncodeToString(pr.Key),
			RatePerMBNanoton: rateNano,
			MaxSpanSec:       pr.MaxSpan,
			LastProofAt:      pr.LastProofAt.UTC().Unix(),
			ByteToProof:      pr.ByteToProof,
			Nonce:            pr.Nonce,
		})
	}
	out.DailyBurnNanoton = dailyBurn
	if dailyBurn > 0 && out.BalanceNanoton > 0 {
		out.EstimatedDaysLeft = float64(out.BalanceNanoton) / float64(dailyBurn)
	}
	return out, nil
}

func BuildStorageContractPayload(
	bagIDHex string,
	rootHashHex string,
	totalSize uint64,
	pieceSize uint32,
	ownerAddr *tonaddress.Address,
	providers []StorageContractProviderEntry,
	leaseDays int,
) (*StorageContractPayload, error) {
	if ownerAddr == nil {
		return nil, errors.New("owner address is required")
	}
	if len(providers) == 0 {
		return nil, errors.New("at least one storage provider entry is required")
	}
	bagBytes, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(bagIDHex)))
	if err != nil || len(bagBytes) != 32 {
		return nil, fmt.Errorf("invalid bag_id %q", bagIDHex)
	}
	rootBytes, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(rootHashHex)))
	if err != nil || len(rootBytes) != 32 {
		return nil, fmt.Errorf("invalid root_hash %q", rootHashHex)
	}
	if leaseDays <= 0 {
		leaseDays = DefaultLeaseDays
	}

	contractProviders := make([]contract.ProviderV1, 0, len(providers))
	var totalLeaseCost uint64
	for _, p := range providers {
		keyBytes, _, ok := ParseTONProviderKey(p.ProviderKeyHex)
		if !ok {
			return nil, fmt.Errorf("invalid provider key %q", p.ProviderKeyHex)
		}
		contractProviders = append(contractProviders, contract.ProviderV1{
			Address:       tonaddress.NewAddress(0, 0, keyBytes),
			MaxSpan:       p.MaxSpan,
			PricePerMBDay: tlb.FromNanoTON(new(big.Int).SetUint64(p.RatePerMBDayNanoton)),
		})
		totalLeaseCost = addUint64Saturating(totalLeaseCost, p.EstimatedCostNanoton)
	}

	contractAddr, stateInit, bodyCell, err := contract.PrepareV1DeployData(
		bagBytes,
		rootBytes,
		totalSize,
		pieceSize,
		ownerAddr,
		contractProviders,
	)
	if err != nil {
		return nil, fmt.Errorf("prepare TON Storage V1 contract data: %w", err)
	}

	siCell, err := tlb.ToCell(stateInit)
	if err != nil {
		return nil, fmt.Errorf("serialize storage contract state init: %w", err)
	}

	bodyBOC := bodyCell.ToBOC()
	siBOC := siCell.ToBOC()

	funding := addUint64Saturating(totalLeaseCost, DefaultContractGasReserveNanoton)
	bodyB64 := base64.StdEncoding.EncodeToString(bodyBOC)
	bodyB64URL := base64.RawURLEncoding.EncodeToString(bodyBOC)
	siB64 := base64.StdEncoding.EncodeToString(siBOC)
	siB64URL := base64.RawURLEncoding.EncodeToString(siBOC)

	q := url.Values{}
	q.Set("amount", strconv.FormatUint(funding, 10))
	q.Set("bin", bodyB64URL)
	q.Set("init", siB64URL)

	addrStr := contractAddr.String()
	tonLink := "ton://transfer/" + url.PathEscape(addrStr) + "?" + q.Encode()
	tkLink := "https://app.tonkeeper.com/transfer/" + url.PathEscape(addrStr) + "?" + q.Encode()

	return &StorageContractPayload{
		ContractAddress:       addrStr,
		OwnerAddress:          ownerAddr.String(),
		BagID:                 strings.ToLower(strings.TrimSpace(bagIDHex)),
		RootHash:              strings.ToLower(strings.TrimSpace(rootHashHex)),
		TotalSize:             totalSize,
		PieceSize:             pieceSize,
		LeaseDays:             leaseDays,
		FundingAmountNanoton:  funding,
		OpCodeHex:             fmt.Sprintf("0x%08x", OpModifyStorageProviders),
		Providers:             providers,
		BodyBOCHex:            hex.EncodeToString(bodyBOC),
		BodyBOCBase64:         bodyB64,
		BodyBOCBase64URL:      bodyB64URL,
		StateInitBOCHex:       hex.EncodeToString(siBOC),
		StateInitBOCBase64:    siB64,
		StateInitBOCBase64URL: siB64URL,
		TonTransferLink:       tonLink,
		TonkeeperLink:         tkLink,
		TonConnectMessage: dns.TonConnectMessage{
			Address:   addrStr,
			Amount:    strconv.FormatUint(funding, 10),
			Payload:   bodyB64,
			StateInit: siB64,
		},
	}, nil
}

func (c *Client) checkTONLeaseHealth(
	ctx context.Context,
	bs BagState,
	lease ProviderLease,
	nowUnix int64,
	renewBefore time.Duration,
	globalConfig string,
	sharedTr TONProviderTransport,
) LeaseHealth {
	lh := LeaseHealth{
		Mode:        ModeTONProvider,
		ProviderURL: lease.ProviderURL,
		ProviderID:  lease.ProviderID,
		ExpiresAt:   lease.ExpiresAt,
		Status:      "unreachable",
	}

	keyBytes, _, ok := ParseTONProviderKey(lease.ProviderID)
	if !ok {
		keyBytes, _, ok = ParseTONProviderKey(lease.ProviderURL)
	}
	if !ok {
		lh.Error = "invalid TON Storage provider key"
		return lh
	}
	contractAddr, err := dns.ValidateTONAddress(lease.ContractAddress)
	if err != nil {
		lh.Error = fmt.Sprintf("invalid storage contract address: %v", err)
		return lh
	}

	tr := sharedTr
	if tr == nil {
		tr = c.TONTransport
	}
	var closeTr func()
	if tr == nil {
		adnlTr, err := NewADNLProviderTransport(ctx, globalConfig)
		if err != nil {
			lh.Error = err.Error()
			return lh
		}
		tr = adnlTr
		closeTr = adnlTr.Close
	}
	if closeTr != nil {
		defer closeTr()
	}

	proofByte := uint64(0)
	if bs.TotalSize > 0 {
		proofByte = uint64(nowUnix) % uint64(bs.TotalSize)
	}

	start := time.Now()
	probeCtx, cancel := context.WithTimeout(ctx, c.probeTimeout())
	info, err := tr.RequestStorageInfo(probeCtx, keyBytes, contractAddr, proofByte)
	cancel()
	lh.LatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		lh.Error = err.Error()
		return lh
	}

	lh.Reachable = true
	lh.Status = strings.ToLower(strings.TrimSpace(info.Status))
	if lh.Status == "" {
		lh.Status = "unknown"
	}

	// Verify cryptographic storage Merkle proof when provider reports active and bag metadata is present.
	if lh.Status == "active" && len(info.Proof) > 0 && bs.RootHash != "" && bs.PieceSize > 0 && bs.TotalSize > 0 {
		rootBytes, decErr := hex.DecodeString(bs.RootHash)
		if decErr == nil && len(rootBytes) == 32 {
			if err := verifyTONStorageProofBranch(rootBytes, uint64(bs.TotalSize), uint32(bs.PieceSize), proofByte, info.Proof); err != nil {
				lh.Status = "untrusted"
				lh.Error = fmt.Sprintf("invalid storage proof: %v", err)
				return lh
			}
		}
	}

	if lh.ExpiresAt > 0 {
		lh.RemainingSec = lh.ExpiresAt - nowUnix
		if lh.RemainingSec <= 0 {
			lh.Expired = true
			lh.Expiring = true
		} else if time.Duration(lh.RemainingSec)*time.Second < renewBefore {
			lh.Expiring = true
		}
	}

	lh.Active = lh.Status == "active" && !lh.Expired
	if info.Reason != "" && !lh.Active {
		lh.Error = info.Reason
	}
	return lh
}

func verifyTONStorageProofBranch(rootHash []byte, fileSize uint64, pieceSize uint32, proofByte uint64, proofBOC []byte) error {
	if pieceSize == 0 || proofByte >= fileSize {
		return errors.New("invalid piece size or proof byte offset")
	}
	proofCell, err := cell.FromBOC(proofBOC)
	if err != nil {
		return fmt.Errorf("parse proof boc: %w", err)
	}
	if err := cell.CheckProof(proofCell, rootHash); err != nil {
		return fmt.Errorf("proof root check: %w", err)
	}
	unwrapped, err := cell.UnwrapProof(proofCell, rootHash)
	if err != nil {
		return fmt.Errorf("unwrap proof: %w", err)
	}
	piecesNum := uint32((fileSize + uint64(pieceSize) - 1) / uint64(pieceSize))
	pieceIdx := uint32(proofByte / uint64(pieceSize))

	depth := 0
	padded := uint32(1)
	for padded < piecesNum {
		padded <<= 1
		depth++
	}
	cur, err := unwrapped.BeginParse()
	if err != nil {
		return err
	}
	for bit := depth - 1; bit >= 0; bit-- {
		isLeft := (pieceIdx & (1 << uint(bit))) == 0
		ref, err := cur.LoadRef()
		if err != nil {
			return err
		}
		if isLeft {
			cur = ref
			continue
		}
		cur, err = cur.LoadRef()
		if err != nil {
			return err
		}
	}
	if cur.BitsLeft() != 256 {
		return errors.New("proof leaf does not contain 256-bit hash")
	}
	return nil
}

func (c *Client) probeTimeout() time.Duration {
	if c != nil && c.HTTPClient != nil && c.HTTPClient.Timeout > 0 {
		return c.HTTPClient.Timeout
	}
	return DefaultTimeout
}

func boolStatus(avail bool) string {
	if avail {
		return "available"
	}
	return "unavailable"
}

func bigIntToUint64(v *big.Int) uint64 {
	if v == nil || v.Sign() <= 0 {
		return 0
	}
	if !v.IsUint64() {
		return math.MaxUint64
	}
	return v.Uint64()
}

func addUint64Saturating(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

func mulUint64Saturating(a, b uint64) uint64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a > math.MaxUint64/b {
		return math.MaxUint64
	}
	return a * b
}

func mulInt64Saturating(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return a * b
}
