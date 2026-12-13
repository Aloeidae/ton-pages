package pinner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

const (
	DefaultProviderRegistryURL = "https://mytonprovider.org/api/v1/providers/search"
	DefaultDiscoverLimit       = 10
	DefaultDiscoverMinUptime   = 95.0
	DefaultDiscoverTimeout     = 10 * time.Second
)

type DiscoverOptions struct {
	RegistryURL string
	Limit       int
	MinUptime   float64
	MinFreeGB   float64
	Timeout     time.Duration
	HTTPClient  *http.Client
}

type ProviderLocation struct {
	Country    string `json:"country,omitempty"`
	CountryISO string `json:"country_iso,omitempty"`
	City       string `json:"city,omitempty"`
	TimeZone   string `json:"time_zone,omitempty"`
}

type DiscoveredProvider struct {
	URI             string            `json:"uri"`
	PubKey          string            `json:"pubkey"`
	Address         string            `json:"address,omitempty"`
	Status          int               `json:"status"`
	Uptime          float64           `json:"uptime"`
	Rating          float64           `json:"rating"`
	PriceNanoton    uint64            `json:"price_nanoton"`
	MinSpanSec      int64             `json:"min_span_sec,omitempty"`
	MaxSpanSec      int64             `json:"max_span_sec,omitempty"`
	MaxBagSizeBytes int64             `json:"max_bag_size_bytes,omitempty"`
	Location        *ProviderLocation `json:"location,omitempty"`
	TotalSpaceGB    float64           `json:"total_space_gb,omitempty"`
	UsedSpaceGB     float64           `json:"used_space_gb,omitempty"`
	FreeSpaceGB     float64           `json:"free_space_gb,omitempty"`
}

func (p DiscoveredProvider) LocationLabel() string {
	if p.Location == nil {
		return "-"
	}
	iso := strings.TrimSpace(p.Location.CountryISO)
	city := strings.TrimSpace(p.Location.City)
	country := strings.TrimSpace(p.Location.Country)
	switch {
	case iso != "" && city != "":
		return iso + "/" + city
	case iso != "":
		return iso
	case country != "" && city != "":
		return country + "/" + city
	case country != "":
		return country
	case city != "":
		return city
	default:
		return "-"
	}
}

type registrySearchRequest struct {
	Limit int `json:"limit"`
}

type registrySearchResponse struct {
	Providers []registryProvider `json:"providers"`
}

type registryProvider struct {
	Status          int               `json:"status"`
	PubKey          string            `json:"pubkey"`
	Address         string            `json:"address"`
	Uptime          float64           `json:"uptime"`
	Rating          float64           `json:"rating"`
	Price           uint64            `json:"price"`
	MinSpan         int64             `json:"min_span"`
	MaxSpan         int64             `json:"max_span"`
	MaxBagSizeBytes int64             `json:"max_bag_size_bytes"`
	Location        *ProviderLocation `json:"location"`
	Telemetry       *struct {
		TotalProviderSpace float64 `json:"total_provider_space"`
		UsedProviderSpace  float64 `json:"used_provider_space"`
	} `json:"telemetry"`
}

// DiscoverProviders queries a TON Storage provider registry, keeps online providers
// meeting uptime/free-space thresholds, and ranks them by rating then uptime.
func DiscoverProviders(ctx context.Context, opts DiscoverOptions) ([]DiscoveredProvider, error) {
	registryURL := strings.TrimSpace(opts.RegistryURL)
	if registryURL == "" {
		registryURL = DefaultProviderRegistryURL
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = DefaultDiscoverLimit
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultDiscoverTimeout
	}
	minUptime := opts.MinUptime
	if minUptime < 0 {
		minUptime = 0
	}

	// Over-fetch so filtering out offline or low-uptime nodes still fills the requested limit.
	fetchLimit := limit * 3
	if fetchLimit < 30 {
		fetchLimit = 30
	}
	if limit <= 100 && fetchLimit > 100 {
		fetchLimit = 100
	}
	if limit > fetchLimit {
		fetchLimit = limit
	}

	payload, err := json.Marshal(registrySearchRequest{Limit: fetchLimit})
	if err != nil {
		return nil, fmt.Errorf("marshal provider search request: %w", err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, registryURL, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build provider search request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("query provider registry %s: %w", registryURL, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read provider registry response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("provider registry returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed registrySearchResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode provider registry response: %w", err)
	}

	seen := make(map[string]struct{}, len(parsed.Providers))
	out := make([]DiscoveredProvider, 0, len(parsed.Providers))
	for _, raw := range parsed.Providers {
		if raw.Status != 0 {
			continue
		}
		_, keyHex, ok := ParseTONProviderKey(raw.PubKey)
		if !ok {
			continue
		}
		if _, dup := seen[keyHex]; dup {
			continue
		}
		if raw.Uptime < minUptime {
			continue
		}

		var totalGB, usedGB, freeGB float64
		if raw.Telemetry != nil && raw.Telemetry.TotalProviderSpace > 0 {
			totalGB = raw.Telemetry.TotalProviderSpace
			usedGB = raw.Telemetry.UsedProviderSpace
			freeGB = totalGB - usedGB
			if freeGB < 0 {
				freeGB = 0
			}
		}
		if opts.MinFreeGB > 0 && freeGB < opts.MinFreeGB {
			continue
		}

		seen[keyHex] = struct{}{}
		out = append(out, DiscoveredProvider{
			URI:             "ton://" + keyHex,
			PubKey:          keyHex,
			Address:         strings.TrimSpace(raw.Address),
			Status:          raw.Status,
			Uptime:          raw.Uptime,
			Rating:          raw.Rating,
			PriceNanoton:    raw.Price,
			MinSpanSec:      raw.MinSpan,
			MaxSpanSec:      raw.MaxSpan,
			MaxBagSizeBytes: raw.MaxBagSizeBytes,
			Location:        raw.Location,
			TotalSpaceGB:    totalGB,
			UsedSpaceGB:     usedGB,
			FreeSpaceGB:     freeGB,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Rating != out[j].Rating {
			return out[i].Rating > out[j].Rating
		}
		if out[i].Uptime != out[j].Uptime {
			return out[i].Uptime > out[j].Uptime
		}
		if out[i].PriceNanoton != out[j].PriceNanoton {
			return out[i].PriceNanoton < out[j].PriceNanoton
		}
		return out[i].PubKey < out[j].PubKey
	})

	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func FormatProvidersCSV(providers []DiscoveredProvider) string {
	uris := ProviderURIs(providers)
	return strings.Join(uris, ",")
}

func ProviderURIs(providers []DiscoveredProvider) []string {
	uris := make([]string, 0, len(providers))
	for _, p := range providers {
		if strings.TrimSpace(p.URI) != "" {
			uris = append(uris, p.URI)
		}
	}
	return uris
}

func AutoCandidateCount(replicas int) int {
	if replicas <= 0 {
		replicas = DefaultReplicas
	}
	n := replicas * 3
	if n < 6 {
		return 6
	}
	return n
}

func IsAutoProvidersSpec(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	for _, part := range strings.Split(trimmed, ",") {
		if strings.EqualFold(strings.TrimSpace(part), "auto") {
			return true
		}
	}
	return false
}

var ErrNoDiscoveredProviders = errors.New("no eligible TON Storage providers found in registry")
