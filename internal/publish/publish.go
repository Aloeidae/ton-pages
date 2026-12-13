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
	SourceDir     string
	Domain        string
	StateDir      string
	OwnerAddress  string
	DNSAddress    string
	Providers     []string
	Replicas      int
	LeaseDays     int
	SPA           bool
	GlobalConfig  string
	RegistryURL   string
	ListenAddr    string
	PollInterval  time.Duration
	Timeout       time.Duration
	ManifestURL   string
	DisableSeeder bool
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

type StateSnapshot struct {
	Stage                string          `json:"stage"`
	Domain               string          `json:"domain"`
	DNSAddress           string          `json:"dns_address"`
	OwnerAddress         string          `json:"owner_address,omitempty"`
	BagID                string          `json:"bag_id"`
	RootHash             string          `json:"root_hash"`
	FileCount            int             `json:"file_count"`
	TotalSize            int64           `json:"total_size"`
	PieceCount           int64           `json:"piece_count"`
	SPA                  bool            `json:"spa"`
	LeaseDays            int             `json:"lease_days"`
	Replicas             int             `json:"replicas"`
	ContractAddress      string          `json:"contract_address,omitempty"`
	StorageCostNanoton   uint64          `json:"storage_cost_nanoton"`
	DNSCostNanoton       uint64          `json:"dns_cost_nanoton"`
	TotalCostNanoton     uint64          `json:"total_cost_nanoton"`
	ManifestURL          string          `json:"manifest_url"`
	SeederActive         bool            `json:"seeder_active"`
	SeederError          string          `json:"seeder_error,omitempty"`
	NeedsWallet          bool            `json:"needs_wallet"`
	WalletSubmitted      bool            `json:"wallet_submitted"`
	DNSLive              bool            `json:"dns_live"`
	CurrentOnChainBag    string          `json:"current_onchain_bag,omitempty"`
	SyncedReplicas       int             `json:"synced_replicas"`
	Providers            []ProviderView  `json:"providers"`
	AtomicTx             *AtomicTxPayload `json:"atomic_tx,omitempty"`
	ManualLinks          ManualLinks     `json:"manual_links"`
	LastCheckedAt        int64           `json:"last_checked_at"`
	Error                string          `json:"error,omitempty"`
}

type DiscoverFunc func(ctx context.Context, opts pinner.DiscoverOptions) ([]pinner.DiscoveredProvider, error)
type NewPinnerFunc func(timeout time.Duration) *pinner.Client
type ResolveDNSFunc func(ctx context.Context, rawDomain string, opts dns.ResolveOptions) (*dns.ResolvedDomain, error)
type StartSeederFunc func(ctx context.Context, bagDir, globalConfig string) (stop func(), err error)

type Publisher struct {
	opts Options

	DiscoverFn    DiscoverFunc
	NewPinnerFn   NewPinnerFunc
	ResolveDNSFn  ResolveDNSFunc
	StartSeederFn StartSeederFunc

	mu             sync.RWMutex
	bagDir         string
	statePath      string
	manifest       *bag.Manifest
	providerSpecs  []string
	discoveredMeta map[string]pinner.DiscoveredProvider
	pinResult      *pinner.PinResult
	dnsPlan        *dns.UpdatePlan
	state          StateSnapshot

	server     *http.Server
	listener   net.Listener
	listenURL  string
	stopSeeder func()
	cancelPoll context.CancelFunc
	pollWG     sync.WaitGroup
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

func defaultStartSeeder(ctx context.Context, bagDir, globalConfig string) (func(), error) {
	seedCtx, cancel := context.WithCancel(ctx)
	runner := seeder.NewRunner()
	errCh := make(chan error, 1)
	go func() {
		_, err := runner.Run(seedCtx, seeder.Options{
			BagDir:       bagDir,
			ListenAddr:   ":0",
			GlobalConfig: globalConfig,
			Duration:     2 * time.Hour,
			UntilSynced:  false,
			Timeout:      15 * time.Second,
		})
		if err != nil && !errors.Is(err, context.Canceled) {
			errCh <- err
		}
	}()
	select {
	case err := <-errCh:
		cancel()
		return nil, err
	case <-time.After(150 * time.Millisecond):
		return cancel, nil
	}
}

func (p *Publisher) Prepare(ctx context.Context) error {
	domain, err := dns.NormalizeDomain(p.opts.Domain)
	if err != nil {
		return err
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

	p.mu.Lock()
	p.bagDir = bagDir
	p.statePath = statePath
	p.manifest = manifest
	p.providerSpecs = specs
	p.state = StateSnapshot{
		Stage:          "connect_wallet",
		Domain:         domain,
		DNSAddress:     dnsTarget,
		OwnerAddress:   strings.TrimSpace(p.opts.OwnerAddress),
		BagID:          manifest.BagID,
		RootHash:       manifest.RootHash,
		FileCount:      len(manifest.Files),
		TotalSize:      manifest.TotalSize,
		PieceCount:     manifest.ChunkCount,
		SPA:            manifest.Routing.SPA,
		LeaseDays:      p.opts.LeaseDays,
		Replicas:       p.opts.Replicas,
		ManifestURL:    p.opts.ManifestURL,
		NeedsWallet:    strings.TrimSpace(p.opts.OwnerAddress) == "",
		DNSCostNanoton: dns.DefaultDNSAmountNanoton * 2,
		LastCheckedAt:  time.Now().UTC().Unix(),
	}
	if onChain != nil {
		if onChain.SiteBagID != "" {
			p.state.CurrentOnChainBag = onChain.SiteBagID
		} else if onChain.StorageBagID != "" {
			p.state.CurrentOnChainBag = onChain.StorageBagID
		}
		p.state.DNSLive = strings.EqualFold(onChain.SiteBagID, manifest.BagID) ||
			strings.EqualFold(onChain.StorageBagID, manifest.BagID)
	}
	p.mu.Unlock()

	if err := p.buildPayloadsForOwner(ctx, strings.TrimSpace(p.opts.OwnerAddress), onChain); err != nil {
		return err
	}

	if !p.opts.DisableSeeder && p.StartSeederFn != nil {
		stopFn, seedErr := p.StartSeederFn(ctx, bagDir, p.opts.GlobalConfig)
		p.mu.Lock()
		if seedErr != nil {
			p.state.SeederActive = false
			p.state.SeederError = seedErr.Error()
		} else {
			p.stopSeeder = stopFn
			p.state.SeederActive = true
		}
		p.mu.Unlock()
	}

	return nil
}

func (p *Publisher) buildPayloadsForOwner(ctx context.Context, ownerAddr string, onChain *dns.ResolvedDomain) error {
	p.mu.RLock()
	manifest := p.manifest
	bagDir := p.bagDir
	statePath := p.statePath
	specs := append([]string(nil), p.providerSpecs...)
	domain := p.state.Domain
	dnsAddr := p.state.DNSAddress
	p.mu.RUnlock()

	dryRun := strings.TrimSpace(ownerAddr) == ""
	client := p.NewPinnerFn(p.opts.Timeout)
	pinCtx, cancel := context.WithTimeout(ctx, maxDuration(p.opts.Timeout*2, 25*time.Second))
	defer cancel()

	pinRes, err := client.Pin(pinCtx, pinner.PinOptions{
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
		OwnerAddress: ownerAddr,
		GlobalConfig: p.opts.GlobalConfig,
		DryRun:       dryRun,
	})
	if err != nil {
		return fmt.Errorf("probe storage providers: %w", err)
	}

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

	views := p.buildProviderViews(pinRes)
	var contractAddr string
	var storageCost uint64
	var atomicTx *AtomicTxPayload
	manual := ManualLinks{
		StorageDNS: dnsPlan.StorageRecord.TonTransferLink,
	}
	if dnsPlan.SiteStorageRecord != nil {
		manual.SiteDNS = dnsPlan.SiteStorageRecord.TonTransferLink
	}

	if pinRes.StorageContract != nil {
		sc := pinRes.StorageContract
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

		if len(pinRes.Leases) > 0 {
			st, stErr := pinner.LoadState(statePath)
			if stErr == nil {
				st.UpsertBagMeta(
					manifest.BagID,
					domain,
					manifest.RootHash,
					manifest.ChunkSize,
					manifest.TotalSize,
					manifest.ChunkCount,
					pinRes.Leases,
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
	p.pinResult = pinRes
	p.dnsPlan = dnsPlan
	p.state.OwnerAddress = ownerAddr
	p.state.DNSAddress = dnsPlan.DNSAddress
	p.state.ContractAddress = contractAddr
	p.state.StorageCostNanoton = storageCost
	p.state.DNSCostNanoton = dnsCost
	p.state.TotalCostNanoton = storageCost + dnsCost
	p.state.Providers = views
	p.state.AtomicTx = atomicTx
	p.state.ManualLinks = manual
	p.state.NeedsWallet = ownerAddr == ""
	if ownerAddr != "" && p.state.Stage == "connect_wallet" {
		p.state.Stage = "ready_to_approve"
	}
	p.state.LastCheckedAt = time.Now().UTC().Unix()
	p.mu.Unlock()

	return nil
}

func (p *Publisher) buildProviderViews(pinRes *pinner.PinResult) []ProviderView {
	probedByURL := make(map[string]pinner.ProbedProvider, len(pinRes.Probed))
	for _, pr := range pinRes.Probed {
		probedByURL[pr.URL] = pr
	}

	views := make([]ProviderView, 0, len(pinRes.Selected))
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
	}
	return views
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

	p.mu.Lock()
	p.listener = ln
	p.server = srv
	p.listenURL = "http://" + ln.Addr().String()
	p.mu.Unlock()

	go func() {
		_ = srv.Serve(ln)
	}()

	pollCtx, cancel := context.WithCancel(ctx)
	p.mu.Lock()
	p.cancelPoll = cancel
	p.mu.Unlock()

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
	cp.Providers = append([]ProviderView(nil), p.state.Providers...)
	return cp
}

func (p *Publisher) Close(ctx context.Context) error {
	var closeErr error
	p.closeOnce.Do(func() {
		p.mu.Lock()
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
	if err := p.buildPayloadsForOwner(r.Context(), owner, nil); err != nil {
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
	p.mu.Unlock()
	go p.pollOnce(context.Background())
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
	providers := append([]ProviderView(nil), p.state.Providers...)
	statePath := p.statePath
	replicas := p.state.Replicas
	p.mu.RUnlock()

	pollCtx, cancel := context.WithTimeout(ctx, p.opts.Timeout)
	defer cancel()

	// Check live on-chain DNS update.
	dnsLive := false
	currentBag := ""
	if rec, err := p.ResolveDNSFn(pollCtx, domain, dns.ResolveOptions{
		GlobalConfig: p.opts.GlobalConfig,
		Timeout:      p.opts.Timeout,
	}); err == nil && rec != nil {
		if rec.SiteBagID != "" {
			currentBag = rec.SiteBagID
		} else if rec.StorageBagID != "" {
			currentBag = rec.StorageBagID
		}
		if strings.EqualFold(rec.SiteBagID, bagID) || strings.EqualFold(rec.StorageBagID, bagID) {
			dnsLive = true
		}
	}

	// Check live storage provider sync status once a contract address exists.
	syncedCount := 0
	if contractAddr != "" && len(providers) > 0 {
		st, err := pinner.LoadState(statePath)
		if err == nil && len(st.Bags) > 0 {
			client := p.NewPinnerFn(p.opts.Timeout)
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

	p.mu.Lock()
	p.state.Providers = providers
	p.state.SyncedReplicas = syncedCount
	p.state.DNSLive = dnsLive
	if currentBag != "" {
		p.state.CurrentOnChainBag = currentBag
	}
	if dnsLive && syncedCount >= p.state.Replicas && p.state.Replicas > 0 {
		p.state.Stage = "live"
	} else if (syncedCount > 0 || p.state.WalletSubmitted) && p.state.Stage != "live" {
		p.state.Stage = "seeding"
	}
	p.state.LastCheckedAt = time.Now().UTC().Unix()
	p.mu.Unlock()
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
