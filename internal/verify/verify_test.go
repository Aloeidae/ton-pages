package verify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Aloeidae/ton-pages/internal/dns"
)

type stubNativeResolver struct {
	res *dns.ResolvedDomain
	err error
}

func (s stubNativeResolver) Resolve(_ context.Context, _ string) (*dns.ResolvedDomain, error) {
	return s.res, s.err
}

type stubADNLProber struct {
	res *ADNLProbeResult
	err error
}

func (s stubADNLProber) ProbeADNL(_ context.Context, _ string) (*ADNLProbeResult, error) {
	return s.res, s.err
}

func TestVerifySuccessWithDNSAndHeaderIntegrity(t *testing.T) {
	body := []byte("<!doctype html><h1>TON Site Live</h1>")
	bodySum := sha256.Sum256(body)
	bodyHex := hex.EncodeToString(bodySum[:])
	bagID := strings.Repeat("a1", 32)
	adnlID := strings.Repeat("b2", 32)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/dns/myapp.ton" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(dnsProbeResponse{
				Domain:    "myapp.ton",
				BagID:     bagID,
				ADNLID:    adnlID,
				Transport: "adnl/quic/rldp2",
			})
			return
		}
		if r.Host != "myapp.ton" {
			http.Error(w, "wrong host", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Ton-Bag-Id", bagID)
		w.Header().Set("X-Ton-Adnl-Id", adnlID)
		w.Header().Set("X-Ton-Transport", "adnl/quic/rldp2")
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	rep, err := Run(context.Background(), Options{
		Domain:             "myapp.ton",
		GatewayURL:         srv.URL,
		ExpectedBagID:      bagID,
		ExpectedBodySHA256: bodyHex,
		Timeout:            5 * time.Second,
	})
	if err != nil {
		t.Fatalf("verify failed: %v", err)
	}
	if rep.Mode != "http-gateway" || !rep.OK || rep.HTTPStatus != 200 || rep.ObservedBagID != bagID || rep.BodySHA256 != bodyHex {
		t.Fatalf("unexpected verify report: %+v", rep)
	}
	if len(rep.Stages) != 4 {
		t.Fatalf("expected 4 stages, got %d", len(rep.Stages))
	}
}

func TestVerifyNativeOnChainDNSAndADNLProbe(t *testing.T) {
	bagID := strings.Repeat("aa", 32)
	adnlID := strings.Repeat("bb", 32)

	rep, err := Run(context.Background(), Options{
		Domain:        "site.ton",
		ExpectedBagID: bagID,
		ExpectedADNL:  adnlID,
		CheckADNL:     true,
		NativeResolver: stubNativeResolver{
			res: &dns.ResolvedDomain{
				Domain:         "site.ton",
				SiteRecordType: "adnl",
				SiteADNL:       adnlID,
				StorageBagID:   bagID,
			},
		},
		ADNLProber: stubADNLProber{
			res: &ADNLProbeResult{
				Endpoint:     "203.0.113.10:4433",
				Transport:    "adnl/rldp2",
				Capabilities: 1,
			},
		},
	})
	if err != nil {
		t.Fatalf("native verify failed: %v", err)
	}
	if rep.Mode != "ton-native" || !rep.OK || rep.ObservedBagID != bagID || rep.ObservedADNL != adnlID || rep.ObservedADNLAddr != "203.0.113.10:4433" {
		t.Fatalf("unexpected native report: %+v", rep)
	}
	if len(rep.Stages) != 3 {
		t.Fatalf("expected 3 stages (dns, adnl, integrity), got %d", len(rep.Stages))
	}

	// Mismatched on-chain BagID must fail.
	badRep, err := Run(context.Background(), Options{
		Domain:        "site.ton",
		ExpectedBagID: strings.Repeat("cc", 32),
		NativeResolver: stubNativeResolver{
			res: &dns.ResolvedDomain{
				Domain:       "site.ton",
				StorageBagID: bagID,
			},
		},
	})
	if err == nil || badRep.OK {
		t.Fatalf("expected mismatch error, got rep=%+v", badRep)
	}

	// Failed ADNL reachability probe must fail.
	adnlFailRep, err := Run(context.Background(), Options{
		Domain:    "site.ton",
		CheckADNL: true,
		NativeResolver: stubNativeResolver{
			res: &dns.ResolvedDomain{
				Domain:   "site.ton",
				SiteADNL: adnlID,
			},
		},
		ADNLProber: stubADNLProber{
			err: errors.New("dht timeout"),
		},
	})
	if err == nil || adnlFailRep.OK {
		t.Fatalf("expected adnl probe failure, got rep=%+v", adnlFailRep)
	}
}

func TestVerifyDetectsBagMismatchAndBadHTTPStatus(t *testing.T) {
	bagWant := strings.Repeat("11", 32)
	bagGot := strings.Repeat("22", 32)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/dns/") {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/missing" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("X-Ton-Bag-Id", bagGot)
		_, _ = w.Write([]byte("stale release"))
	}))
	defer srv.Close()

	rep, err := Run(context.Background(), Options{
		Domain:        "myapp.ton",
		GatewayURL:    srv.URL,
		ExpectedBagID: bagWant,
		Timeout:       5 * time.Second,
	})
	if err == nil || rep.OK {
		t.Fatalf("expected bag mismatch failure, got rep=%+v", rep)
	}

	rep404, err := Run(context.Background(), Options{
		Domain:     "myapp.ton",
		GatewayURL: srv.URL,
		Path:       "/missing",
		Timeout:    5 * time.Second,
	})
	if err == nil || rep404.OK || rep404.HTTPStatus != 404 {
		t.Fatalf("expected HTTP 404 failure, got rep=%+v err=%v", rep404, err)
	}
}
