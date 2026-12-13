package verify

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"time"

	"github.com/xssnick/tonutils-go/adnl"
	adnladdr "github.com/xssnick/tonutils-go/adnl/address"
	"github.com/xssnick/tonutils-go/adnl/dht"
	"github.com/xssnick/tonutils-go/adnl/rldp"
	"github.com/xssnick/tonutils-go/tl"

	"github.com/Aloeidae/ton-pages/internal/dns"
)

const DefaultTimeout = 10 * time.Second

func init() {
	tl.Register(rldpHTTPGetCapabilities{}, "http.getCapabilities capabilities:long = http.Capabilities")
	tl.Register(rldpHTTPCapabilities{}, "http.capabilities capabilities:long = http.Capabilities")
}

type rldpHTTPGetCapabilities struct {
	Capabilities uint64 `tl:"long"`
}

type rldpHTTPCapabilities struct {
	Capabilities uint64 `tl:"long"`
}

type NativeDNSResolver interface {
	Resolve(ctx context.Context, domain string) (*dns.ResolvedDomain, error)
}

type ADNLProbeResult struct {
	Endpoint     string
	Transport    string
	Capabilities uint64
}

type ADNLProber interface {
	ProbeADNL(ctx context.Context, adnlIDHex string) (*ADNLProbeResult, error)
}

type Options struct {
	Domain             string
	GatewayURL         string
	GlobalConfig       string
	Liteserver         string
	CheckADNL          bool
	Path               string
	ExpectedBagID      string
	ExpectedADNL       string
	ExpectedBodySHA256 string
	Timeout            time.Duration
	NativeResolver     NativeDNSResolver
	ADNLProber         ADNLProber
}

type StageResult struct {
	Name      string `json:"name"`
	OK        bool   `json:"ok"`
	LatencyMs int64  `json:"latency_ms"`
	Detail    string `json:"detail"`
}

type Report struct {
	Mode               string              `json:"mode"`
	Domain             string              `json:"domain"`
	TargetURL          string              `json:"target_url,omitempty"`
	OnChain            *dns.ResolvedDomain `json:"on_chain,omitempty"`
	ExpectedBagID      string              `json:"expected_bag_id,omitempty"`
	ExpectedADNL       string              `json:"expected_adnl,omitempty"`
	ObservedBagID      string              `json:"observed_bag_id,omitempty"`
	ObservedADNL       string              `json:"observed_adnl,omitempty"`
	ObservedADNLAddr   string              `json:"observed_adnl_addr,omitempty"`
	ObservedTransport  string              `json:"observed_transport,omitempty"`
	ExpectedBodySHA256 string              `json:"expected_body_sha256,omitempty"`
	BodySHA256         string              `json:"body_sha256,omitempty"`
	BodyBytes          int64               `json:"body_bytes"`
	ContentType        string              `json:"content_type,omitempty"`
	HTTPStatus         int                 `json:"http_status,omitempty"`
	TotalLatencyMs     int64               `json:"total_latency_ms"`
	OK                 bool                `json:"ok"`
	Stages             []StageResult       `json:"stages"`
	Error              string              `json:"error,omitempty"`
}

type dnsProbeResponse struct {
	Domain    string `json:"domain,omitempty"`
	BagID     string `json:"bag_id,omitempty"`
	ADNLID    string `json:"adnl_id,omitempty"`
	Transport string `json:"transport,omitempty"`
}

func Run(ctx context.Context, opts Options) (*Report, error) {
	domain, err := dns.NormalizeDomain(opts.Domain)
	if err != nil {
		return nil, err
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	expectedBag := strings.ToLower(strings.TrimSpace(opts.ExpectedBagID))
	expectedADNL := strings.ToLower(strings.TrimSpace(opts.ExpectedADNL))
	expectedBodyHash := strings.ToLower(strings.TrimSpace(opts.ExpectedBodySHA256))

	hasNative := strings.TrimSpace(opts.GlobalConfig) != "" || strings.TrimSpace(opts.Liteserver) != "" || opts.NativeResolver != nil
	hasGateway := strings.TrimSpace(opts.GatewayURL) != ""

	if hasNative {
		return runNative(ctx, domain, opts, timeout, expectedBag, expectedADNL, expectedBodyHash, hasGateway)
	}
	return runGateway(ctx, domain, opts, timeout, expectedBag, expectedADNL, expectedBodyHash)
}

func runNative(
	ctx context.Context,
	domain string,
	opts Options,
	timeout time.Duration,
	expectedBag, expectedADNL, expectedBodyHash string,
	alsoGateway bool,
) (*Report, error) {
	mode := "ton-native"
	if alsoGateway {
		mode = "hybrid"
	}

	report := &Report{
		Mode:               mode,
		Domain:             domain,
		ExpectedBagID:      expectedBag,
		ExpectedADNL:       expectedADNL,
		ExpectedBodySHA256: expectedBodyHash,
	}

	totalStart := time.Now()
	dnsStart := time.Now()
	var resolved *dns.ResolvedDomain
	var err error
	if opts.NativeResolver != nil {
		resolved, err = opts.NativeResolver.Resolve(ctx, domain)
	} else {
		resolved, err = dns.ResolveOnChain(ctx, domain, dns.ResolveOptions{
			GlobalConfig: opts.GlobalConfig,
			Liteserver:   opts.Liteserver,
			Timeout:      timeout,
		})
	}
	dnsLatency := time.Since(dnsStart).Milliseconds()
	if err != nil {
		report.TotalLatencyMs = time.Since(totalStart).Milliseconds()
		report.Stages = []StageResult{
			{Name: "dns", OK: false, LatencyMs: dnsLatency, Detail: err.Error()},
		}
		report.Error = fmt.Sprintf("dns: %v", err)
		return report, errors.New(report.Error)
	}

	report.OnChain = resolved
	report.ObservedBagID = strings.ToLower(strings.TrimSpace(resolved.EffectiveBagID()))
	report.ObservedADNL = strings.ToLower(strings.TrimSpace(resolved.SiteADNL))
	report.ObservedTransport = "ton-liteserver"

	dnsDetail := fmt.Sprintf("on-chain resolved (bag=%s, adnl=%s)", shortID(report.ObservedBagID), shortID(report.ObservedADNL))
	dnsStage := StageResult{
		Name:      "dns",
		OK:        report.ObservedBagID != "" || report.ObservedADNL != "",
		LatencyMs: dnsLatency,
		Detail:    dnsDetail,
	}
	if !dnsStage.OK {
		dnsStage.Detail = "domain resolved on-chain with no storage or site record"
	}
	stages := []StageResult{dnsStage}

	if (opts.CheckADNL || opts.ADNLProber != nil) && report.ObservedADNL != "" {
		adnlStart := time.Now()
		var probeRes *ADNLProbeResult
		var adnlErr error
		if opts.ADNLProber != nil {
			probeRes, adnlErr = opts.ADNLProber.ProbeADNL(ctx, report.ObservedADNL)
		} else {
			probeRes, adnlErr = probeADNLOverDHT(ctx, opts.GlobalConfig, report.ObservedADNL, timeout)
		}
		adnlLatency := time.Since(adnlStart).Milliseconds()
		if adnlErr != nil {
			stages = append(stages, StageResult{
				Name:      "adnl",
				OK:        false,
				LatencyMs: adnlLatency,
				Detail:    adnlErr.Error(),
			})
		} else {
			report.ObservedADNLAddr = probeRes.Endpoint
			report.ObservedTransport = probeRes.Transport
			stages = append(stages, StageResult{
				Name:      "adnl",
				OK:        true,
				LatencyMs: adnlLatency,
				Detail:    fmt.Sprintf("%s reachable at %s", probeRes.Transport, probeRes.Endpoint),
			})
		}
	}

	if alsoGateway {
		gwRep, gwErr := runGateway(ctx, domain, opts, timeout, expectedBag, expectedADNL, expectedBodyHash)
		if gwRep != nil {
			report.TargetURL = gwRep.TargetURL
			report.HTTPStatus = gwRep.HTTPStatus
			report.BodyBytes = gwRep.BodyBytes
			report.BodySHA256 = gwRep.BodySHA256
			report.ContentType = gwRep.ContentType
			for _, st := range gwRep.Stages {
				if st.Name == "dns" || st.Name == "integrity" {
					continue
				}
				stages = append(stages, st)
			}
		} else if gwErr != nil {
			stages = append(stages, StageResult{Name: "http", OK: false, Detail: gwErr.Error()})
		}
	}

	integrityOK, integrityDetail := verifyNativeIntegrity(expectedBag, report.ObservedBagID, expectedADNL, report.ObservedADNL, expectedBodyHash, report.BodySHA256)
	stages = append(stages, StageResult{
		Name:      "integrity",
		OK:        integrityOK,
		LatencyMs: 0,
		Detail:    integrityDetail,
	})

	report.Stages = stages
	report.TotalLatencyMs = time.Since(totalStart).Milliseconds()
	report.OK = true
	var errs []string
	for _, st := range report.Stages {
		if !st.OK {
			report.OK = false
			errs = append(errs, fmt.Sprintf("%s: %s", st.Name, st.Detail))
		}
	}
	if !report.OK {
		report.Error = strings.Join(errs, "; ")
		return report, errors.New(report.Error)
	}
	return report, nil
}

func runGateway(
	ctx context.Context,
	domain string,
	opts Options,
	timeout time.Duration,
	expectedBag, expectedADNL, expectedBodyHash string,
) (*Report, error) {
	reqPath := strings.TrimSpace(opts.Path)
	if reqPath == "" {
		reqPath = "/"
	}
	if !strings.HasPrefix(reqPath, "/") {
		reqPath = "/" + reqPath
	}

	baseURL := strings.TrimRight(strings.TrimSpace(opts.GatewayURL), "/")
	if baseURL == "" {
		baseURL = "http://" + domain
	}
	parsedBase, err := url.Parse(baseURL)
	if err != nil || parsedBase.Scheme == "" || parsedBase.Host == "" {
		return nil, fmt.Errorf("invalid gateway URL %q", baseURL)
	}
	targetURL := baseURL + reqPath

	report := &Report{
		Mode:               "http-gateway",
		Domain:             domain,
		TargetURL:          targetURL,
		ExpectedBagID:      expectedBag,
		ExpectedADNL:       expectedADNL,
		ExpectedBodySHA256: expectedBodyHash,
	}

	totalStart := time.Now()
	client := &http.Client{Timeout: timeout}

	// Optional DNS probe endpoint on gateway; falls back to response headers on 404/405.
	dnsStage := StageResult{Name: "dns", OK: true, Detail: "via gateway headers"}
	dnsProbeStart := time.Now()
	if probeResp, ok := probeGatewayDNS(ctx, client, baseURL, domain); ok {
		dnsStage.LatencyMs = time.Since(dnsProbeStart).Milliseconds()
		if probeResp.BagID != "" {
			report.ObservedBagID = strings.ToLower(strings.TrimSpace(probeResp.BagID))
		}
		if probeResp.ADNLID != "" {
			report.ObservedADNL = strings.ToLower(strings.TrimSpace(probeResp.ADNLID))
		}
		if probeResp.Transport != "" {
			report.ObservedTransport = strings.TrimSpace(probeResp.Transport)
		}
		dnsStage.Detail = fmt.Sprintf("resolved via gateway dns api (bag=%s)", shortID(report.ObservedBagID))
	}

	var connectStart, connectDone, firstByte time.Time
	var connectDuration time.Duration
	trace := &httptrace.ClientTrace{
		ConnectStart: func(_, _ string) {
			connectStart = time.Now()
		},
		ConnectDone: func(_, _ string, err error) {
			if err == nil && !connectStart.IsZero() {
				connectDone = time.Now()
				connectDuration = connectDone.Sub(connectStart)
			}
		},
		GotFirstResponseByte: func() {
			firstByte = time.Now()
		},
	}

	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Host = domain
	req.Header.Set("X-Ton-Domain", domain)
	req.Header.Set("User-Agent", "ton-pages/verify")

	httpStart := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		report.TotalLatencyMs = time.Since(totalStart).Milliseconds()
		report.Stages = []StageResult{
			dnsStage,
			{Name: "transport", OK: false, LatencyMs: time.Since(httpStart).Milliseconds(), Detail: err.Error()},
		}
		report.Error = fmt.Sprintf("fetch %s: %v", targetURL, err)
		return report, errors.New(report.Error)
	}
	defer resp.Body.Close()

	hasher := sha256.New()
	bodyLen, readErr := io.Copy(hasher, resp.Body)
	httpElapsed := time.Since(httpStart).Milliseconds()
	if readErr != nil {
		report.TotalLatencyMs = time.Since(totalStart).Milliseconds()
		report.HTTPStatus = resp.StatusCode
		report.Error = fmt.Sprintf("read body: %v", readErr)
		report.Stages = []StageResult{
			dnsStage,
			{Name: "transport", OK: true, LatencyMs: connectDuration.Milliseconds(), Detail: "connected"},
			{Name: "http", OK: false, LatencyMs: httpElapsed, Detail: readErr.Error()},
		}
		return report, errors.New(report.Error)
	}

	report.HTTPStatus = resp.StatusCode
	report.BodyBytes = bodyLen
	report.BodySHA256 = hex.EncodeToString(hasher.Sum(nil))
	report.ContentType = resp.Header.Get("Content-Type")

	if hdrBag := firstHeader(resp.Header, "X-Ton-Bag-Id", "X-Ton-Dns-Bag-Id"); hdrBag != "" {
		report.ObservedBagID = strings.ToLower(hdrBag)
		if dnsStage.Detail == "via gateway headers" {
			dnsStage.LatencyMs = connectDuration.Milliseconds()
			dnsStage.Detail = fmt.Sprintf("resolved via header (bag=%s)", shortID(report.ObservedBagID))
		}
	}
	if hdrADNL := resp.Header.Get("X-Ton-Adnl-Id"); hdrADNL != "" {
		report.ObservedADNL = strings.ToLower(strings.TrimSpace(hdrADNL))
	}
	if hdrTransport := firstHeader(resp.Header, "X-Ton-Transport", "X-Ton-Protocol"); hdrTransport != "" {
		report.ObservedTransport = hdrTransport
	}

	transportDetail := "http gateway"
	if report.ObservedTransport != "" {
		transportDetail = report.ObservedTransport
	}
	if report.ObservedADNL != "" {
		transportDetail += fmt.Sprintf(" (adnl=%s)", shortID(report.ObservedADNL))
	}
	transportStage := StageResult{
		Name:      "transport",
		OK:        true,
		LatencyMs: connectDuration.Milliseconds(),
		Detail:    transportDetail,
	}

	ttfbMs := int64(0)
	if !firstByte.IsZero() {
		ttfbMs = firstByte.Sub(httpStart).Milliseconds()
	}
	httpOK := resp.StatusCode >= 200 && resp.StatusCode < 300
	httpStage := StageResult{
		Name:      "http",
		OK:        httpOK,
		LatencyMs: httpElapsed,
		Detail:    fmt.Sprintf("HTTP %d (%d bytes, ttfb %dms)", resp.StatusCode, bodyLen, ttfbMs),
	}

	integrityOK, integrityDetail := verifyIntegrity(expectedBag, report.ObservedBagID, expectedADNL, report.ObservedADNL, expectedBodyHash, report.BodySHA256)
	integrityStage := StageResult{
		Name:      "integrity",
		OK:        integrityOK,
		LatencyMs: 0,
		Detail:    integrityDetail,
	}

	report.Stages = []StageResult{dnsStage, transportStage, httpStage, integrityStage}
	report.TotalLatencyMs = time.Since(totalStart).Milliseconds()
	report.OK = dnsStage.OK && transportStage.OK && httpStage.OK && integrityStage.OK

	if !report.OK {
		var errs []string
		for _, st := range report.Stages {
			if !st.OK {
				errs = append(errs, fmt.Sprintf("%s: %s", st.Name, st.Detail))
			}
		}
		report.Error = strings.Join(errs, "; ")
		return report, errors.New(report.Error)
	}
	return report, nil
}

func probeADNLOverDHT(ctx context.Context, globalConfig, adnlIDHex string, timeout time.Duration) (*ADNLProbeResult, error) {
	adnlBytes, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(adnlIDHex)))
	if err != nil || len(adnlBytes) != 32 {
		return nil, fmt.Errorf("invalid ADNL id %q", adnlIDHex)
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cfg, err := dns.LoadGlobalConfig(probeCtx, globalConfig)
	if err != nil {
		return nil, err
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate ephemeral adnl key: %w", err)
	}
	gate := adnl.NewGateway(priv)
	if err := gate.StartClient(); err != nil {
		return nil, fmt.Errorf("start adnl gateway client: %w", err)
	}
	defer gate.Close()

	dhtClient, err := dht.NewClientFromConfig(gate, cfg)
	if err != nil {
		return nil, fmt.Errorf("create dht client: %w", err)
	}
	defer dhtClient.Close()

	addrList, pubKey, err := dhtClient.FindAddresses(probeCtx, adnlBytes)
	if err != nil {
		return nil, fmt.Errorf("dht find addresses for %s: %w", shortID(adnlIDHex), err)
	}
	if addrList == nil || len(addrList.Addresses) == 0 {
		return nil, fmt.Errorf("no ADNL endpoints found in DHT for %s", shortID(adnlIDHex))
	}

	var dialStr string
	for _, a := range addrList.Addresses {
		if s, err := adnladdr.DialString(a); err == nil {
			dialStr = s
			break
		}
	}
	if dialStr == "" {
		return nil, fmt.Errorf("no dialable ADNL address for %s", shortID(adnlIDHex))
	}

	peer, err := gate.RegisterClient(dialStr, pubKey)
	if err != nil {
		return nil, fmt.Errorf("adnl connect %s: %w", dialStr, err)
	}
	defer peer.Close()

	rldpClient := rldp.NewClientV2(peer)
	var caps rldpHTTPCapabilities
	if err := rldpClient.DoQuery(probeCtx, 1024, rldpHTTPGetCapabilities{Capabilities: 1}, &caps); err != nil {
		return &ADNLProbeResult{
			Endpoint:  dialStr,
			Transport: "adnl/dht",
		}, nil
	}

	return &ADNLProbeResult{
		Endpoint:     dialStr,
		Transport:    "adnl/rldp2",
		Capabilities: caps.Capabilities,
	}, nil
}

func probeGatewayDNS(ctx context.Context, client *http.Client, baseURL, domain string) (dnsProbeResponse, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/v1/dns/"+url.PathEscape(domain), nil)
	if err != nil {
		return dnsProbeResponse{}, false
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return dnsProbeResponse{}, false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return dnsProbeResponse{}, false
	}
	var out dnsProbeResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil {
		return dnsProbeResponse{}, false
	}
	return out, true
}

func verifyIntegrity(expectedBag, observedBag, expectedADNL, observedADNL, expectedBodyHash, actualBodyHash string) (bool, string) {
	var checks []string
	if expectedBag != "" {
		if observedBag != "" {
			if !strings.EqualFold(observedBag, expectedBag) {
				return false, fmt.Sprintf("bag_id mismatch: got %s, want %s", observedBag, expectedBag)
			}
			checks = append(checks, "bag_id matched")
		} else if expectedBodyHash == "" {
			return false, "gateway did not return X-Ton-Bag-Id header to verify expected bag"
		}
	}
	if expectedADNL != "" {
		if observedADNL == "" {
			return false, "no ADNL address observed to verify expected site record"
		}
		if !strings.EqualFold(observedADNL, expectedADNL) {
			return false, fmt.Sprintf("adnl mismatch: got %s, want %s", observedADNL, expectedADNL)
		}
		checks = append(checks, "adnl matched")
	}
	if expectedBodyHash != "" {
		if !strings.EqualFold(actualBodyHash, expectedBodyHash) {
			return false, fmt.Sprintf("body sha256 mismatch: got %s, want %s", actualBodyHash, expectedBodyHash)
		}
		checks = append(checks, "body sha256 matched")
	}
	if len(checks) == 0 {
		return true, fmt.Sprintf("body sha256=%s", shortID(actualBodyHash))
	}
	return true, strings.Join(checks, ", ")
}

func verifyNativeIntegrity(expectedBag, observedBag, expectedADNL, observedADNL, expectedBodyHash, actualBodyHash string) (bool, string) {
	var checks []string
	if expectedBag != "" {
		if observedBag == "" {
			return false, "no on-chain storage bag_id record found"
		}
		if !strings.EqualFold(observedBag, expectedBag) {
			return false, fmt.Sprintf("on-chain bag_id mismatch: got %s, want %s", observedBag, expectedBag)
		}
		checks = append(checks, "on-chain bag_id matched")
	}
	if expectedADNL != "" {
		if observedADNL == "" {
			return false, "no on-chain site ADNL record found"
		}
		if !strings.EqualFold(observedADNL, expectedADNL) {
			return false, fmt.Sprintf("on-chain adnl mismatch: got %s, want %s", observedADNL, expectedADNL)
		}
		checks = append(checks, "on-chain adnl matched")
	}
	if expectedBodyHash != "" && actualBodyHash != "" {
		if !strings.EqualFold(actualBodyHash, expectedBodyHash) {
			return false, fmt.Sprintf("body sha256 mismatch: got %s, want %s", actualBodyHash, expectedBodyHash)
		}
		checks = append(checks, "body sha256 matched")
	}
	if len(checks) == 0 {
		return true, fmt.Sprintf("on-chain bag=%s adnl=%s", shortID(observedBag), shortID(observedADNL))
	}
	return true, strings.Join(checks, ", ")
}

func firstHeader(h http.Header, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(h.Get(k)); v != "" {
			return v
		}
	}
	return ""
}

func shortID(id string) string {
	if len(id) <= 12 {
		if id == "" {
			return "none"
		}
		return id
	}
	return id[:12]
}
