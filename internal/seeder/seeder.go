package seeder

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tonaddress "github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/adnl"
	adnladdr "github.com/xssnick/tonutils-go/adnl/address"
	"github.com/xssnick/tonutils-go/adnl/dht"
	"github.com/xssnick/tonutils-go/adnl/keys"
	"github.com/xssnick/tonutils-go/adnl/overlay"
	"github.com/xssnick/tonutils-go/tl"
	"github.com/xssnick/tonutils-storage/storage"

	"github.com/Aloeidae/ton-pages/internal/bag"
	"github.com/Aloeidae/ton-pages/internal/dns"
	"github.com/Aloeidae/ton-pages/internal/pinner"
)

const (
	DefaultListenAddr   = ":0"
	DefaultDuration     = 10 * time.Minute
	DefaultPollInterval = 5 * time.Second
	DefaultMinReplicas  = 1
	DefaultTimeout      = 10 * time.Second

	ModeDHTInbound  = "dht-inbound"
	ModeNATOutbound = "nat-outbound"
)

type Options struct {
	BagDir       string
	ListenAddr   string
	PublicIP     string
	GlobalConfig string
	Duration     time.Duration
	UntilSynced  bool
	Providers    []string
	StatePath    string
	MinReplicas  int
	PollInterval time.Duration
	Timeout      time.Duration
}

type SwarmOptions struct {
	BagDir       string
	ListenAddr   string
	PublicIP     string
	GlobalConfig string
	Providers    []string
}

type ProviderSyncStatus struct {
	Provider        string  `json:"provider"`
	Status          string  `json:"status"`
	Synced          bool    `json:"synced"`
	DownloadedBytes int64   `json:"downloaded_bytes,omitempty"`
	TotalBytes      int64   `json:"total_bytes,omitempty"`
	ProgressPercent float64 `json:"progress_percent"`
	Error           string  `json:"error,omitempty"`
}

type Result struct {
	BagID          string               `json:"bag_id"`
	RootHash       string               `json:"root_hash"`
	TotalSize      int64                `json:"total_size"`
	PieceCount     int64                `json:"piece_count"`
	ListenAddr     string               `json:"listen_addr"`
	PublicAddr     string               `json:"public_addr,omitempty"`
	Mode           string               `json:"mode,omitempty"`
	ADNLID         string               `json:"adnl_id"`
	UntilSynced    bool                 `json:"until_synced"`
	Synced         bool                 `json:"synced"`
	SyncedReplicas int                  `json:"synced_replicas"`
	MinReplicas    int                  `json:"min_replicas"`
	ElapsedMs      int64                `json:"elapsed_ms"`
	UploadedBytes  uint64               `json:"uploaded_bytes"`
	PeersSeen      int                  `json:"peers_seen"`
	PollCount      int                  `json:"poll_count"`
	Providers      []ProviderSyncStatus `json:"providers,omitempty"`
	StopReason     string               `json:"stop_reason"`
}

type SwarmHandle interface {
	ADNLID() string
	ListenAddr() string
	Stats() (uploadedBytes uint64, peersSeen int)
	Close()
}

type SwarmReachability interface {
	ReachabilityMode() string
	PublicAddr() string
}

type SwarmStarter func(ctx context.Context, bagDir, listenAddr, globalConfig string) (SwarmHandle, *LoadedBag, error)
type SwarmOptionsStarter func(ctx context.Context, opts SwarmOptions) (SwarmHandle, *LoadedBag, error)

type SyncChecker interface {
	CheckProvider(ctx context.Context, bagID string, totalSize int64, provider string) ProviderSyncStatus
}

type LoadedBag struct {
	BagDir    string
	FilesRoot string
	Manifest  *bag.Manifest
	Torrent   *storage.Torrent
	Store     *MemBagStorage
	OverlayID []byte
}

type Runner struct {
	StartSwarm            SwarmStarter
	StartSwarmWithOptions SwarmOptionsStarter
	SyncChecker           SyncChecker
}

func NewRunner() *Runner {
	return &Runner{
		StartSwarmWithOptions: StartADNLSwarmWithOptions,
	}
}

func (r *Runner) Run(ctx context.Context, opts Options) (*Result, error) {
	bagDir := strings.TrimSpace(opts.BagDir)
	if bagDir == "" {
		bagDir = filepath.Join(".ton-pages", "bag")
	}
	listenAddr := strings.TrimSpace(opts.ListenAddr)
	if listenAddr == "" {
		listenAddr = DefaultListenAddr
	}
	duration := opts.Duration
	if duration <= 0 {
		duration = DefaultDuration
	}
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultPollInterval
	}
	minReplicas := opts.MinReplicas
	if minReplicas <= 0 {
		minReplicas = DefaultMinReplicas
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	providers := dedupeStrings(opts.Providers)
	if opts.UntilSynced && len(providers) == 0 && strings.TrimSpace(opts.StatePath) != "" {
		if m, _, err := bag.LoadManifest(bagDir); err == nil {
			if st, err := pinner.LoadState(opts.StatePath); err == nil {
				if bs, ok := st.Bags[strings.ToLower(m.BagID)]; ok {
					for _, l := range bs.Leases {
						if l.ProviderURL != "" {
							providers = append(providers, l.ProviderURL)
						}
					}
					providers = dedupeStrings(providers)
				}
			}
		}
	}
	if opts.UntilSynced && len(providers) == 0 {
		return nil, errors.New("--providers is required when --until-synced is set")
	}
	if opts.UntilSynced && minReplicas > len(providers) {
		return nil, fmt.Errorf("--min-replicas (%d) exceeds provided providers (%d)", minReplicas, len(providers))
	}

	start := time.Now()
	var (
		handle SwarmHandle
		loaded *LoadedBag
		err    error
	)
	if r.StartSwarmWithOptions != nil {
		handle, loaded, err = r.StartSwarmWithOptions(ctx, SwarmOptions{
			BagDir:       bagDir,
			ListenAddr:   listenAddr,
			PublicIP:     opts.PublicIP,
			GlobalConfig: opts.GlobalConfig,
			Providers:    providers,
		})
	} else if r.StartSwarm != nil {
		handle, loaded, err = r.StartSwarm(ctx, bagDir, listenAddr, opts.GlobalConfig)
	} else {
		handle, loaded, err = StartADNLSwarmWithOptions(ctx, SwarmOptions{
			BagDir:       bagDir,
			ListenAddr:   listenAddr,
			PublicIP:     opts.PublicIP,
			GlobalConfig: opts.GlobalConfig,
			Providers:    providers,
		})
	}
	if err != nil {
		return nil, err
	}
	defer handle.Close()

	res := &Result{
		BagID:       loaded.Manifest.BagID,
		RootHash:    loaded.Manifest.RootHash,
		TotalSize:   loaded.Manifest.TotalSize,
		PieceCount:  loaded.Manifest.ChunkCount,
		ListenAddr:  handle.ListenAddr(),
		ADNLID:      handle.ADNLID(),
		UntilSynced: opts.UntilSynced,
		MinReplicas: minReplicas,
	}
	if reach, ok := handle.(SwarmReachability); ok {
		res.Mode = reach.ReachabilityMode()
		res.PublicAddr = reach.PublicAddr()
	}

	if !opts.UntilSynced {
		timer := time.NewTimer(duration)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			res.StopReason = "context_canceled"
		case <-timer.C:
			res.StopReason = "duration_elapsed"
		}
		res.ElapsedMs = time.Since(start).Milliseconds()
		res.UploadedBytes, res.PeersSeen = handle.Stats()
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return res, ctx.Err()
		}
		return res, nil
	}

	checker := r.SyncChecker
	var closeChecker func()
	if checker == nil {
		dc := newDefaultSyncChecker(opts.StatePath, opts.GlobalConfig, timeout)
		checker = dc
		closeChecker = dc.Close
	}
	if closeChecker != nil {
		defer closeChecker()
	}

	deadlineTimer := time.NewTimer(duration)
	defer deadlineTimer.Stop()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	pollOnce := func() (int, []ProviderSyncStatus) {
		statuses := make([]ProviderSyncStatus, len(providers))
		var wg sync.WaitGroup
		for i, p := range providers {
			wg.Add(1)
			go func(idx int, prov string) {
				defer wg.Done()
				pCtx, cancel := context.WithTimeout(ctx, timeout)
				defer cancel()
				statuses[idx] = checker.CheckProvider(pCtx, loaded.Manifest.BagID, loaded.Manifest.TotalSize, prov)
			}(i, p)
		}
		wg.Wait()

		syncedCount := 0
		for _, st := range statuses {
			if st.Synced {
				syncedCount++
			}
		}
		return syncedCount, statuses
	}

	for {
		res.PollCount++
		syncedCount, statuses := pollOnce()
		res.SyncedReplicas = syncedCount
		res.Providers = statuses
		res.ElapsedMs = time.Since(start).Milliseconds()
		res.UploadedBytes, res.PeersSeen = handle.Stats()

		if syncedCount >= minReplicas {
			res.Synced = true
			res.StopReason = "synced"
			return res, nil
		}

		select {
		case <-ctx.Done():
			res.StopReason = "context_canceled"
			res.ElapsedMs = time.Since(start).Milliseconds()
			res.UploadedBytes, res.PeersSeen = handle.Stats()
			return res, ctx.Err()
		case <-deadlineTimer.C:
			res.StopReason = "timeout"
			res.ElapsedMs = time.Since(start).Milliseconds()
			res.UploadedBytes, res.PeersSeen = handle.Stats()
			return res, fmt.Errorf("sync timeout after %s: %d of %d required providers synced", duration, res.SyncedReplicas, minReplicas)
		case <-ticker.C:
		}
	}
}

func LoadPackedBag(bagDir string, connector storage.NetConnector) (*LoadedBag, error) {
	m, resolvedDir, err := bag.LoadManifest(bagDir)
	if err != nil {
		return nil, fmt.Errorf("load bag manifest: %w", err)
	}
	ti, infoCell, err := bag.LoadTorrentInfo(resolvedDir)
	if err != nil {
		return nil, fmt.Errorf("load torrent info: %w", err)
	}
	infoBagID := hex.EncodeToString(infoCell.Hash())
	if !strings.EqualFold(infoBagID, m.BagID) {
		return nil, fmt.Errorf("torrent.info.boc bag_id mismatch: got %s, want %s", infoBagID, m.BagID)
	}

	headerRaw, err := os.ReadFile(filepath.Join(resolvedDir, bag.TorrentHeaderFileName))
	if err != nil {
		return nil, fmt.Errorf("read torrent header: %w", err)
	}
	hdrSum := sha256.Sum256(headerRaw)
	if !bytes.Equal(hdrSum[:], ti.HeaderHash) {
		return nil, errors.New("torrent.header.tl sha256 does not match torrent.info.boc")
	}
	var hdr storage.TorrentHeader
	if _, err := tl.Parse(&hdr, headerRaw, true); err != nil {
		return nil, fmt.Errorf("parse torrent header: %w", err)
	}

	filesRoot := filepath.Join(resolvedDir, bag.FilesDirName)
	refs := make([]storage.FileRef, 0, len(m.Files))
	for _, f := range m.Files {
		fp, err := safeJoin(filesRoot, f.Path)
		if err != nil {
			return nil, fmt.Errorf("unsafe path %q: %w", f.Path, err)
		}
		fi, err := os.Stat(fp)
		if err != nil {
			return nil, fmt.Errorf("stat bag file %q: %w", f.Path, err)
		}
		refs = append(refs, localFileRef{
			name: f.Path,
			path: fp,
			size: uint64(fi.Size()),
		})
	}
	if len(refs) == 0 {
		return nil, errors.New("packed bag contains no files")
	}

	store := NewMemBagStorage(ti.PieceSize)
	initialHeader := &storage.TorrentHeader{
		DirNameSize: hdr.DirNameSize,
		DirName:     append([]byte(nil), hdr.DirName...),
	}
	torrent, err := storage.CreateTorrentWithInitialHeader(
		context.Background(),
		filesRoot,
		ti.Description.Value,
		initialHeader,
		store,
		connector,
		refs,
		nil,
		false,
	)
	if err != nil {
		return nil, fmt.Errorf("load bag into tonutils-storage: %w", err)
	}
	if !bytes.Equal(torrent.BagID, infoCell.Hash()) {
		return nil, fmt.Errorf("rebuilt bag_id %x does not match torrent.info.boc %x", torrent.BagID, infoCell.Hash())
	}
	if err := store.SetTorrent(torrent); err != nil {
		return nil, fmt.Errorf("register torrent: %w", err)
	}
	if err := torrent.InitMaskWithError(); err != nil {
		return nil, fmt.Errorf("init piece mask: %w", err)
	}

	overlayID, err := tl.Hash(keys.PublicKeyOverlay{Key: torrent.BagID})
	if err != nil {
		return nil, fmt.Errorf("compute bag overlay id: %w", err)
	}

	return &LoadedBag{
		BagDir:    resolvedDir,
		FilesRoot: filesRoot,
		Manifest:  m,
		Torrent:   torrent,
		Store:     store,
		OverlayID: overlayID,
	}, nil
}

type adnlSwarmHandle struct {
	priv        ed25519.PrivateKey
	adnlID      string
	listenAddr  string
	publicAddr  string
	mode        string
	gate        *adnl.Gateway
	dht         *dht.Client
	srv         *storage.Server
	torrent     *storage.Torrent
	store       *MemBagStorage
	overlayID   []byte
	dialCancel  context.CancelFunc
	dialWG      sync.WaitGroup
	providersMu sync.RWMutex
	providers   []string
	closed      atomic.Bool
}

func ResolvePublicIP(listenAddr, explicitPublicIP string) (net.IP, error) {
	if raw := strings.TrimSpace(explicitPublicIP); raw != "" {
		ip := net.ParseIP(raw)
		if ip == nil || ip.IsUnspecified() {
			return nil, fmt.Errorf("invalid --public-ip %q: expected a routable IPv4 or IPv6 address", raw)
		}
		return ip, nil
	}
	host, _, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return nil, nil
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip != nil && !ip.IsUnspecified() && !ip.IsLoopback() {
		return ip, nil
	}
	return nil, nil
}

func StartADNLSwarm(ctx context.Context, bagDir, listenAddr, globalConfig string) (SwarmHandle, *LoadedBag, error) {
	return StartADNLSwarmWithOptions(ctx, SwarmOptions{
		BagDir:       bagDir,
		ListenAddr:   listenAddr,
		GlobalConfig: globalConfig,
	})
}

func StartADNLSwarmWithOptions(ctx context.Context, opts SwarmOptions) (SwarmHandle, *LoadedBag, error) {
	listenAddr := strings.TrimSpace(opts.ListenAddr)
	if listenAddr == "" {
		listenAddr = DefaultListenAddr
	}
	pubIP, err := ResolvePublicIP(listenAddr, opts.PublicIP)
	if err != nil {
		return nil, nil, err
	}

	cfg, err := dns.LoadGlobalConfig(ctx, opts.GlobalConfig)
	if err != nil {
		return nil, nil, err
	}

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate ephemeral adnl key: %w", err)
	}

	var boundMu sync.Mutex
	var boundAddr *net.UDPAddr
	captureListener := func(addr string) (net.PacketConn, error) {
		conn, lErr := adnl.DefaultListener(addr)
		if lErr != nil {
			return nil, lErr
		}
		if ua, ok := conn.LocalAddr().(*net.UDPAddr); ok {
			boundMu.Lock()
			boundAddr = ua
			boundMu.Unlock()
		}
		return conn, nil
	}

	gate := adnl.NewGatewayWithNetManager(priv, adnl.NewSingleNetReader(captureListener))
	if err := gate.StartServer(listenAddr); err != nil {
		zeroBytes(priv)
		return nil, nil, fmt.Errorf("start adnl server on %s: %w", listenAddr, err)
	}

	actualListen := listenAddr
	var boundPort int
	boundMu.Lock()
	if boundAddr != nil {
		actualListen = boundAddr.String()
		boundPort = boundAddr.Port
	}
	boundMu.Unlock()

	mode := ModeNATOutbound
	publicAddrStr := ""
	if pubIP != nil && boundPort > 0 {
		adnlAddr, addrErr := adnladdr.NewAddress(pubIP, int32(boundPort))
		if addrErr != nil {
			_ = gate.Close()
			zeroBytes(priv)
			return nil, nil, fmt.Errorf("configure public ADNL address %s:%d: %w", pubIP, boundPort, addrErr)
		}
		gate.SetAddressList([]adnladdr.Address{adnlAddr})
		mode = ModeDHTInbound
		publicAddrStr = net.JoinHostPort(pubIP.String(), strconv.Itoa(boundPort))
	}

	dhtClient, err := dht.NewClientFromConfig(gate, cfg)
	if err != nil {
		_ = gate.Close()
		zeroBytes(priv)
		return nil, nil, fmt.Errorf("create dht client: %w", err)
	}

	serverMode := len(gate.GetAddressList().Addresses) > 0
	srv := storage.NewServer(dhtClient, gate, priv, serverMode, 4)
	conn := storage.NewConnector(srv)

	loaded, err := LoadPackedBag(opts.BagDir, conn)
	if err != nil {
		srv.Stop()
		dhtClient.Close()
		_ = gate.Close()
		zeroBytes(priv)
		return nil, nil, err
	}

	srv.SetStorage(loaded.Store)
	if err := loaded.Torrent.Start(true, false, false); err != nil {
		srv.Stop()
		dhtClient.Close()
		_ = gate.Close()
		zeroBytes(priv)
		return nil, nil, fmt.Errorf("start seeding torrent: %w", err)
	}

	dialCtx, dialCancel := context.WithCancel(context.Background())
	h := &adnlSwarmHandle{
		priv:       priv,
		adnlID:     hex.EncodeToString(gate.GetID()),
		listenAddr: actualListen,
		publicAddr: publicAddrStr,
		mode:       mode,
		gate:       gate,
		dht:        dhtClient,
		srv:        srv,
		torrent:    loaded.Torrent,
		store:      loaded.Store,
		overlayID:  loaded.OverlayID,
		dialCancel: dialCancel,
		providers:  dedupeStrings(opts.Providers),
	}

	h.dialWG.Add(1)
	go func() {
		defer h.dialWG.Done()
		h.outboundDialLoop(dialCtx)
	}()

	return h, loaded, nil
}

func (h *adnlSwarmHandle) ADNLID() string           { return h.adnlID }
func (h *adnlSwarmHandle) ListenAddr() string       { return h.listenAddr }
func (h *adnlSwarmHandle) PublicAddr() string       { return h.publicAddr }
func (h *adnlSwarmHandle) ReachabilityMode() string { return h.mode }

func (h *adnlSwarmHandle) outboundDialLoop(ctx context.Context) {
	h.dialPeersOnce(ctx)
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.dialPeersOnce(ctx)
		}
	}
}

func (h *adnlSwarmHandle) dialPeersOnce(ctx context.Context) {
	if h.dht == nil || h.srv == nil || h.torrent == nil {
		return
	}

	h.providersMu.RLock()
	specs := append([]string(nil), h.providers...)
	h.providersMu.RUnlock()

	for _, spec := range specs {
		if ctx.Err() != nil {
			return
		}
		keyBytes, _, ok := pinner.ParseTONProviderKey(spec)
		if !ok {
			continue
		}
		adnlID, err := tl.Hash(keys.PublicKeyED25519{Key: keyBytes})
		if err != nil || h.srv.GetPeerIfActive(adnlID) != nil {
			continue
		}
		lookupCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		addrList, pubKey, findErr := h.dht.FindAddresses(lookupCtx, adnlID)
		cancel()
		if findErr != nil || addrList == nil || len(addrList.Addresses) == 0 {
			continue
		}
		node := &overlay.Node{
			ID:      keys.PublicKeyED25519{Key: pubKey},
			Overlay: h.overlayID,
		}
		dialCtx, dCancel := context.WithTimeout(ctx, 10*time.Second)
		_ = h.srv.ConnectToNode(dialCtx, h.torrent, node, addrList)
		dCancel()
	}

	// Discover any overlay peers (providers or proxies fetching this bag) and dial them outbound.
	findCtx, fCancel := context.WithTimeout(ctx, 8*time.Second)
	nodesList, _, err := h.dht.FindOverlayNodes(findCtx, h.torrent.BagID)
	fCancel()
	if err != nil || nodesList == nil {
		return
	}
	selfID := h.gate.GetID()
	for i := range nodesList.List {
		if ctx.Err() != nil {
			return
		}
		node := nodesList.List[i]
		nodeID, hashErr := tl.Hash(node.ID)
		if hashErr != nil || bytes.Equal(nodeID, selfID) || h.srv.GetPeerIfActive(nodeID) != nil {
			continue
		}
		dialCtx, dCancel := context.WithTimeout(ctx, 10*time.Second)
		_ = h.srv.ConnectToNode(dialCtx, h.torrent, &node, nil)
		dCancel()
	}
}

func (h *adnlSwarmHandle) Stats() (uint64, int) {
	var uploaded uint64
	var peers int
	if h.torrent != nil {
		uploaded = h.torrent.GetUploadStats()
		peers = len(h.torrent.GetPeers())
	}
	return uploaded, peers
}

func (h *adnlSwarmHandle) Close() {
	if !h.closed.CompareAndSwap(false, true) {
		return
	}
	if h.dialCancel != nil {
		h.dialCancel()
	}
	h.dialWG.Wait()
	if h.torrent != nil {
		h.torrent.Stop()
		h.torrent.Wait()
	}
	if h.srv != nil {
		h.srv.Stop()
	}
	if h.dht != nil {
		h.dht.Close()
	}
	if h.gate != nil {
		_ = h.gate.Close()
	}
	zeroBytes(h.priv)
}

type defaultSyncChecker struct {
	client       *pinner.Client
	statePath    string
	globalConfig string
	mu           sync.Mutex
	tonTransport pinner.TONProviderTransport
}

func newDefaultSyncChecker(statePath, globalConfig string, timeout time.Duration) *defaultSyncChecker {
	return &defaultSyncChecker{
		client:       pinner.NewClient(timeout),
		statePath:    statePath,
		globalConfig: globalConfig,
	}
}

func (d *defaultSyncChecker) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.tonTransport != nil {
		d.tonTransport.Close()
		d.tonTransport = nil
	}
}

func (d *defaultSyncChecker) CheckProvider(ctx context.Context, bagID string, totalSize int64, provider string) ProviderSyncStatus {
	p := strings.TrimSpace(provider)
	if strings.HasPrefix(strings.ToLower(p), "http://") || strings.HasPrefix(strings.ToLower(p), "https://") {
		return d.checkHTTPProvider(ctx, bagID, totalSize, p)
	}
	return d.checkTONProvider(ctx, bagID, totalSize, p)
}

func (d *defaultSyncChecker) checkHTTPProvider(ctx context.Context, bagID string, totalSize int64, providerURL string) ProviderSyncStatus {
	st, _, err := d.client.CheckBagStatus(ctx, providerURL, bagID)
	out := ProviderSyncStatus{
		Provider:   providerURL,
		TotalBytes: totalSize,
	}
	if err != nil {
		out.Status = "unreachable"
		out.Error = err.Error()
		return out
	}

	out.Status = strings.ToLower(strings.TrimSpace(st.Status))
	if out.Status == "" {
		out.Status = "unknown"
	}
	out.DownloadedBytes = st.DownloadedBytes
	if st.TotalBytes > 0 {
		out.TotalBytes = st.TotalBytes
	}

	isActive := out.Status == "active" || out.Status == "pinned" || out.Status == "seeding" || out.Status == "synced"
	if out.TotalBytes > 0 && out.DownloadedBytes > 0 {
		pct := float64(out.DownloadedBytes) * 100.0 / float64(out.TotalBytes)
		if pct > 100 {
			pct = 100
		}
		out.ProgressPercent = pct
		out.Synced = isActive && out.DownloadedBytes >= out.TotalBytes
	} else if isActive && out.DownloadedBytes == 0 {
		out.ProgressPercent = 100
		out.Synced = true
	}
	return out
}

func (d *defaultSyncChecker) checkTONProvider(ctx context.Context, bagID string, totalSize int64, providerSpec string) ProviderSyncStatus {
	out := ProviderSyncStatus{
		Provider:   providerSpec,
		TotalBytes: totalSize,
	}
	keyBytes, keyHex, ok := pinner.ParseTONProviderKey(providerSpec)
	if !ok {
		out.Status = "invalid"
		out.Error = "invalid TON Storage provider key"
		return out
	}

	contractAddrStr := d.lookupContractAddress(bagID, keyHex)
	if contractAddrStr == "" {
		out.Status = "unknown"
		out.Error = "storage contract address not found in state.json for bag"
		return out
	}
	contractAddr, err := tonaddress.ParseAddr(contractAddrStr)
	if err != nil {
		out.Status = "invalid"
		out.Error = fmt.Sprintf("invalid storage contract address: %v", err)
		return out
	}

	tr, err := d.getTONTransport(ctx)
	if err != nil {
		out.Status = "unreachable"
		out.Error = err.Error()
		return out
	}

	info, err := tr.RequestStorageInfo(ctx, keyBytes, contractAddr, 0)
	if err != nil {
		out.Status = "unreachable"
		out.Error = err.Error()
		return out
	}

	out.Status = strings.ToLower(strings.TrimSpace(info.Status))
	if out.Status == "" {
		out.Status = "unknown"
	}
	out.DownloadedBytes = int64(info.Downloaded)
	if out.TotalBytes > 0 && info.Downloaded > 0 {
		pct := float64(info.Downloaded) * 100.0 / float64(out.TotalBytes)
		if pct > 100 {
			pct = 100
		}
		out.ProgressPercent = pct
	}
	if out.Status == "active" {
		out.Synced = true
		out.ProgressPercent = 100
	} else if info.Reason != "" {
		out.Error = info.Reason
	}
	return out
}

func (d *defaultSyncChecker) lookupContractAddress(bagID, keyHex string) string {
	if strings.TrimSpace(d.statePath) == "" {
		return ""
	}
	st, err := pinner.LoadState(d.statePath)
	if err != nil {
		return ""
	}
	bs, ok := st.Bags[strings.ToLower(bagID)]
	if !ok {
		return ""
	}
	for _, l := range bs.Leases {
		if l.ContractAddress != "" && (strings.EqualFold(l.ProviderID, keyHex) || strings.Contains(strings.ToLower(l.ProviderURL), keyHex)) {
			return l.ContractAddress
		}
	}
	for _, l := range bs.Leases {
		if l.ContractAddress != "" {
			return l.ContractAddress
		}
	}
	return ""
}

func (d *defaultSyncChecker) getTONTransport(ctx context.Context) (pinner.TONProviderTransport, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.tonTransport != nil {
		return d.tonTransport, nil
	}
	tr, err := pinner.NewADNLProviderTransport(ctx, d.globalConfig)
	if err != nil {
		return nil, err
	}
	d.tonTransport = tr
	return tr, nil
}

// MemBagStorage is a read-only in-memory storage.Storage backed by unpacked bag files on disk.
type MemBagStorage struct {
	mu              sync.RWMutex
	forcedPieceSize uint32
	fs              roOSFS
	torrents        map[string]*storage.Torrent
	byOverlay       map[string]*storage.Torrent
	pieces          map[uint32]*storage.PieceInfo
	activeFiles     []uint32
	uploadStats     uint64
}

func NewMemBagStorage(pieceSize uint32) *MemBagStorage {
	return &MemBagStorage{
		forcedPieceSize: pieceSize,
		torrents:        make(map[string]*storage.Torrent),
		byOverlay:       make(map[string]*storage.Torrent),
		pieces:          make(map[uint32]*storage.PieceInfo),
	}
}

func (m *MemBagStorage) GetFS() storage.FS { return &m.fs }

func (m *MemBagStorage) GetAll() []*storage.Torrent {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*storage.Torrent, 0, len(m.torrents))
	for _, t := range m.torrents {
		out = append(out, t)
	}
	return out
}

func (m *MemBagStorage) GetTorrentByOverlay(overlay []byte) *storage.Torrent {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.byOverlay[string(overlay)]
}

func (m *MemBagStorage) SetTorrent(t *storage.Torrent) error {
	if t == nil || len(t.BagID) == 0 {
		return errors.New("torrent or bag_id is empty")
	}
	overlayID, err := tl.Hash(keys.PublicKeyOverlay{Key: t.BagID})
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.torrents[string(t.BagID)] = t
	m.byOverlay[string(overlayID)] = t
	return nil
}

func (m *MemBagStorage) SetActiveFiles(_ []byte, ids []uint32) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.activeFiles = append([]uint32(nil), ids...)
	return nil
}

func (m *MemBagStorage) GetActiveFiles(_ []byte) ([]uint32, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]uint32(nil), m.activeFiles...), nil
}

func (m *MemBagStorage) SetPiece(_ []byte, id uint32, p *storage.PieceInfo) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pieces[id] = p
	return nil
}

func (m *MemBagStorage) GetPiece(_ []byte, id uint32) (*storage.PieceInfo, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.pieces[id]
	if !ok {
		return nil, fmt.Errorf("piece %d not found", id)
	}
	return p, nil
}

func (m *MemBagStorage) RemovePiece(_ []byte, id uint32) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.pieces, id)
	return nil
}

func (m *MemBagStorage) PiecesMask(_ []byte, num uint32) []byte {
	m.mu.RLock()
	defer m.mu.RUnlock()
	n := (num + 7) / 8
	mask := make([]byte, n)
	for id := range m.pieces {
		if id < num {
			mask[id/8] |= 1 << (id % 8)
		}
	}
	return mask
}

func (m *MemBagStorage) UpdateUploadStats(_ []byte, val uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.uploadStats = val
	return nil
}

func (m *MemBagStorage) VerifyOnStartup() bool      { return false }
func (m *MemBagStorage) GetForcedPieceSize() uint32 { return m.forcedPieceSize }

type roFSController struct{}

func (roFSController) AcquireRead(path string, p []byte, off int64) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return f.ReadAt(p, off)
}

func (roFSController) RemoveFile(_ string) error {
	return errors.New("read-only seeder filesystem")
}

type roOSFS struct {
	ctrl roFSController
}

func (r *roOSFS) GetController() storage.FSController { return r.ctrl }

func (r *roOSFS) Open(name string, mode storage.OpenMode) (storage.FSFile, error) {
	if mode != storage.OpenModeRead {
		return nil, errors.New("read-only seeder filesystem")
	}
	return os.Open(name)
}

func (r *roOSFS) Delete(_ string) error {
	return errors.New("read-only seeder filesystem")
}

func (r *roOSFS) Exists(name string) bool {
	_, err := os.Stat(name)
	return err == nil
}

type localFileRef struct {
	name string
	path string
	size uint64
}

func (f localFileRef) GetName() string { return f.name }
func (f localFileRef) GetSize() uint64 { return f.size }

func (f localFileRef) CreateReader() (io.ReaderAt, func() error, error) {
	fl, err := os.Open(f.path)
	if err != nil {
		return nil, nil, err
	}
	return fl, fl.Close, nil
}

func safeJoin(root, rel string) (string, error) {
	if strings.ContainsRune(rel, 0) {
		return "", fmt.Errorf("path contains null byte: %q", rel)
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if filepath.VolumeName(clean) != "" || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("path escapes root: %q", rel)
	}
	joined := filepath.Join(root, clean)
	relCheck, err := filepath.Rel(root, joined)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("path escapes root: %q", rel)
	}
	return joined, nil
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		for _, part := range strings.Split(raw, ",") {
			s := strings.TrimSpace(part)
			if s == "" {
				continue
			}
			if _, ok := seen[s]; ok {
				continue
			}
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
