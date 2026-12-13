package preview

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/Aloeidae/ton-pages/internal/bag"
)

const DefaultListenAddr = "127.0.0.1:8080"

type Handler struct {
	bagDir    string
	filesRoot string
	manifest  *bag.Manifest
	files     map[string]bag.FileEntry
}

func NewHandler(bagDir string) (*Handler, error) {
	m, resolvedDir, err := bag.LoadManifest(bagDir)
	if err != nil {
		return nil, fmt.Errorf("load bag manifest: %w", err)
	}
	filesRoot := filepath.Join(resolvedDir, bag.FilesDirName)
	fi, err := os.Stat(filesRoot)
	if err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("bag files directory missing at %s", filesRoot)
	}

	files := make(map[string]bag.FileEntry, len(m.Files))
	for _, entry := range m.Files {
		files[strings.TrimPrefix(filepath.ToSlash(entry.Path), "/")] = entry
	}

	return &Handler{
		bagDir:    resolvedDir,
		filesRoot: filesRoot,
		manifest:  m,
		files:     files,
	}, nil
}

func (h *Handler) Manifest() *bag.Manifest {
	return h.manifest
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Ton-Bag-Id", h.manifest.BagID)

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if hasUnsafePath(r.URL) {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	reqPath := r.URL.Path
	if reqPath == "" {
		reqPath = "/"
	}

	// Apply explicit (non-catch-all) redirect and rewrite rules first.
	if rule, target, ok := matchRedirect(h.manifest.Routing.Redirects, reqPath, false); ok {
		h.applyRedirectRule(w, r, rule.Status, target)
		return
	}

	if entry, ok := h.lookupFile(reqPath); ok {
		h.serveEntry(w, r, entry)
		return
	}

	// Apply catch-all redirect rules (/*) when no static file matched.
	if rule, target, ok := matchRedirect(h.manifest.Routing.Redirects, reqPath, true); ok {
		h.applyRedirectRule(w, r, rule.Status, target)
		return
	}

	if h.manifest.Routing.SPA {
		fallback := strings.TrimPrefix(h.manifest.Routing.Fallback, "/")
		if fallback == "" {
			fallback = "index.html"
		}
		if entry, ok := h.files[fallback]; ok {
			h.serveEntry(w, r, entry)
			return
		}
	}

	http.NotFound(w, r)
}

func (h *Handler) applyRedirectRule(w http.ResponseWriter, r *http.Request, status int, target string) {
	if status >= 300 && status < 400 {
		http.Redirect(w, r, target, status)
		return
	}
	if status == http.StatusOK {
		if hasUnsafeRawPath(target) {
			http.Error(w, "invalid rewrite target", http.StatusBadRequest)
			return
		}
		if entry, ok := h.lookupFile(target); ok {
			h.serveEntry(w, r, entry)
			return
		}
		http.NotFound(w, r)
		return
	}
	http.Error(w, http.StatusText(status), status)
}

func (h *Handler) lookupFile(reqPath string) (bag.FileEntry, bool) {
	clean := strings.TrimPrefix(path.Clean("/"+reqPath), "/")
	if clean == "" {
		entry, ok := h.files["index.html"]
		return entry, ok
	}
	if entry, ok := h.files[clean]; ok {
		return entry, true
	}
	if entry, ok := h.files[clean+"/index.html"]; ok {
		return entry, true
	}
	return bag.FileEntry{}, false
}

func (h *Handler) serveEntry(w http.ResponseWriter, r *http.Request, entry bag.FileEntry) {
	fullPath, err := safeJoin(h.filesRoot, entry.Path)
	if err != nil {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	f, err := os.Open(fullPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		http.NotFound(w, r)
		return
	}

	mimeType := strings.TrimSpace(entry.MIMEType)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", mimeType)
	http.ServeContent(w, r, filepath.Base(entry.Path), fi.ModTime(), f)
}

func ListenAndServe(ctx context.Context, bagDir, listenAddr string, onReady func(addr string, m *bag.Manifest)) error {
	if strings.TrimSpace(listenAddr) == "" {
		listenAddr = DefaultListenAddr
	}
	handler, err := NewHandler(bagDir)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", listenAddr, err)
	}
	defer ln.Close()

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	if onReady != nil {
		onReady(ln.Addr().String(), handler.Manifest())
	}

	err = srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func matchRedirect(rules []bag.RedirectRule, reqPath string, catchAllOnly bool) (bag.RedirectRule, string, bool) {
	for _, rule := range rules {
		isCatchAll := rule.From == "/*"
		if isCatchAll != catchAllOnly {
			continue
		}
		if rule.From == reqPath {
			return rule, rule.To, true
		}
		if strings.HasSuffix(rule.From, "/*") {
			prefix := strings.TrimSuffix(rule.From, "*")
			if strings.HasPrefix(reqPath, prefix) {
				splat := strings.TrimPrefix(reqPath, prefix)
				target := strings.ReplaceAll(rule.To, ":splat", splat)
				return rule, target, true
			}
		}
	}
	return bag.RedirectRule{}, "", false
}

func hasUnsafePath(u *url.URL) bool {
	if u == nil {
		return true
	}
	if hasUnsafeRawPath(u.Path) {
		return true
	}
	if u.RawPath != "" && hasUnsafeRawPath(u.RawPath) {
		return true
	}
	return false
}

func hasUnsafeRawPath(raw string) bool {
	if strings.ContainsRune(raw, 0) || strings.Contains(raw, "\\") {
		return true
	}
	lower := strings.ToLower(raw)
	if strings.Contains(lower, "%2e") || strings.Contains(lower, "%5c") || strings.Contains(lower, "%00") {
		return true
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func safeJoin(root, rel string) (string, error) {
	if strings.ContainsRune(rel, 0) {
		return "", fmt.Errorf("path contains null byte: %q", rel)
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if filepath.VolumeName(clean) != "" || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("path escapes root: %q", rel)
	}
	joined := filepath.Join(root, clean)
	relCheck, err := filepath.Rel(root, joined)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("path escapes root: %q", rel)
	}
	return joined, nil
}
