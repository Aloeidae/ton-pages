package pinner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"

	tonaddress "github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-storage-provider/pkg/transport"
)

type MockBagRecord struct {
	BagID      string
	Payload    []byte
	ProofHash  string
	Status     string
	TotalBytes int64
	ExpiresAt  int64
}

// MockProvider is an HTTP pinning gateway test double for offline unit tests.
type MockProvider struct {
	mu                   sync.RWMutex
	ProviderID           string
	Address              string
	Healthy              bool
	PricePerMBDayNanoton uint64
	MaxBagSizeBytes      int64
	AvailableBytes       int64
	UptimePercent        float64
	FailUpload           bool
	TamperBagID          string
	LeaseDuration        time.Duration
	Bags                 map[string]MockBagRecord
	Server               *httptest.Server
}

func NewMockProvider(id string, pricePerMBDay uint64) *MockProvider {
	m := &MockProvider{
		ProviderID:           id,
		Address:              "EQMockProvider" + id,
		Healthy:              true,
		PricePerMBDayNanoton: pricePerMBDay,
		MaxBagSizeBytes:      1024 * 1024 * 1024,
		AvailableBytes:       50 * 1024 * 1024 * 1024,
		UptimePercent:        99.9,
		Bags:                 make(map[string]MockBagRecord),
	}
	m.Server = httptest.NewServer(m)
	return m
}

func (m *MockProvider) URL() string {
	return m.Server.URL
}

func (m *MockProvider) Close() {
	if m.Server != nil {
		m.Server.Close()
	}
}

func (m *MockProvider) SetHealthy(healthy bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Healthy = healthy
}

func (m *MockProvider) SetFailUpload(fail bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.FailUpload = fail
}

func (m *MockProvider) SetBagExpiry(bagID string, expiresAt int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := strings.ToLower(bagID)
	if rec, ok := m.Bags[key]; ok {
		rec.ExpiresAt = expiresAt
		m.Bags[key] = rec
	}
}

func (m *MockProvider) SetBagStatus(bagID, status string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := strings.ToLower(bagID)
	if rec, ok := m.Bags[key]; ok {
		rec.Status = status
		m.Bags[key] = rec
	}
}

func (m *MockProvider) HasBag(bagID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.Bags[strings.ToLower(bagID)]
	return ok
}

func (m *MockProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/info":
		m.handleInfo(w)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/bags":
		m.handlePin(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/bags/"):
		m.handleBagStatus(w, strings.TrimPrefix(r.URL.Path, "/api/v1/bags/"))
	default:
		http.NotFound(w, r)
	}
}

func (m *MockProvider) handleInfo(w http.ResponseWriter) {
	m.mu.RLock()
	healthy := m.Healthy
	info := ProviderInfo{
		ProviderID:           m.ProviderID,
		Address:              m.Address,
		Healthy:              &healthy,
		PricePerMBDayNanoton: m.PricePerMBDayNanoton,
		MaxBagSizeBytes:      m.MaxBagSizeBytes,
		AvailableBytes:       m.AvailableBytes,
		UptimePercent:        m.UptimePercent,
	}
	m.mu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(info)
}

func (m *MockProvider) handlePin(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.Healthy || m.FailUpload {
		http.Error(w, "provider unavailable", http.StatusServiceUnavailable)
		return
	}

	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}

	bagID := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Ton-Bag-Id")))
	if bagID == "" {
		http.Error(w, "missing X-Ton-Bag-Id", http.StatusBadRequest)
		return
	}

	leaseDays := DefaultLeaseDays
	if v := r.Header.Get("X-Ton-Lease-Days"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			leaseDays = parsed
		}
	}
	totalSize := int64(len(raw))
	if v := r.Header.Get("X-Ton-Bag-Size"); v != "" {
		if parsed, err := strconv.ParseInt(v, 10, 64); err == nil && parsed > 0 {
			totalSize = parsed
		}
	}

	var proofHash string
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/octet-stream") {
		sum := sha256.Sum256(raw)
		proofHash = hex.EncodeToString(sum[:])
	}

	expiresAt := time.Now().UTC().Add(time.Duration(leaseDays) * 24 * time.Hour).Unix()
	if m.LeaseDuration > 0 {
		expiresAt = time.Now().UTC().Add(m.LeaseDuration).Unix()
	}

	price := EstimateLeaseCostNanoton(totalSize, leaseDays, m.PricePerMBDayNanoton)
	m.Bags[bagID] = MockBagRecord{
		BagID:      bagID,
		Payload:    raw,
		ProofHash:  proofHash,
		Status:     "active",
		TotalBytes: totalSize,
		ExpiresAt:  expiresAt,
	}

	respBagID := bagID
	if m.TamperBagID != "" {
		respBagID = m.TamperBagID
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(pinAPIResponse{
		BagID:           respBagID,
		ProviderID:      m.ProviderID,
		ContractAddress: m.Address + "-contract",
		Status:          "active",
		ProofHash:       proofHash,
		PriceNanoton:    price,
		ExpiresAt:       expiresAt,
	})
}

func (m *MockProvider) handleBagStatus(w http.ResponseWriter, bagID string) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if !m.Healthy {
		http.Error(w, "provider unhealthy", http.StatusServiceUnavailable)
		return
	}
	rec, ok := m.Bags[strings.ToLower(strings.TrimSpace(bagID))]
	if !ok {
		http.Error(w, "bag not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(BagRemoteStatus{
		BagID:           rec.BagID,
		ProviderID:      m.ProviderID,
		Status:          rec.Status,
		DownloadedBytes: rec.TotalBytes,
		TotalBytes:      rec.TotalBytes,
		Peers:           3,
		ProofHash:       rec.ProofHash,
		ExpiresAt:       rec.ExpiresAt,
	})
}

// MockTONProviderTransport simulates ADNL/RLDP2 TON Storage provider queries offline.
type MockTONProviderTransport struct {
	mu      sync.RWMutex
	Rates   map[string]*transport.StorageRatesResponse
	Storage map[string]*transport.StorageResponse
	Errors  map[string]error
}

func NewMockTONProviderTransport() *MockTONProviderTransport {
	return &MockTONProviderTransport{
		Rates:   make(map[string]*transport.StorageRatesResponse),
		Storage: make(map[string]*transport.StorageResponse),
		Errors:  make(map[string]error),
	}
}

func (m *MockTONProviderTransport) GetStorageRates(_ context.Context, providerKey []byte, _ uint64) (*transport.StorageRatesResponse, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	k := hex.EncodeToString(providerKey)
	if err, ok := m.Errors[k]; ok && err != nil {
		return nil, err
	}
	resp, ok := m.Rates[k]
	if !ok {
		return nil, errors.New("provider not found in mock dht")
	}
	cp := *resp
	return &cp, nil
}

func (m *MockTONProviderTransport) RequestStorageInfo(_ context.Context, providerKey []byte, _ *tonaddress.Address, _ uint64) (*transport.StorageResponse, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	k := hex.EncodeToString(providerKey)
	if err, ok := m.Errors[k]; ok && err != nil {
		return nil, err
	}
	resp, ok := m.Storage[k]
	if !ok {
		return nil, errors.New("contract not found on provider")
	}
	cp := *resp
	return &cp, nil
}

func (m *MockTONProviderTransport) Close() {}
