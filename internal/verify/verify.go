package verify

import (
	"context"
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

	"github.com/Aloeidae/ton-pages/internal/dns"
)

const DefaultTimeout = 10 * time.Second

type Options struct {
	Domain             string
	GatewayURL         string
	Path               string
	ExpectedBagID      string
	ExpectedBodySHA256 string
	Timeout            time.Duration
}

type StageResult struct {
	Name      string `json:"name"`
	OK        bool   `json:"ok"`
	LatencyMs int64  `json:"latency_ms"`
	Detail    string `json:"detail"`
}

type Report struct {
	Domain             string        `json:"domain"`
	TargetURL          string        `json:"target_url"`
	ExpectedBagID      string        `json:"expected_bag_id,omitempty"`
	ObservedBagID      string        `json:"observed_bag_id,omitempty"`
	ObservedADNL       string        `json:"observed_adnl,omitempty"`
	ObservedTransport  string        `json:"observed_transport,omitempty"`
	ExpectedBodySHA256 string        `json:"expected_body_sha256,omitempty"`
	BodySHA256         string        `json:"body_sha256,omitempty"`
	BodyBytes          int64         `json:"body_bytes"`
	ContentType        string        `json:"content_type,omitempty"`
	HTTPStatus         int           `json:"http_status"`
	TotalLatencyMs     int64         `json:"total_latency_ms"`
	OK                 bool          `json:"ok"`
	Stages             []StageResult `json:"stages"`
	Error              string        `json:"error,omitempty"`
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

	expectedBag := strings.ToLower(strings.TrimSpace(opts.ExpectedBagID))
	expectedBodyHash := strings.ToLower(strings.TrimSpace(opts.ExpectedBodySHA256))

	report := &Report{
		Domain:             domain,
		TargetURL:          targetURL,
		ExpectedBagID:      expectedBag,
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

	integrityOK, integrityDetail := verifyIntegrity(expectedBag, report.ObservedBagID, expectedBodyHash, report.BodySHA256)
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

func verifyIntegrity(expectedBag, observedBag, expectedBodyHash, actualBodyHash string) (bool, string) {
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
