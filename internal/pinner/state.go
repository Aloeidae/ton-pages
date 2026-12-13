package pinner

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	StateVersion = "ton-pages-state-v1"

	ModeTONProvider  = "ton-storage-provider"
	ModeHTTPGateway  = "http-gateway"
)

type ProviderLease struct {
	Mode                string `json:"mode,omitempty"`
	ProviderURL         string `json:"provider_url"`
	ProviderID          string `json:"provider_id"`
	ContractAddress     string `json:"contract_address,omitempty"`
	OwnerAddress        string `json:"owner_address,omitempty"`
	Status              string `json:"status"`
	PriceNanoton        uint64 `json:"price_nanoton"`
	RatePerMBDayNanoton uint64 `json:"rate_per_mb_day_nanoton,omitempty"`
	MaxSpan             uint32 `json:"max_span,omitempty"`
	ProofHash           string `json:"proof_hash,omitempty"`
	PinnedAt            int64  `json:"pinned_at"`
	ExpiresAt           int64  `json:"expires_at"`
}

type BagState struct {
	BagID      string          `json:"bag_id"`
	Domain     string          `json:"domain,omitempty"`
	RootHash   string          `json:"root_hash,omitempty"`
	PieceSize  int64           `json:"piece_size,omitempty"`
	TotalSize  int64           `json:"total_size"`
	ChunkCount int64           `json:"chunk_count"`
	UpdatedAt  int64           `json:"updated_at"`
	Leases     []ProviderLease `json:"leases"`
}

type State struct {
	Version   string              `json:"version"`
	UpdatedAt int64               `json:"updated_at"`
	Bags      map[string]BagState `json:"bags"`
}

func NewState() *State {
	return &State{
		Version: StateVersion,
		Bags:    make(map[string]BagState),
	}
}

func LoadState(path string) (*State, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return NewState(), nil
		}
		return nil, fmt.Errorf("read state %q: %w", path, err)
	}
	var st State
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("parse state %q: %w", path, err)
	}
	if st.Version == "" {
		st.Version = StateVersion
	}
	if st.Bags == nil {
		st.Bags = make(map[string]BagState)
	}
	return &st, nil
}

func SaveState(path string, st *State) error {
	if st == nil {
		return errors.New("state is nil")
	}
	if st.Version == "" {
		st.Version = StateVersion
	}
	if st.Bags == nil {
		st.Bags = make(map[string]BagState)
	}
	st.UpdatedAt = time.Now().UTC().Unix()

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}

	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	raw = append(raw, '\n')

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return fmt.Errorf("write temp state: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace state file: %w", err)
	}
	return nil
}

func (s *State) UpsertBag(bagID, domain string, totalSize, chunkCount int64, leases []ProviderLease, now int64) {
	s.UpsertBagMeta(bagID, domain, "", 0, totalSize, chunkCount, leases, now)
}

func (s *State) UpsertBagMeta(bagID, domain, rootHash string, pieceSize, totalSize, chunkCount int64, leases []ProviderLease, now int64) {
	if s.Bags == nil {
		s.Bags = make(map[string]BagState)
	}
	key := strings.ToLower(strings.TrimSpace(bagID))
	existing := s.Bags[key]

	byURL := make(map[string]ProviderLease, len(existing.Leases)+len(leases))
	for _, l := range existing.Leases {
		byURL[normalizeURL(l.ProviderURL)] = l
	}
	for _, l := range leases {
		l.ProviderURL = normalizeURL(l.ProviderURL)
		byURL[l.ProviderURL] = l
	}

	merged := make([]ProviderLease, 0, len(byURL))
	for _, l := range byURL {
		merged = append(merged, l)
	}
	sort.Slice(merged, func(i, j int) bool {
		return merged[i].ProviderURL < merged[j].ProviderURL
	})

	if domain == "" {
		domain = existing.Domain
	}
	if rootHash == "" {
		rootHash = existing.RootHash
	}
	if pieceSize == 0 {
		pieceSize = existing.PieceSize
	}
	if totalSize == 0 {
		totalSize = existing.TotalSize
	}
	if chunkCount == 0 {
		chunkCount = existing.ChunkCount
	}

	s.Bags[key] = BagState{
		BagID:      key,
		Domain:     domain,
		RootHash:   rootHash,
		PieceSize:  pieceSize,
		TotalSize:  totalSize,
		ChunkCount: chunkCount,
		UpdatedAt:  now,
		Leases:     merged,
	}
	s.UpdatedAt = now
}
