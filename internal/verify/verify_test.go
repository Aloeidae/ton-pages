package verify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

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
	if !rep.OK || rep.HTTPStatus != 200 || rep.ObservedBagID != bagID || rep.BodySHA256 != bodyHex {
		t.Fatalf("unexpected verify report: %+v", rep)
	}
	if len(rep.Stages) != 4 {
		t.Fatalf("expected 4 stages, got %d", len(rep.Stages))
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
