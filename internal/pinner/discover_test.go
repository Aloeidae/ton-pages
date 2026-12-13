package pinner

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/xssnick/tonutils-storage-provider/pkg/transport"
)

func TestDiscoverProvidersFiltersSortsAndFormatsCSV(t *testing.T) {
	keyHighRating := strings.Repeat("aa", 32)
	keyTieHigherUptime := strings.Repeat("bb", 32)
	keyTieLowerUptime := strings.Repeat("cc", 32)
	keyOffline := strings.Repeat("dd", 32)
	keyLowUptime := strings.Repeat("ee", 32)
	keyLowFree := strings.Repeat("ff", 32)

	var seenMethod string
	var seenLimit int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMethod = r.Method
		var req struct {
			Limit int `json:"limit"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		seenLimit = req.Limit
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"providers": []map[string]any{
				{
					"status":             1,
					"pubkey":             keyOffline,
					"address":            "EQOffline",
					"uptime":             100.0,
					"rating":             99.0,
					"price":              1000,
					"max_bag_size_bytes": 1000000,
				},
				{
					"status":  0,
					"pubkey":  keyLowUptime,
					"address": "EQLowUptime",
					"uptime":  91.5,
					"rating":  50.0,
					"price":   1000,
				},
				{
					"status":  0,
					"pubkey":  keyTieLowerUptime,
					"address": "EQTieLower",
					"uptime":  96.0,
					"rating":  30.0,
					"price":   2000,
					"location": map[string]string{
						"country_iso": "DE",
						"city":        "Berlin",
					},
					"telemetry": map[string]float64{
						"total_provider_space": 1000,
						"used_provider_space":  100,
					},
				},
				{
					"status":  0,
					"pubkey":  keyHighRating,
					"address": "EQHighRating",
					"uptime":  99.5,
					"rating":  35.5,
					"price":   3000,
					"location": map[string]string{
						"country_iso": "ES",
						"city":        "Malaga",
					},
					"telemetry": map[string]float64{
						"total_provider_space": 5000,
						"used_provider_space":  500,
					},
				},
				{
					"status":  0,
					"pubkey":  keyHighRating,
					"address": "EQHighRatingDup",
					"uptime":  99.5,
					"rating":  35.5,
					"price":   3000,
				},
				{
					"status":  0,
					"pubkey":  keyTieHigherUptime,
					"address": "EQTieHigher",
					"uptime":  100.0,
					"rating":  30.0,
					"price":   4000,
					"location": map[string]string{
						"country_iso": "GB",
						"city":        "London",
					},
					"telemetry": map[string]float64{
						"total_provider_space": 2000,
						"used_provider_space":  200,
					},
				},
				{
					"status":  0,
					"pubkey":  keyLowFree,
					"address": "EQLowFree",
					"uptime":  100.0,
					"rating":  40.0,
					"price":   1000,
					"telemetry": map[string]float64{
						"total_provider_space": 100,
						"used_provider_space":  95,
					},
				},
				{
					"status": 0,
					"pubkey": "not-hex",
					"uptime": 100.0,
					"rating": 99.0,
				},
			},
		})
	}))
	defer srv.Close()

	got, err := DiscoverProviders(context.Background(), DiscoverOptions{
		RegistryURL: srv.URL,
		Limit:       10,
		MinUptime:   95,
		MinFreeGB:   50,
		Timeout:     5 * time.Second,
	})
	if err != nil {
		t.Fatalf("DiscoverProviders: %v", err)
	}
	if seenMethod != http.MethodPost {
		t.Fatalf("expected POST, got %s", seenMethod)
	}
	if seenLimit < 10 {
		t.Fatalf("expected fetch limit >= 10, got %d", seenLimit)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 filtered providers, got %d: %+v", len(got), got)
	}
	if got[0].PubKey != keyHighRating || got[1].PubKey != keyTieHigherUptime || got[2].PubKey != keyTieLowerUptime {
		t.Fatalf("unexpected ranking order: %s, %s, %s", got[0].PubKey, got[1].PubKey, got[2].PubKey)
	}
	if got[0].FreeSpaceGB != 4500 {
		t.Fatalf("expected 4500 free GB, got %v", got[0].FreeSpaceGB)
	}
	if got[0].LocationLabel() != "ES/Malaga" {
		t.Fatalf("unexpected location label: %s", got[0].LocationLabel())
	}

	wantCSV := "ton://" + keyHighRating + ",ton://" + keyTieHigherUptime + ",ton://" + keyTieLowerUptime
	if csv := FormatProvidersCSV(got); csv != wantCSV {
		t.Fatalf("unexpected CSV output:\ngot:  %s\nwant: %s", csv, wantCSV)
	}

	limited, err := DiscoverProviders(context.Background(), DiscoverOptions{
		RegistryURL: srv.URL,
		Limit:       2,
		MinUptime:   95,
		MinFreeGB:   50,
	})
	if err != nil {
		t.Fatalf("DiscoverProviders limit=2: %v", err)
	}
	if len(limited) != 2 || limited[0].PubKey != keyHighRating || limited[1].PubKey != keyTieHigherUptime {
		t.Fatalf("unexpected limited result: %+v", limited)
	}
}

func TestParseTONProviderKeyAcceptsTonURIAndPins(t *testing.T) {
	keyHex := strings.Repeat("12", 32)
	cases := []string{
		keyHex,
		"ton://" + keyHex,
		"provider:" + keyHex,
		"provider://" + keyHex,
		"ton-provider:" + keyHex,
		"ton-provider://" + keyHex,
		"TON://" + strings.ToUpper(keyHex),
	}
	for _, spec := range cases {
		raw, norm, ok := ParseTONProviderKey(spec)
		if !ok || len(raw) != 32 || norm != keyHex {
			t.Fatalf("ParseTONProviderKey(%q) failed: ok=%v len=%d norm=%q", spec, ok, len(raw), norm)
		}
	}

	m, bagDir := buildTestBag(t)
	mockTr := NewMockTONProviderTransport()
	mockTr.Rates[keyHex] = &transport.StorageRatesResponse{
		Available:        true,
		RatePerMBDay:     big.NewInt(1_000_000).Bytes(),
		MinBounty:        big.NewInt(500_000).Bytes(),
		SpaceAvailableMB: 1024,
		MinSpan:          3600,
		MaxSpan:          86400,
	}

	client := NewClient(5 * time.Second)
	client.TONTransport = mockTr
	res, err := client.Pin(context.Background(), PinOptions{
		BagID:        m.BagID,
		BagDir:       bagDir,
		RootHash:     m.RootHash,
		PieceSize:    m.ChunkSize,
		TotalSize:    m.TotalSize,
		Providers:    []string{"ton://" + keyHex},
		Replicas:     1,
		LeaseDays:    30,
		OwnerAddress: "EQCD39VS5jcptHL8vMjEXrzGaRcCVYto7HUn4bpAOg8xqB2N",
	})
	if err != nil {
		t.Fatalf("Pin with ton:// URI failed: %v", err)
	}
	if res.StorageContract == nil || len(res.Leases) != 1 {
		t.Fatalf("expected 1 lease and storage contract, got %+v", res)
	}
}

func TestAutoHelpers(t *testing.T) {
	if got := AutoCandidateCount(1); got != 6 {
		t.Fatalf("AutoCandidateCount(1) = %d, want 6", got)
	}
	if got := AutoCandidateCount(2); got != 6 {
		t.Fatalf("AutoCandidateCount(2) = %d, want 6", got)
	}
	if got := AutoCandidateCount(3); got != 9 {
		t.Fatalf("AutoCandidateCount(3) = %d, want 9", got)
	}
	if !IsAutoProvidersSpec("auto") || !IsAutoProvidersSpec(" AUTO ") {
		t.Fatalf("expected IsAutoProvidersSpec to detect auto")
	}
	if IsAutoProvidersSpec("") || IsAutoProvidersSpec("https://p1.example") {
		t.Fatalf("unexpected IsAutoProvidersSpec match")
	}
}
