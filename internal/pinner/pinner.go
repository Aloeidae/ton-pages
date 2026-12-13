package pinner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Aloeidae/ton-pages/internal/bag"
)

const (
	DefaultReplicas  = 3
	DefaultLeaseDays = 30
	DefaultTimeout   = 10 * time.Second
)

type ProviderInfo struct {
	ProviderID           string  `json:"provider_id"`
	Address              string  `json:"address,omitempty"`
	Healthy              *bool   `json:"healthy,omitempty"`
	Status               string  `json:"status,omitempty"`
	PricePerMBDayNanoton uint64  `json:"price_per_mb_day_nanoton"`
	MinSpanSec           int64   `json:"min_span_sec,omitempty"`
	MaxSpanSec           int64   `json:"max_span_sec,omitempty"`
	MaxBagSizeBytes      int64   `json:"max_bag_size_bytes,omitempty"`
	AvailableBytes       int64   `json:"available_bytes,omitempty"`
	UptimePercent        float64 `json:"uptime_percent,omitempty"`
}

func (p ProviderInfo) IsHealthy() bool {
	if p.Healthy != nil {
		return *p.Healthy
	}
	if p.Status != "" {
		s := strings.ToLower(strings.TrimSpace(p.Status))
		return s == "ok" || s == "healthy" || s == "active" || s == "available"
	}
	return true
}

type ProbedProvider struct {
	URL                   string       `json:"url"`
	Info                  ProviderInfo `json:"info"`
	EstimatedPriceNanoton uint64       `json:"estimated_price_nanoton"`
	Eligible              bool         `json:"eligible"`
	Reason                string       `json:"reason,omitempty"`
	LatencyMs             int64        `json:"latency_ms"`
}

type PinOptions struct {
	BagID           string
	BagDir          string
	RootHash        string
	PieceSize       int64
	TotalSize       int64
	ChunkCount      int64
	HeaderHash      string
	Providers       []string
	Replicas        int
	MaxPriceNanoton uint64
	LeaseDays       int
	OwnerAddress    string
	GlobalConfig    string
	DryRun          bool
}

type PinFailure struct {
	ProviderURL string `json:"provider_url"`
	Error       string `json:"error"`
}

type PinResult struct {
	Mode            string                  `json:"mode"`
	BagID           string                  `json:"bag_id"`
	DryRun          bool                    `json:"dry_run"`
	Replicas        int                     `json:"replicas"`
	Probed          []ProbedProvider        `json:"probed"`
	Selected        []string                `json:"selected"`
	Leases          []ProviderLease         `json:"leases"`
	StorageContract *StorageContractPayload `json:"storage_contract,omitempty"`
	Failures        []PinFailure            `json:"failures,omitempty"`
}

type BagRemoteStatus struct {
	BagID           string `json:"bag_id"`
	ProviderID      string `json:"provider_id,omitempty"`
	Status          string `json:"status"`
	DownloadedBytes int64  `json:"downloaded_bytes,omitempty"`
	TotalBytes      int64  `json:"total_bytes,omitempty"`
	Peers           int    `json:"peers,omitempty"`
	ProofHash       string `json:"proof_hash,omitempty"`
	ExpiresAt       int64  `json:"expires_at,omitempty"`
}

type LeaseHealth struct {
	Mode         string `json:"mode,omitempty"`
	ProviderURL  string `json:"provider_url"`
	ProviderID   string `json:"provider_id,omitempty"`
	Reachable    bool   `json:"reachable"`
	Active       bool   `json:"active"`
	Expiring     bool   `json:"expiring"`
	Expired      bool   `json:"expired"`
	Status       string `json:"status"`
	ExpiresAt    int64  `json:"expires_at"`
	RemainingSec int64  `json:"remaining_sec"`
	LatencyMs    int64  `json:"latency_ms"`
	Error        string `json:"error,omitempty"`
}

type BagHealth struct {
	BagID               string        `json:"bag_id"`
	Domain              string        `json:"domain,omitempty"`
	MinReplicas         int           `json:"min_replicas"`
	RecordedLeases      int           `json:"recorded_leases"`
	ActiveReplicas      int           `json:"active_replicas"`
	NonExpiringReplicas int           `json:"non_expiring_replicas"`
	ExpiringLeases      int           `json:"expiring_leases"`
	Degraded            bool          `json:"degraded"`
	NeedsRenewal        bool          `json:"needs_renewal"`
	Healthy             bool          `json:"healthy"`
	Leases              []LeaseHealth `json:"leases"`
}

type StatusOptions struct {
	MinReplicas  int
	RenewBefore  time.Duration
	GlobalConfig string
	Now          func() time.Time
}

type StatusReport struct {
	CheckedAt    int64       `json:"checked_at"`
	MinReplicas  int         `json:"min_replicas"`
	RenewBefore  string      `json:"renew_before"`
	TotalBags    int         `json:"total_bags"`
	HealthyBags  int         `json:"healthy_bags"`
	DegradedBags int         `json:"degraded_bags"`
	ExpiringBags int         `json:"expiring_bags"`
	Healthy      bool        `json:"healthy"`
	Bags         []BagHealth `json:"bags"`
}

type pinAPIResponse struct {
	BagID           string `json:"bag_id"`
	ProviderID      string `json:"provider_id"`
	ContractAddress string `json:"contract_address,omitempty"`
	Status          string `json:"status"`
	ProofHash       string `json:"proof_hash,omitempty"`
	PriceNanoton    uint64 `json:"price_nanoton"`
	ExpiresAt       int64  `json:"expires_at"`
}

type Client struct {
	HTTPClient             *http.Client
	TONTransport           TONProviderTransport
	FetchContractProviders ContractProvidersFetcher
	Now                    func() time.Time
}

func NewClient(timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Client{
		HTTPClient: &http.Client{Timeout: timeout},
		Now:        func() time.Time { return time.Now().UTC() },
	}
}

func (c *Client) httpClient() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: DefaultTimeout}
}

func (c *Client) now() time.Time {
	if c != nil && c.Now != nil {
		return c.Now()
	}
	return time.Now().UTC()
}

func EstimateLeaseCostNanoton(sizeBytes int64, leaseDays int, pricePerMBDay uint64) uint64 {
	if leaseDays <= 0 {
		leaseDays = DefaultLeaseDays
	}
	const mib = 1024 * 1024
	mb := (sizeBytes + mib - 1) / mib
	if mb < 1 {
		mb = 1
	}
	days := uint64(leaseDays)
	units := uint64(mb)
	if pricePerMBDay == 0 {
		return 0
	}
	if units > math.MaxUint64/days {
		return math.MaxUint64
	}
	unitDays := units * days
	if unitDays > math.MaxUint64/pricePerMBDay {
		return math.MaxUint64
	}
	return unitDays * pricePerMBDay
}

// ProbeProvider queries an HTTP pinning gateway's /api/v1/info endpoint.
func (c *Client) ProbeProvider(ctx context.Context, rawURL string) (ProviderInfo, int64, error) {
	base := normalizeURL(rawURL)
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/info", nil)
	if err != nil {
		return ProviderInfo{}, 0, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient().Do(req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return ProviderInfo{}, latency, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return ProviderInfo{}, latency, fmt.Errorf("read info response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ProviderInfo{}, latency, fmt.Errorf("provider info returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var info ProviderInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return ProviderInfo{}, latency, fmt.Errorf("decode provider info: %w", err)
	}
	return info, latency, nil
}

func (c *Client) Pin(ctx context.Context, opts PinOptions) (*PinResult, error) {
	bagID := strings.ToLower(strings.TrimSpace(opts.BagID))
	if !bag.IsValidBagID(bagID) {
		return nil, fmt.Errorf("invalid bag id %q", opts.BagID)
	}
	replicas := opts.Replicas
	if replicas <= 0 {
		replicas = DefaultReplicas
	}
	leaseDays := opts.LeaseDays
	if leaseDays <= 0 {
		leaseDays = DefaultLeaseDays
	}

	providers := dedupeURLs(opts.Providers)
	if len(providers) == 0 {
		return nil, errors.New("at least one provider (TON Storage provider key or HTTP gateway URL) is required")
	}

	var httpCount, tonCount int
	for _, p := range providers {
		switch {
		case isHTTPProvider(p):
			httpCount++
		default:
			if _, _, ok := ParseTONProviderKey(p); ok {
				tonCount++
			} else {
				return nil, fmt.Errorf("invalid provider %q: expected 64-hex TON Storage provider key (ton://<hex> or provider:<hex>) or http(s):// gateway URL", p)
			}
		}
	}
	if httpCount > 0 && tonCount > 0 {
		return nil, errors.New("cannot mix native TON Storage provider keys and HTTP gateway URLs in one pin call")
	}
	if tonCount > 0 {
		return c.pinTONProviders(ctx, opts, bagID, providers, replicas, leaseDays)
	}

	return c.pinHTTPGateways(ctx, opts, bagID, providers, replicas, leaseDays)
}

func (c *Client) pinHTTPGateways(ctx context.Context, opts PinOptions, bagID string, providers []string, replicas, leaseDays int) (*PinResult, error) {
	var payloadBytes []byte
	var expectedProofHash string
	totalSize := opts.TotalSize
	if opts.BagDir != "" {
		raw, err := bag.ReadBundleBytes(opts.BagDir)
		if err != nil {
			return nil, fmt.Errorf("read bag payload: %w", err)
		}
		payloadBytes = raw
		sum := sha256.Sum256(raw)
		expectedProofHash = hex.EncodeToString(sum[:])
		if totalSize <= 0 {
			totalSize = int64(len(raw))
		}
	}

	probed := make([]ProbedProvider, len(providers))
	var wg sync.WaitGroup
	for i, u := range providers {
		wg.Add(1)
		go func(idx int, url string) {
			defer wg.Done()
			info, latency, err := c.ProbeProvider(ctx, url)
			p := ProbedProvider{
				URL:       url,
				Info:      info,
				LatencyMs: latency,
			}
			if err != nil {
				p.Eligible = false
				p.Reason = err.Error()
				probed[idx] = p
				return
			}
			est := EstimateLeaseCostNanoton(totalSize, leaseDays, info.PricePerMBDayNanoton)
			p.EstimatedPriceNanoton = est

			switch {
			case !info.IsHealthy():
				p.Eligible = false
				p.Reason = "provider reports unhealthy"
			case info.MaxBagSizeBytes > 0 && totalSize > info.MaxBagSizeBytes:
				p.Eligible = false
				p.Reason = fmt.Sprintf("bag size %d exceeds max %d", totalSize, info.MaxBagSizeBytes)
			case info.AvailableBytes > 0 && totalSize > info.AvailableBytes:
				p.Eligible = false
				p.Reason = fmt.Sprintf("insufficient free space (%d < %d)", info.AvailableBytes, totalSize)
			case opts.MaxPriceNanoton > 0 && est > opts.MaxPriceNanoton:
				p.Eligible = false
				p.Reason = fmt.Sprintf("estimated cost %d exceeds max %d nanoton", est, opts.MaxPriceNanoton)
			default:
				p.Eligible = true
			}
			probed[idx] = p
		}(i, u)
	}
	wg.Wait()

	eligible := make([]ProbedProvider, 0, len(probed))
	for _, p := range probed {
		if p.Eligible {
			eligible = append(eligible, p)
		}
	}
	sort.Slice(eligible, func(i, j int) bool {
		if eligible[i].EstimatedPriceNanoton != eligible[j].EstimatedPriceNanoton {
			return eligible[i].EstimatedPriceNanoton < eligible[j].EstimatedPriceNanoton
		}
		if eligible[i].Info.UptimePercent != eligible[j].Info.UptimePercent {
			return eligible[i].Info.UptimePercent > eligible[j].Info.UptimePercent
		}
		return eligible[i].URL < eligible[j].URL
	})

	result := &PinResult{
		Mode:     ModeHTTPGateway,
		BagID:    bagID,
		DryRun:   opts.DryRun,
		Replicas: replicas,
		Probed:   probed,
	}

	if len(eligible) < replicas {
		for _, p := range eligible {
			result.Selected = append(result.Selected, p.URL)
		}
		return result, fmt.Errorf("insufficient eligible providers: found %d, need %d", len(eligible), replicas)
	}

	if opts.DryRun {
		for i := 0; i < replicas; i++ {
			result.Selected = append(result.Selected, eligible[i].URL)
		}
		return result, nil
	}

	// Attempt top N eligible gateways concurrently, then spill over to remaining backups on failure.
	cursor := 0
	for len(result.Leases) < replicas && cursor < len(eligible) {
		needed := replicas - len(result.Leases)
		end := cursor + needed
		if end > len(eligible) {
			end = len(eligible)
		}
		batch := eligible[cursor:end]
		cursor = end

		type attempt struct {
			lease ProviderLease
			url   string
			err   error
		}
		attempts := make([]attempt, len(batch))
		var bwg sync.WaitGroup
		for i, candidate := range batch {
			bwg.Add(1)
			go func(idx int, cand ProbedProvider) {
				defer bwg.Done()
				lease, err := c.pinOneHTTP(ctx, cand, bagID, payloadBytes, expectedProofHash, totalSize, opts.ChunkCount, opts.HeaderHash, leaseDays, opts.MaxPriceNanoton)
				attempts[idx] = attempt{lease: lease, url: cand.URL, err: err}
			}(i, candidate)
		}
		bwg.Wait()

		for _, a := range attempts {
			if a.err != nil {
				result.Failures = append(result.Failures, PinFailure{
					ProviderURL: a.url,
					Error:       a.err.Error(),
				})
				continue
			}
			result.Selected = append(result.Selected, a.url)
			result.Leases = append(result.Leases, a.lease)
		}
	}

	sort.Slice(result.Leases, func(i, j int) bool {
		return result.Leases[i].ProviderURL < result.Leases[j].ProviderURL
	})

	if len(result.Leases) < replicas {
		return result, fmt.Errorf("quorum not met: pinned %d of %d required replicas", len(result.Leases), replicas)
	}
	return result, nil
}

func (c *Client) pinOneHTTP(
	ctx context.Context,
	cand ProbedProvider,
	bagID string,
	payload []byte,
	expectedProofHash string,
	totalSize int64,
	chunkCount int64,
	headerHash string,
	leaseDays int,
	maxPrice uint64,
) (ProviderLease, error) {
	var body io.Reader
	contentType := "application/octet-stream"
	if payload != nil {
		body = bytes.NewReader(payload)
	} else {
		reqObj := map[string]any{
			"bag_id":     bagID,
			"lease_days": leaseDays,
			"total_size": totalSize,
		}
		raw, err := json.Marshal(reqObj)
		if err != nil {
			return ProviderLease{}, err
		}
		body = bytes.NewReader(raw)
		contentType = "application/json"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cand.URL+"/api/v1/bags", body)
	if err != nil {
		return ProviderLease{}, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Ton-Bag-Id", bagID)
	req.Header.Set("X-Ton-Bag-Size", strconv.FormatInt(totalSize, 10))
	req.Header.Set("X-Ton-Bag-Chunks", strconv.FormatInt(chunkCount, 10))
	req.Header.Set("X-Ton-Lease-Days", strconv.Itoa(leaseDays))
	if headerHash != "" {
		req.Header.Set("X-Ton-Manifest-Hash", headerHash)
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return ProviderLease{}, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return ProviderLease{}, fmt.Errorf("read pin response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ProviderLease{}, fmt.Errorf("pin returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var pr pinAPIResponse
	if err := json.Unmarshal(respBody, &pr); err != nil {
		return ProviderLease{}, fmt.Errorf("decode pin response: %w", err)
	}

	if !strings.EqualFold(strings.TrimSpace(pr.BagID), bagID) {
		return ProviderLease{}, fmt.Errorf("provider returned mismatched bag_id %q (want %s)", pr.BagID, bagID)
	}
	if expectedProofHash != "" && pr.ProofHash != "" && !strings.EqualFold(pr.ProofHash, expectedProofHash) {
		return ProviderLease{}, fmt.Errorf("provider returned mismatched proof_hash %q (want %s)", pr.ProofHash, expectedProofHash)
	}
	price := pr.PriceNanoton
	if price == 0 {
		price = cand.EstimatedPriceNanoton
	}
	if maxPrice > 0 && price > maxPrice {
		return ProviderLease{}, fmt.Errorf("provider quoted %d nanoton, exceeding max %d", price, maxPrice)
	}

	nowTs := c.now().Unix()
	expiresAt := pr.ExpiresAt
	if expiresAt == 0 {
		expiresAt = nowTs + int64(leaseDays)*86400
	}
	status := strings.TrimSpace(pr.Status)
	if status == "" {
		status = "active"
	}
	providerID := pr.ProviderID
	if providerID == "" {
		providerID = cand.Info.ProviderID
	}

	return ProviderLease{
		Mode:            ModeHTTPGateway,
		ProviderURL:     cand.URL,
		ProviderID:      providerID,
		ContractAddress: pr.ContractAddress,
		Status:          status,
		PriceNanoton:    price,
		ProofHash:       pr.ProofHash,
		PinnedAt:        nowTs,
		ExpiresAt:       expiresAt,
	}, nil
}

func (c *Client) CheckBagStatus(ctx context.Context, rawURL, bagID string) (BagRemoteStatus, int64, error) {
	base := normalizeURL(rawURL)
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/bags/"+strings.ToLower(bagID), nil)
	if err != nil {
		return BagRemoteStatus{}, 0, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient().Do(req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return BagRemoteStatus{}, latency, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return BagRemoteStatus{}, latency, fmt.Errorf("read status response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return BagRemoteStatus{}, latency, fmt.Errorf("bag status returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var st BagRemoteStatus
	if err := json.Unmarshal(raw, &st); err != nil {
		return BagRemoteStatus{}, latency, fmt.Errorf("decode bag status: %w", err)
	}
	return st, latency, nil
}

func (c *Client) CheckBagHealth(ctx context.Context, bs BagState, opts StatusOptions) BagHealth {
	tr := c.TONTransport
	var closeTr func()
	if tr == nil && bagHasTONLeases(bs) {
		if adnlTr, err := NewADNLProviderTransport(ctx, opts.GlobalConfig); err == nil {
			tr = adnlTr
			closeTr = adnlTr.Close
		}
	}
	if closeTr != nil {
		defer closeTr()
	}
	return c.checkBagHealthWithTransport(ctx, bs, opts, tr)
}

func (c *Client) checkBagHealthWithTransport(ctx context.Context, bs BagState, opts StatusOptions, sharedTr TONProviderTransport) BagHealth {
	minReplicas := opts.MinReplicas
	if minReplicas <= 0 {
		minReplicas = 2
	}
	renewBefore := opts.RenewBefore
	if renewBefore <= 0 {
		renewBefore = 72 * time.Hour
	}
	nowTime := c.now()
	if opts.Now != nil {
		nowTime = opts.Now()
	}
	nowUnix := nowTime.Unix()

	leases := make([]LeaseHealth, len(bs.Leases))
	var wg sync.WaitGroup
	for i, l := range bs.Leases {
		wg.Add(1)
		go func(idx int, lease ProviderLease) {
			defer wg.Done()
			if lease.Mode == ModeTONProvider || (!isHTTPProvider(lease.ProviderURL) && lease.ProviderURL != "") {
				if _, _, ok := ParseTONProviderKey(lease.ProviderURL); ok || lease.Mode == ModeTONProvider {
					leases[idx] = c.checkTONLeaseHealth(ctx, bs, lease, nowUnix, renewBefore, opts.GlobalConfig, sharedTr)
					return
				}
			}

			lh := LeaseHealth{
				Mode:        ModeHTTPGateway,
				ProviderURL: lease.ProviderURL,
				ProviderID:  lease.ProviderID,
				ExpiresAt:   lease.ExpiresAt,
				Status:      "unreachable",
			}
			remote, latency, err := c.CheckBagStatus(ctx, lease.ProviderURL, bs.BagID)
			lh.LatencyMs = latency
			if err != nil {
				lh.Error = err.Error()
				leases[idx] = lh
				return
			}
			lh.Reachable = true
			if remote.ProviderID != "" {
				lh.ProviderID = remote.ProviderID
			}
			if remote.ExpiresAt > 0 {
				lh.ExpiresAt = remote.ExpiresAt
			}
			lh.Status = strings.ToLower(strings.TrimSpace(remote.Status))
			if lh.Status == "" {
				lh.Status = "unknown"
			}
			if !strings.EqualFold(remote.BagID, bs.BagID) {
				lh.Error = fmt.Sprintf("bag_id mismatch: %q", remote.BagID)
				leases[idx] = lh
				return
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

			isActiveStatus := lh.Status == "active" || lh.Status == "pinned" || lh.Status == "seeding"
			lh.Active = isActiveStatus && !lh.Expired
			leases[idx] = lh
		}(i, l)
	}
	wg.Wait()

	bh := BagHealth{
		BagID:          bs.BagID,
		Domain:         bs.Domain,
		MinReplicas:    minReplicas,
		RecordedLeases: len(bs.Leases),
		Leases:         leases,
	}
	for _, lh := range leases {
		if lh.Active {
			bh.ActiveReplicas++
			if !lh.Expiring {
				bh.NonExpiringReplicas++
			}
		}
		if lh.Expiring || lh.Expired {
			bh.ExpiringLeases++
		}
	}
	bh.Degraded = bh.ActiveReplicas < minReplicas
	bh.NeedsRenewal = bh.ExpiringLeases > 0 || bh.NonExpiringReplicas < minReplicas
	bh.Healthy = !bh.Degraded && !bh.NeedsRenewal
	return bh
}

func (c *Client) CheckStatus(ctx context.Context, st *State, opts StatusOptions) *StatusReport {
	minReplicas := opts.MinReplicas
	if minReplicas <= 0 {
		minReplicas = 2
	}
	renewBefore := opts.RenewBefore
	if renewBefore <= 0 {
		renewBefore = 72 * time.Hour
	}
	nowTime := c.now()
	if opts.Now != nil {
		nowTime = opts.Now()
	}

	bagIDs := make([]string, 0, len(st.Bags))
	for id := range st.Bags {
		bagIDs = append(bagIDs, id)
	}
	sort.Strings(bagIDs)

	report := &StatusReport{
		CheckedAt:   nowTime.Unix(),
		MinReplicas: minReplicas,
		RenewBefore: renewBefore.String(),
		TotalBags:   len(bagIDs),
		Healthy:     len(bagIDs) > 0,
		Bags:        make([]BagHealth, 0, len(bagIDs)),
	}

	sharedTr := c.TONTransport
	var closeShared func()
	if sharedTr == nil && stateHasTONLeases(st) {
		if adnlTr, err := NewADNLProviderTransport(ctx, opts.GlobalConfig); err == nil {
			sharedTr = adnlTr
			closeShared = adnlTr.Close
		}
	}
	if closeShared != nil {
		defer closeShared()
	}

	for _, id := range bagIDs {
		bh := c.checkBagHealthWithTransport(ctx, st.Bags[id], opts, sharedTr)
		report.Bags = append(report.Bags, bh)
		if bh.Healthy {
			report.HealthyBags++
		} else {
			report.Healthy = false
		}
		if bh.Degraded {
			report.DegradedBags++
		}
		if bh.NeedsRenewal {
			report.ExpiringBags++
		}
	}
	return report
}

func bagHasTONLeases(bs BagState) bool {
	for _, l := range bs.Leases {
		if l.Mode == ModeTONProvider {
			return true
		}
		if !isHTTPProvider(l.ProviderURL) && l.ProviderURL != "" {
			if _, _, ok := ParseTONProviderKey(l.ProviderURL); ok {
				return true
			}
		}
	}
	return false
}

func stateHasTONLeases(st *State) bool {
	if st == nil {
		return false
	}
	for _, bs := range st.Bags {
		if bagHasTONLeases(bs) {
			return true
		}
	}
	return false
}

func normalizeURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

func dedupeURLs(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		for _, part := range strings.Split(item, ",") {
			u := normalizeURL(part)
			if u == "" {
				continue
			}
			if _, ok := seen[u]; ok {
				continue
			}
			seen[u] = struct{}{}
			out = append(out, u)
		}
	}
	return out
}
