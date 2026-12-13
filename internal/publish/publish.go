package publish

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Aloeidae/ton-pages/internal/audit"
	"github.com/Aloeidae/ton-pages/internal/bag"
	"github.com/Aloeidae/ton-pages/internal/dns"
	"github.com/Aloeidae/ton-pages/internal/pinner"
	"github.com/Aloeidae/ton-pages/internal/preview"
	"github.com/Aloeidae/ton-pages/internal/seeder"
)

const (
	DefaultManifestURL  = "https://raw.githubusercontent.com/Aloeidae/ton-pages/main/tonconnect-manifest.json"
	DefaultListenAddr   = "127.0.0.1:0"
	DefaultPollInterval = 4 * time.Second
	DefaultTimeout      = 15 * time.Second
)

//go:embed web/*
var webFS embed.FS

type Options struct {
	SourceDir      string
	Domain         string
	StateDir       string
	OwnerAddress   string
	DNSAddress     string
	Providers      []string
	Replicas       int
	LeaseDays      int
	SPA            bool
	GlobalConfig   string
	RegistryURL    string
	ListenAddr     string
	SeedListenAddr string
	PublicIP       string
	PollInterval   time.Duration
	Timeout        time.Duration
	ManifestURL    string
	DisableSeeder  bool
	NoAudit        bool
}

type ProviderView struct {
	PubKey              string  `json:"pubkey"`
	URI                 string  `json:"uri"`
	Location            string  `json:"location,omitempty"`
	RatePerMBDayNanoton uint64  `json:"rate_per_mb_day_nanoton"`
	EstimatedNanoton    uint64  `json:"estimated_nanoton"`
	Status              string  `json:"status"`
	Synced              bool    `json:"synced"`
	ProgressPercent     float64 `json:"progress_percent"`
	Error               string  `json:"error,omitempty"`
}

type AtomicTxPayload struct {
	ValidUntil int64                   `json:"validUntil"`
	Messages   []dns.TonConnectMessage `json:"messages"`
}

type ManualLinks struct {
	StorageContract string `json:"storage_contract,omitempty"`
	SiteDNS         string `json:"site_dns,omitempty"`
	StorageDNS      string `json:"storage_dns,omitempty"`
}

type SeederHandle struct {
	Stop       func()
	Mode       string
	ListenAddr string
	PublicAddr string
	ADNLID     string
}

type StateSnapshot struct {
	Stage              string           `json:"stage"`
	Domain             string           `json:"domain"`
	DNSAddress         string           `json:"dns_address"`
	DNSOwnerAddress    string           `json:"dns_owner_address,omitempty"`
	OwnerAddress       string           `json:"owner_address,omitempty"`
	OwnerAddressRaw    string           `json:"owner_address_raw,omitempty"`
	OwnerMatch         *bool            `json:"owner_match,omitempty"`
	OwnerWarning       string           `json:"owner_warning,omitempty"`
	BagID              string           `json:"bag_id"`
	RootHash           string           `json:"root_hash"`
	ReleaseID          string           `json:"release_id,omitempty"`
	FileCount          int              `json:"file_count"`
	TotalSize          int64            `json:"total_size"`
	PieceCount         int64            `json:"piece_count"`
	SPA                bool             `json:"spa"`
	LeaseDays          int              `json:"lease_days"`
	Replicas           int              `json:"replicas"`
	ContractAddress    string           `json:"contract_address,omitempty"`
	StorageCostNanoton uint64           `json:"storage_cost_nanoton"`
	DNSRecordNanoton   uint64           `json:"dns_record_nanoton"`
	DNSCostNanoton     uint64           `json:"dns_cost_nanoton"`
	TotalCostNanoton   uint64           `json:"total_cost_nanoton"`
	ManifestURL        string           `json:"manifest_url"`
	SeederActive       bool             `json:"seeder_active"`
	SeederMode         string           `json:"seeder_mode,omitempty"`
	SeederAddr         string           `json:"seeder_addr,omitempty"`
	SeederADNLID       string           `json:"seeder_adnl_id,omitempty"`
	SeederError        string           `json:"seeder_error,omitempty"`
	NeedsWallet        bool             `json:"needs_wallet"`
	WalletSubmitted    bool             `json:"wallet_submitted"`
	DNSLive            bool             `json:"dns_live"`
	CurrentOnChainBag  string           `json:"current_onchain_bag,omitempty"`
	SyncedReplicas     int              `json:"synced_replicas"`
	Providers          []ProviderView   `json:"providers"`
	Audit              *audit.Report    `json:"audit,omitempty"`
	AtomicTx           *AtomicTxPayload `json:"atomic_tx,omitempty"`
	ManualLinks        ManualLinks      `json:"manual_links"`
	LastCheckedAt      int64            `json:"last_checked_at"`
	Error              string           `json:"error,omitempty"`
}

type DiscoverFunc func(ctx context.Context, opts pinner.DiscoverOptions) ([]pinner.DiscoveredProvider, error)
type NewPinnerFunc func(timeout time.Duration) *pinner.Client
type ResolveDNSFunc func(ctx context.Context, rawDomain string, opts dns.ResolveOptions) (*dns.ResolvedDomain, error)
type StartSeederFunc func(ctx context.Context, opts seeder.SwarmOptions) (*SeederHandle, error)

type Publisher struct {
	opts Options

	DiscoverFn    DiscoverFunc
	NewPinnerFn   NewPinnerFunc
	ResolveDNSFn  ResolveDNSFunc
	StartSeederFn StartSeederFunc

	mu              sync.RWMutex
	bagDir          string
	statePath       string
	manifest        *bag.Manifest
	providerSpecs   []string
	discoveredMeta  map[string]pinner.DiscoveredProvider
	cachedEntries   []pinner.StorageContractProviderEntry
	cachedViews     []ProviderView
	onChain         *dns.ResolvedDomain
	dnsPlan         *dns.UpdatePlan
	state           StateSnapshot
	releaseRecorded bool

	transportMu     sync.Mutex
	sharedTransport pinner.TONProviderTransport

	server     *http.Server
	listener   net.Listener
	listenURL  string
	stopSeeder func()
	pollCtx    context.Context
	cancelPoll context.CancelFunc
	pollWG     sync.WaitGroup
	closed     bool
	closeOnce  sync.Once
}

func New(opts Options) *Publisher {
	if opts.StateDir == "" {
		opts.StateDir = ".ton-pages"
	}
	if opts.Replicas <= 0 {
		opts.Replicas = pinner.DefaultReplicas
	}
	if opts.LeaseDays <= 0 {
		opts.LeaseDays = pinner.DefaultLeaseDays
	}
	if opts.ListenAddr == "" {
		opts.ListenAddr = DefaultListenAddr
	}
	if opts.SeedListenAddr == "" {
		opts.SeedListenAddr = seeder.DefaultListenAddr
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = DefaultPollInterval
	}
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultTimeout
	}
	if opts.ManifestURL == "" {
		opts.ManifestURL = DefaultManifestURL
	}
	return &Publisher{
		opts:           opts,
		DiscoverFn:     pinner.DiscoverProviders,
		NewPinnerFn:    pinner.NewClient,
		ResolveDNSFn:   dns.ResolveOnChain,
		StartSeederFn:  defaultStartSeeder,
		discoveredMeta: make(map[string]pinner.DiscoveredProvider),
	}
}

func defaultStartSeeder(ctx context.Context, opts seeder.SwarmOptions) (*SeederHandle, error) {
	handle, _, err := seeder.StartADNLSwarmWithOptions(ctx, opts)
	if err != nil {
		return nil, err
	}
	out := &SeederHandle{
		Stop:       handle.Close,
		ListenAddr: handle.ListenAddr(),
		ADNLID:     handle.ADNLID(),
		Mode:       seeder.ModeNATOutbound,
	}
	if reach, ok := handle.(seeder.SwarmReachability); ok {
		if m := reach.ReachabilityMode(); m != "" {
			out.Mode = m
		}
		out.PublicAddr = reach.PublicAddr()
	}
	return out, nil
}

func (p *Publisher) getPinnerClient(ctx context.Context) (*pinner.Client, error) {
	client := p.NewPinnerFn(p.opts.Timeout)
	if client.TONTransport != nil {
		return client, nil
	}

	p.transportMu.Lock()
	defer p.transportMu.Unlock()
	if p.sharedTransport == nil {
		trCtx, cancel := context.WithTimeout(ctx, maxDuration(p.opts.Timeout, 15*time.Second))
		tr, err := pinner.NewADNLProviderTransport(trCtx, p.opts.GlobalConfig)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("initialize shared ADNL transport: %w", err)
		}
		p.sharedTransport = tr
	}
	client.TONTransport = p.sharedTransport
	return client, nil
}

func (p *Publisher) Prepare(ctx context.Context) error {
	domain, err := dns.NormalizeDomain(p.opts.Domain)
	if err != nil {
		return err
	}

	var auditReport *audit.Report
	if !p.opts.NoAudit {
		if rep, audErr := audit.Run(p.opts.SourceDir); audErr == nil {
			auditReport = rep
		}
	}

	bagDir := filepath.Join(p.opts.StateDir, "bag")
	statePath := filepath.Join(p.opts.StateDir, "state.json")

	manifest, err := bag.Pack(bag.PackOptions{
		SourceDir: p.opts.SourceDir,
		OutDir:    bagDir,
		SPA:       p.opts.SPA,
	})
	if err != nil {
		return fmt.Errorf("pack site: %w", err)
	}
	ver, err := bag.Verify(bagDir)
	if err != nil || !ver.Valid {
		return fmt.Errorf("verify packed bag failed: %v", err)
	}

	specs := cleanSpecs(p.opts.Providers)
	if len(specs) == 0 || (len(specs) == 1 && pinner.IsAutoProvidersSpec(specs[0])) {
		discCtx, cancel := context.WithTimeout(ctx, p.opts.Timeout)
		discovered, discErr := p.DiscoverFn(discCtx, pinner.DiscoverOptions{
			RegistryURL: p.opts.RegistryURL,
			Limit:       pinner.AutoCandidateCount(p.opts.Replicas),
			MinUptime:   95,
			Timeout:     p.opts.Timeout,
		})
		cancel()
		if discErr != nil {
			return fmt.Errorf("discover storage providers: %w", discErr)
		}
		specs = pinner.ProviderURIs(discovered)
		for _, d := range discovered {
			p.discoveredMeta[strings.ToLower(d.PubKey)] = d
		}
	}

	var onChain *dns.ResolvedDomain
	dnsTarget := strings.TrimSpace(p.opts.DNSAddress)
	resCtx, resCancel := context.WithTimeout(ctx, p.opts.Timeout)
	resolved, resErr := p.ResolveDNSFn(resCtx, domain, dns.ResolveOptions{
		GlobalConfig: p.opts.GlobalConfig,
		Timeout:      p.opts.Timeout,
	})
	resCancel()
	if resErr == nil && resolved != nil {
		onChain = resolved
		if dnsTarget == "" && resolved.NFTAddress != "" {
			dnsTarget = resolved.NFTAddress
		}
	}
	if dnsTarget == "" {
		if resErr != nil {
			return fmt.Errorf("resolve DNS NFT address for %s failed (%w): pass --dns-address <EQ...> or check network access", domain, resErr)
		}
		return fmt.Errorf("DNS NFT contract address for %s is unresolved: pass --dns-address <EQ...> or verify the domain exists on-chain", domain)
	}
	dnsTarget, err = dns.FormatBounceableAddress(dnsTarget)
	if err != nil {
		return fmt.Errorf("invalid DNS NFT address %q: %w", dnsTarget, err)
	}

	// Probe storage providers once during Prepare and cache their offers.
	client, err := p.getPinnerClient(ctx)
	if err != nil {
		return err
	}
	pinCtx, pinCancel := context.WithTimeout(ctx, maxDuration(p.opts.Timeout*2, 25*time.Second))
	probeRes, err := client.Pin(pinCtx, pinner.PinOptions{
		BagID:        manifest.BagID,
		BagDir:       bagDir,
		TotalSize:    manifest.TotalSize,
		ChunkCount:   manifest.ChunkCount,
		PieceSize:    manifest.ChunkSize,
		RootHash:     manifest.RootHash,
		HeaderHash:   manifest.HeaderHash,
		Providers:    specs,
		Replicas:     p.opts.Replicas,
		LeaseDays:    p.opts.LeaseDays,
		GlobalConfig: p.opts.GlobalConfig,
		DryRun:       true,
	})
	pinCancel()
	if err != nil {
		return fmt.Errorf("probe storage providers: %w", err)
	}

	views, cachedEntries := p.extractProbedOffers(probeRes)

	var dnsOwner string
	var currentBag string
	var dnsLive bool
	if onChain != nil {
		dnsOwner = strings.TrimSpace(onChain.OwnerAddress)
		currentBag = onChain.EffectiveBagID()
		dnsLive = strings.EqualFold(onChain.SiteBagID, manifest.BagID) ||
			strings.EqualFold(onChain.StorageBagID, manifest.BagID)
	}

	p.mu.Lock()
	p.bagDir = bagDir
	p.statePath = statePath
	p.manifest = manifest
	p.providerSpecs = specs
	p.cachedEntries = cachedEntries
	p.cachedViews = views
	p.onChain = onChain
	p.state = StateSnapshot{
		Stage:             "connect_wallet",
		Domain:            domain,
		DNSAddress:        dnsTarget,
		DNSOwnerAddress:   dnsOwner,
		OwnerAddress:      strings.TrimSpace(p.opts.OwnerAddress),
		BagID:             manifest.BagID,
		RootHash:          manifest.RootHash,
		FileCount:         len(manifest.Files),
		TotalSize:         manifest.TotalSize,
		PieceCount:        manifest.ChunkCount,
		SPA:               manifest.Routing.SPA,
		LeaseDays:         p.opts.LeaseDays,
		Replicas:          p.opts.Replicas,
		ManifestURL:       p.opts.ManifestURL,
		NeedsWallet:       strings.TrimSpace(p.opts.OwnerAddress) == "",
		DNSRecordNanoton:  dns.DefaultDNSAmountNanoton,
		DNSCostNanoton:    dns.DefaultDNSAmountNanoton * 2,
		DNSLive:           dnsLive,
		CurrentOnChainBag: currentBag,
		Providers:         cloneProviderViews(views),
		Audit:             auditReport,
		LastCheckedAt:     time.Now().UTC().Unix(),
	}
	p.mu.Unlock()

	if err := p.buildPayloadsForOwner(ctx, strings.TrimSpace(p.opts.OwnerAddress)); err != nil {
		return err
	}

	if !p.opts.DisableSeeder && p.StartSeederFn != nil {
		seedCtx, seedCancel := context.WithTimeout(ctx, maxDuration(p.opts.Timeout, 20*time.Second))
		seedHandle, seedErr := p.StartSeederFn(seedCtx, seeder.SwarmOptions{
			BagDir:       bagDir,
			ListenAddr:   p.opts.SeedListenAddr,
			PublicIP:     p.opts.PublicIP,
			GlobalConfig: p.opts.GlobalConfig,
			Providers:    probeRes.Selected,
		})
		seedCancel()
		p.mu.Lock()
		if seedErr != nil {
			p.state.SeederActive = false
			p.state.SeederError = seedErr.Error()
		} else if seedHandle != nil {
			p.stopSeeder = seedHandle.Stop
			p.state.SeederActive = true
			p.state.SeederMode = seedHandle.Mode
			p.state.SeederADNLID = seedHandle.ADNLID
			if seedHandle.PublicAddr != "" {
				p.state.SeederAddr = seedHandle.PublicAddr
			} else {
				p.state.SeederAddr = seedHandle.ListenAddr
			}
		}
		p.mu.Unlock()
	}

	return nil
}

func (p *Publisher) buildPayloadsForOwner(ctx context.Context, ownerAddr string) error {
	p.mu.RLock()
	manifest := p.manifest
	bagDir := p.bagDir
	statePath := p.statePath
	domain := p.state.Domain
	dnsAddr := p.state.DNSAddress
	dnsOwner := p.state.DNSOwnerAddress
	onChain := p.onChain
	cachedEntries := append([]pinner.StorageContractProviderEntry(nil), p.cachedEntries...)
	baseViews := cloneProviderViews(p.cachedViews)
	p.mu.RUnlock()

	dnsPlan, err := dns.BuildUpdatePlan(dns.UpdateOptions{
		Domain:            domain,
		BagID:             manifest.BagID,
		DNSAddress:        dnsAddr,
		OnChain:           onChain,
		WalletVersion:     dns.DefaultWalletVersion,
		IncludeTonConnect: true,
	})
	if err != nil {
		return fmt.Errorf("build dns update plan: %w", err)
	}

	var (
		contractAddr string
		storageCost  uint64
		atomicTx     *AtomicTxPayload
		ownerNorm    string
		ownerRaw     string
		ownerMatch   *bool
		ownerWarn    string
	)
	manual := ManualLinks{
		StorageDNS: dnsPlan.StorageRecord.TonTransferLink,
	}
	if dnsPlan.SiteStorageRecord != nil {
		manual.SiteDNS = dnsPlan.SiteStorageRecord.TonTransferLink
	}

	views := baseViews
	if strings.TrimSpace(ownerAddr) != "" {
		addrObj, addrErr := dns.ValidateTONAddress(ownerAddr)
		if addrErr != nil {
			return fmt.Errorf("invalid owner address: %w", addrErr)
		}
		ownerNorm = addrObj.String()
		ownerRaw, _ = dns.FormatRawAddress(ownerAddr)

		if dnsOwner != "" {
			matched := dns.AddressesEqual(ownerNorm, dnsOwner)
			ownerMatch = &matched
			if !matched {
				ownerWarn = fmt.Sprintf("Connected wallet does not match the on-chain owner of %s (%s). Switch wallets before approving or the DNS update will bounce.", domain, dnsOwner)
			}
		}

		client, cErr := p.getPinnerClient(ctx)
		if cErr != nil {
			return cErr
		}
		buildCtx, cancel := context.WithTimeout(ctx, maxDuration(p.opts.Timeout, 15*time.Second))
		sc, leases, scErr := client.BuildTONStorageContract(buildCtx, pinner.PinOptions{
			BagID:        manifest.BagID,
			BagDir:       bagDir,
			RootHash:     manifest.RootHash,
			PieceSize:    manifest.ChunkSize,
			TotalSize:    manifest.TotalSize,
			ChunkCount:   manifest.ChunkCount,
			LeaseDays:    p.opts.LeaseDays,
			OwnerAddress: ownerNorm,
			GlobalConfig: p.opts.GlobalConfig,
		}, cachedEntries)
		cancel()
		if scErr != nil {
			return fmt.Errorf("build storage contract: %w", scErr)
		}

		contractAddr = sc.ContractAddress
		storageCost = sc.FundingAmountNanoton
		manual.StorageContract = sc.TonTransferLink

		msgs := []dns.TonConnectMessage{sc.TonConnectMessage}
		if dnsPlan.SiteStorageRecord != nil {
			msgs = append(msgs, dns.TonConnectMessage{
				Address: dnsPlan.DNSAddress,
				Amount:  strconv.FormatUint(dnsPlan.AmountNanoton, 10),
				Payload: dnsPlan.SiteStorageRecord.BOCBase64,
			})
		}
		msgs = append(msgs, dns.TonConnectMessage{
			Address: dnsPlan.DNSAddress,
			Amount:  strconv.FormatUint(dnsPlan.AmountNanoton, 10),
			Payload: dnsPlan.StorageRecord.BOCBase64,
		})
		atomicTx = &AtomicTxPayload{
			ValidUntil: time.Now().UTC().Add(15 * time.Minute).Unix(),
			Messages:   msgs,
		}

		// Sync views if on-chain merge preserved additional existing providers.
		views = p.mergeProviderViews(baseViews, sc.Providers)

		if len(leases) > 0 {
			if st, stErr := pinner.LoadState(statePath); stErr == nil {
				st.UpsertBagMeta(
					manifest.BagID,
					domain,
					manifest.RootHash,
					manifest.ChunkSize,
					manifest.TotalSize,
					manifest.ChunkCount,
					leases,
					time.Now().UTC().Unix(),
				)
				_ = pinner.SaveState(statePath, st)
			}
		}
	} else {
		var sum uint64
		for _, v := range views {
			sum += v.EstimatedNanoton
		}
		storageCost = sum + pinner.DefaultContractGasReserveNanoton
	}

	dnsCost := dnsPlan.AmountNanoton
	if dnsPlan.SiteStorageRecord != nil {
		dnsCost += dnsPlan.AmountNanoton
	}

	p.mu.Lock()
	p.dnsPlan = dnsPlan
	p.state.OwnerAddress = ownerNorm
	p.state.OwnerAddressRaw = ownerRaw
	p.state.OwnerMatch = ownerMatch
	p.state.OwnerWarning = ownerWarn
	p.state.DNSAddress = dnsPlan.DNSAddress
	p.state.ContractAddress = contractAddr
	p.state.StorageCostNanoton = storageCost
	p.state.DNSRecordNanoton = dnsPlan.AmountNanoton
	p.state.DNSCostNanoton = dnsCost
	p.state.TotalCostNanoton = storageCost + dnsCost
	p.state.Providers = views
	p.state.AtomicTx = atomicTx
	p.state.ManualLinks = manual
	p.state.NeedsWallet = ownerNorm == ""
	if ownerNorm != "" && p.state.Stage == "connect_wallet" {
		p.state.Stage = "ready_to_approve"
	}
	p.state.LastCheckedAt = time.Now().UTC().Unix()
	p.mu.Unlock()

	return nil
}

func (p *Publisher) extractProbedOffers(pinRes *pinner.PinResult) ([]ProviderView, []pinner.StorageContractProviderEntry) {
	probedByURL := make(map[string]pinner.ProbedProvider, len(pinRes.Probed))
	for _, pr := range pinRes.Probed {
		probedByURL[pr.URL] = pr
	}

	views := make([]ProviderView, 0, len(pinRes.Selected))
	entries := make([]pinner.StorageContractProviderEntry, 0, len(pinRes.Selected))
	for _, sel := range pinRes.Selected {
		pr := probedByURL[sel]
		pubKey := pr.Info.ProviderID
		if pubKey == "" {
			if _, norm, ok := pinner.ParseTONProviderKey(sel); ok {
				pubKey = norm
			} else {
				pubKey = sel
			}
		}
		loc := ""
		if d, ok := p.discoveredMeta[strings.ToLower(pubKey)]; ok && d.Location != nil {
			loc = strings.Trim(strings.Join([]string{d.Location.CountryISO, d.Location.City}, " / "), " /")
		}
		views = append(views, ProviderView{
			PubKey:              pubKey,
			URI:                 sel,
			Location:            loc,
			RatePerMBDayNanoton: pr.Info.PricePerMBDayNanoton,
			EstimatedNanoton:    pr.EstimatedPriceNanoton,
			Status:              "waiting",
			Synced:              false,
			ProgressPercent:     0,
		})
		if _, normKey, ok := pinner.ParseTONProviderKey(pubKey); ok {
			maxSpan := uint32(pr.Info.MaxSpanSec)
			if maxSpan == 0 {
				maxSpan = 86400
			}
			entries = append(entries, pinner.StorageContractProviderEntry{
				ProviderKeyHex:       normKey,
				MaxSpan:              maxSpan,
				RatePerMBDayNanoton:  pr.Info.PricePerMBDayNanoton,
				EstimatedCostNanoton: pr.EstimatedPriceNanoton,
			})
		}
	}
	return views, entries
}

func (p *Publisher) mergeProviderViews(base []ProviderView, entries []pinner.StorageContractProviderEntry) []ProviderView {
	byKey := make(map[string]ProviderView, len(base))
	for _, v := range base {
		byKey[strings.ToLower(v.PubKey)] = v
	}
	out := make([]ProviderView, 0, len(entries))
	for _, e := range entries {
		k := strings.ToLower(e.ProviderKeyHex)
		if existing, ok := byKey[k]; ok {
			out = append(out, existing)
			continue
		}
		loc := ""
		if d, ok := p.discoveredMeta[k]; ok && d.Location != nil {
			loc = strings.Trim(strings.Join([]string{d.Location.CountryISO, d.Location.City}, " / "), " /")
		}
		out = append(out, ProviderView{
			PubKey:              k,
			URI:                 "provider:" + k,
			Location:            loc,
			RatePerMBDayNanoton: e.RatePerMBDayNanoton,
			EstimatedNanoton:    e.EstimatedCostNanoton,
			Status:              "waiting",
		})
	}
	return out
}

func (p *Publisher) Start(ctx context.Context) (string, error) {
	p.mu.RLock()
	bagDir := p.bagDir
	p.mu.RUnlock()
	if bagDir == "" {
		return "", errors.New("publisher must call Prepare before Start")
	}

	previewHandler, err := preview.NewHandler(bagDir)
	if err != nil {
		return "", fmt.Errorf("init bag preview: %w", err)
	}

	subFS, err := fs.Sub(webFS, "web")
	if err != nil {
		return "", fmt.Errorf("embed web assets: %w", err)
	}
	indexHTML, err := fs.ReadFile(subFS, "index.html")
	if err != nil {
		return "", fmt.Errorf("read wizard html: %w", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(indexHTML)
	})
	mux.Handle("/preview/", http.StripPrefix("/preview", previewHandler))
	mux.HandleFunc("/api/state", p.handleState)
	mux.HandleFunc("/api/prepare", p.handlePrepare)
	mux.HandleFunc("/api/submitted", p.handleSubmitted)
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	ln, err := net.Listen("tcp", p.opts.ListenAddr)
	if err != nil {
		return "", fmt.Errorf("listen %s: %w", p.opts.ListenAddr, err)
	}

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	pollCtx, cancel := context.WithCancel(ctx)

	p.mu.Lock()
	p.listener = ln
	p.server = srv
	p.listenURL = "http://" + ln.Addr().String()
	p.pollCtx = pollCtx
	p.cancelPoll = cancel
	p.mu.Unlock()

	go func() {
		_ = srv.Serve(ln)
	}()

	p.pollWG.Add(1)
	go func() {
		defer p.pollWG.Done()
		p.pollLoop(pollCtx)
	}()

	return p.listenURL, nil
}

func (p *Publisher) URL() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.listenURL
}

func (p *Publisher) Snapshot() StateSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	cp := p.state
	cp.Providers = cloneProviderViews(p.state.Providers)
	if p.state.OwnerMatch != nil {
		v := *p.state.OwnerMatch
		cp.OwnerMatch = &v
	}
	return cp
}

func (p *Publisher) Close(ctx context.Context) error {
	var closeErr error
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		cancelPoll := p.cancelPoll
		stopSeeder := p.stopSeeder
		srv := p.server
		p.mu.Unlock()

		if cancelPoll != nil {
			cancelPoll()
		}
		p.pollWG.Wait()
		if stopSeeder != nil {
			stopSeeder()
		}

		p.transportMu.Lock()
		if p.sharedTransport != nil {
			p.sharedTransport.Close()
			p.sharedTransport = nil
		}
		p.transportMu.Unlock()

		if srv != nil {
			closeErr = srv.Shutdown(ctx)
		}
	})
	return closeErr
}

func (p *Publisher) handleState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, p.Snapshot())
}

func (p *Publisher) handlePrepare(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		OwnerAddress string `json:"owner_address"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	owner := strings.TrimSpace(req.OwnerAddress)
	if _, err := dns.ValidateTONAddress(owner); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid TON wallet address"})
		return
	}
	if err := p.buildPayloadsForOwner(r.Context(), owner); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, p.Snapshot())
}

func (p *Publisher) handleSubmitted(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	p.mu.Lock()
	p.state.WalletSubmitted = true
	if p.state.Stage == "ready_to_approve" || p.state.Stage == "connect_wallet" {
		p.state.Stage = "seeding"
	}
	canPoll := !p.closed && p.pollCtx != nil
	pollCtx := p.pollCtx
	if canPoll {
		p.pollWG.Add(1)
	}
	p.mu.Unlock()

	if canPoll {
		go func() {
			defer p.pollWG.Done()
			p.pollOnce(pollCtx)
		}()
	}
	writeJSON(w, http.StatusOK, p.Snapshot())
}

func (p *Publisher) pollLoop(ctx context.Context) {
	ticker := time.NewTicker(p.opts.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.pollOnce(ctx)
		}
	}
}

func (p *Publisher) pollOnce(ctx context.Context) {
	p.mu.RLock()
	domain := p.state.Domain
	bagID := p.state.BagID
	contractAddr := p.state.ContractAddress
	providers := cloneProviderViews(p.state.Providers)
	statePath := p.statePath
	replicas := p.state.Replicas
	p.mu.RUnlock()

	pollCtx, cancel := context.WithTimeout(ctx, p.opts.Timeout)
	defer cancel()

	// Check live on-chain DNS update.
	dnsLive := false
	currentBag := ""
	dnsOwner := ""
	if rec, err := p.ResolveDNSFn(pollCtx, domain, dns.ResolveOptions{
		GlobalConfig: p.opts.GlobalConfig,
		Timeout:      p.opts.Timeout,
	}); err == nil && rec != nil {
		currentBag = rec.EffectiveBagID()
		dnsOwner = strings.TrimSpace(rec.OwnerAddress)
		if strings.EqualFold(rec.SiteBagID, bagID) || strings.EqualFold(rec.StorageBagID, bagID) {
			dnsLive = true
		}
	}

	// Check live storage provider sync status once a contract address exists.
	syncedCount := 0
	if contractAddr != "" && len(providers) > 0 {
		st, err := pinner.LoadState(statePath)
		if err == nil && len(st.Bags) > 0 {
			if client, cErr := p.getPinnerClient(pollCtx); cErr == nil {
				report := client.CheckStatus(pollCtx, st, pinner.StatusOptions{
					MinReplicas:  replicas,
					GlobalConfig: p.opts.GlobalConfig,
				})
				byURL := make(map[string]pinner.LeaseHealth)
				for _, b := range report.Bags {
					if strings.EqualFold(b.BagID, bagID) {
						for _, lh := range b.Leases {
							byURL[lh.ProviderURL] = lh
						}
					}
				}
				for i := range providers {
					if lh, ok := byURL[providers[i].URI]; ok {
						if lh.Active {
							providers[i].Status = "synced"
							providers[i].Synced = true
							providers[i].ProgressPercent = 100
							providers[i].Error = ""
							syncedCount++
						} else if lh.Reachable {
							providers[i].Status = lh.Status
							if providers[i].Status == "" || strings.EqualFold(providers[i].Status, "error") {
								providers[i].Status = "waiting"
							}
							providers[i].Synced = false
							providers[i].Error = lh.Error
						} else {
							providers[i].Status = "waiting"
							providers[i].Error = ""
						}
					}
				}
			}
		}
	}

	var shouldRecord bool
	var recManifest *bag.Manifest
	var recPrimaryLink string
	var recProviders []string

	p.mu.Lock()
	p.state.Providers = providers
	p.state.SyncedReplicas = syncedCount
	p.state.DNSLive = dnsLive
	if currentBag != "" {
		p.state.CurrentOnChainBag = currentBag
	}
	if dnsOwner != "" && p.state.DNSOwnerAddress == "" {
		p.state.DNSOwnerAddress = dnsOwner
	}
	if dnsLive && syncedCount >= p.state.Replicas && p.state.Replicas > 0 {
		p.state.Stage = "live"
	} else if (syncedCount > 0 || p.state.WalletSubmitted) && p.state.Stage != "live" {
		p.state.Stage = "seeding"
	}
	if !p.releaseRecorded && (p.state.Stage == "live" || (p.state.WalletSubmitted && dnsLive)) {
		p.releaseRecorded = true
		shouldRecord = true
		recManifest = p.manifest
		if p.dnsPlan != nil {
			recPrimaryLink = p.dnsPlan.PrimaryLink
		}
		for _, pr := range providers {
			recProviders = append(recProviders, pr.URI)
		}
	}
	p.state.LastCheckedAt = time.Now().UTC().Unix()
	p.mu.Unlock()

	if shouldRecord && recManifest != nil {
		histPath := filepath.Join(p.opts.StateDir, dns.HistoryFileName)
		if hist, hErr := dns.LoadHistory(histPath); hErr == nil {
			rel := hist.RecordDeploy(dns.Release{
				Domain:     domain,
				BagID:      recManifest.BagID,
				CreatedAt:  time.Now().UTC().Unix(),
				Providers:  recProviders,
				PinCount:   len(recProviders),
				TotalSize:  recManifest.TotalSize,
				ChunkCount: recManifest.ChunkCount,
				DNSLink:    recPrimaryLink,
			})
			if dns.SaveHistory(histPath, hist) == nil {
				p.mu.Lock()
				p.state.ReleaseID = rel.ID
				p.mu.Unlock()
			}
		}
	}
}

func OpenBrowser(targetURL string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("cmd", "/c", "start", "", targetURL).Start()
	case "darwin":
		return exec.Command("open", targetURL).Start()
	default:
		return exec.Command("xdg-open", targetURL).Start()
	}
}

func cloneProviderViews(in []ProviderView) []ProviderView {
	if len(in) == 0 {
		return []ProviderView{}
	}
	out := make([]ProviderView, len(in))
	copy(out, in)
	return out
}

func cleanSpecs(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		t := strings.TrimSpace(s)
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
