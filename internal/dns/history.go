package dns

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	HistoryVersion  = "ton-pages-releases-v1"
	HistoryFileName = "releases.json"
)

type Release struct {
	ID           string   `json:"id"`
	Domain       string   `json:"domain"`
	BagID        string   `json:"bag_id"`
	CommitSHA    string   `json:"commit_sha,omitempty"`
	CreatedAt    int64    `json:"created_at"`
	Providers    []string `json:"providers,omitempty"`
	PinCount     int      `json:"pin_count"`
	TotalSize    int64    `json:"total_size"`
	ChunkCount   int64    `json:"chunk_count"`
	Status       string   `json:"status"`
	RollbackFrom string   `json:"rollback_from,omitempty"`
	DNSLink      string   `json:"dns_link,omitempty"`
}

type HistoryStore struct {
	Version  string    `json:"version"`
	NextSeq  int64     `json:"next_seq"`
	Releases []Release `json:"releases"`
}

func NewHistoryStore() *HistoryStore {
	return &HistoryStore{
		Version:  HistoryVersion,
		NextSeq:  1,
		Releases: []Release{},
	}
}

func LoadHistory(path string) (*HistoryStore, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return NewHistoryStore(), nil
		}
		return nil, fmt.Errorf("read releases %q: %w", path, err)
	}
	var st HistoryStore
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("parse releases %q: %w", path, err)
	}
	if st.Version == "" {
		st.Version = HistoryVersion
	}
	if st.NextSeq <= 0 {
		st.NextSeq = int64(len(st.Releases)) + 1
	}
	if st.Releases == nil {
		st.Releases = []Release{}
	}
	return &st, nil
}

func SaveHistory(path string, st *HistoryStore) error {
	if st == nil {
		return errors.New("history store is nil")
	}
	if st.Version == "" {
		st.Version = HistoryVersion
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create history directory: %w", err)
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal releases: %w", err)
	}
	raw = append(raw, '\n')

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return fmt.Errorf("write temp releases: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace releases file: %w", err)
	}
	return nil
}

func (h *HistoryStore) RecordDeploy(rel Release) Release {
	domain := strings.ToLower(strings.TrimSpace(rel.Domain))
	for i := range h.Releases {
		if h.Releases[i].Domain == domain && h.Releases[i].Status == "active" {
			h.Releases[i].Status = "superseded"
		}
	}
	if h.NextSeq <= 0 {
		h.NextSeq = int64(len(h.Releases)) + 1
	}
	rel.ID = fmt.Sprintf("rel-%04d", h.NextSeq)
	h.NextSeq++
	rel.Domain = domain
	rel.BagID = strings.ToLower(strings.TrimSpace(rel.BagID))
	if rel.CreatedAt == 0 {
		rel.CreatedAt = time.Now().UTC().Unix()
	}
	if rel.PinCount == 0 {
		rel.PinCount = len(rel.Providers)
	}
	rel.Status = "active"
	h.Releases = append(h.Releases, rel)
	return rel
}

func (h *HistoryStore) List(domain string, limit int) []Release {
	norm := strings.ToLower(strings.TrimSpace(domain))
	out := make([]Release, 0, len(h.Releases))
	for i := len(h.Releases) - 1; i >= 0; i-- {
		r := h.Releases[i]
		if norm != "" && r.Domain != norm {
			continue
		}
		out = append(out, r)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func (h *HistoryStore) Active(domain string) (*Release, bool) {
	norm := strings.ToLower(strings.TrimSpace(domain))
	for i := len(h.Releases) - 1; i >= 0; i-- {
		if h.Releases[i].Domain == norm && h.Releases[i].Status == "active" {
			r := h.Releases[i]
			return &r, true
		}
	}
	return nil, false
}

func (h *HistoryStore) FindRollbackTarget(domain, target string) (*Release, error) {
	norm := strings.ToLower(strings.TrimSpace(domain))
	active, hasActive := h.Active(norm)
	target = strings.TrimSpace(target)

	if target == "" {
		for i := len(h.Releases) - 1; i >= 0; i-- {
			r := h.Releases[i]
			if r.Domain != norm {
				continue
			}
			if hasActive && r.ID == active.ID {
				continue
			}
			if hasActive && r.BagID == active.BagID {
				continue
			}
			copyRel := r
			return &copyRel, nil
		}
		return nil, fmt.Errorf("no previous release available for rollback on %s", norm)
	}

	targetLower := strings.ToLower(target)
	for i := len(h.Releases) - 1; i >= 0; i-- {
		r := h.Releases[i]
		if r.Domain != norm {
			continue
		}
		if strings.EqualFold(r.ID, target) || r.BagID == targetLower || (len(targetLower) >= 8 && strings.HasPrefix(r.BagID, targetLower)) {
			copyRel := r
			return &copyRel, nil
		}
	}
	return nil, fmt.Errorf("release or bag %q not found in history for %s", target, norm)
}

func (h *HistoryStore) RecordRollback(domain string, target Release, providers []string, dnsLink string, now int64) Release {
	norm := strings.ToLower(strings.TrimSpace(domain))
	var prevID string
	for i := range h.Releases {
		if h.Releases[i].Domain == norm && h.Releases[i].Status == "active" {
			prevID = h.Releases[i].ID
			h.Releases[i].Status = "rolled_back"
		}
	}
	if len(providers) == 0 {
		providers = append([]string(nil), target.Providers...)
	}
	if now == 0 {
		now = time.Now().UTC().Unix()
	}
	rel := Release{
		Domain:       norm,
		BagID:        target.BagID,
		CommitSHA:    target.CommitSHA,
		CreatedAt:    now,
		Providers:    providers,
		PinCount:     len(providers),
		TotalSize:    target.TotalSize,
		ChunkCount:   target.ChunkCount,
		RollbackFrom: prevID,
		DNSLink:      dnsLink,
	}
	return h.RecordDeploy(rel)
}
