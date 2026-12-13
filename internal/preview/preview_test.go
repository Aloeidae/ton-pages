package preview

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aloeidae/ton-pages/internal/bag"
)

func buildTestSiteBag(t *testing.T, spa bool, redirects string) (string, *bag.Manifest) {
	t.Helper()
	siteDir := t.TempDir()
	bagDir := filepath.Join(t.TempDir(), "bag")

	files := map[string]string{
		"index.html":        "<!doctype html><h1>Home SPA</h1>",
		"assets/app.js":     "console.log('ton-pages');",
		"docs/index.html":   "<h1>Docs Index</h1>",
		"about/page.html":   "<h1>About Rewritten</h1>",
		"articles/v1.html":  "<h1>Article V1</h1>",
	}
	if redirects != "" {
		files["_redirects"] = redirects
	}
	for rel, content := range files {
		full := filepath.Join(siteDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	m, err := bag.Pack(bag.PackOptions{
		SourceDir: siteDir,
		OutDir:    bagDir,
		SPA:       spa,
	})
	if err != nil {
		t.Fatalf("pack site: %v", err)
	}
	return bagDir, m
}

func TestPreviewStaticRedirectsSPAAndTraversal(t *testing.T) {
	redirects := strings.Join([]string{
		"/old-home / 301",
		"/blog/* /articles/:splat 302",
		"/company /about/page.html 200",
	}, "\n")
	bagDir, m := buildTestSiteBag(t, true, redirects)

	h, err := NewHandler(bagDir)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	noFollow := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Root index.html and X-Ton-Bag-Id header.
	resp, err := noFollow.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Home SPA") {
		t.Fatalf("GET / unexpected status=%d body=%q", resp.StatusCode, string(body))
	}
	if got := resp.Header.Get("X-Ton-Bag-Id"); got != m.BagID {
		t.Fatalf("X-Ton-Bag-Id = %q, want %q", got, m.BagID)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("unexpected Content-Type for /: %q", ct)
	}

	// Static JS asset MIME type from manifest.json.
	resp, err = noFollow.Get(srv.URL + "/assets/app.js")
	if err != nil {
		t.Fatalf("GET /assets/app.js: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "ton-pages") {
		t.Fatalf("GET /assets/app.js unexpected status=%d body=%q", resp.StatusCode, string(body))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Fatalf("unexpected Content-Type for js: %q", ct)
	}

	// Directory index resolution (/docs -> docs/index.html).
	resp, err = noFollow.Get(srv.URL + "/docs")
	if err != nil {
		t.Fatalf("GET /docs: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Docs Index") {
		t.Fatalf("GET /docs unexpected status=%d body=%q", resp.StatusCode, string(body))
	}

	// 301 redirect from _redirects.
	resp, err = noFollow.Get(srv.URL + "/old-home")
	if err != nil {
		t.Fatalf("GET /old-home: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "/" {
		t.Fatalf("GET /old-home status=%d location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp.Header.Get("X-Ton-Bag-Id") != m.BagID {
		t.Fatalf("missing X-Ton-Bag-Id on redirect")
	}

	// 302 wildcard :splat redirect from _redirects.
	resp, err = noFollow.Get(srv.URL + "/blog/v1.html")
	if err != nil {
		t.Fatalf("GET /blog/v1.html: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/articles/v1.html" {
		t.Fatalf("GET /blog/v1.html status=%d location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// 200 internal rewrite from _redirects.
	resp, err = noFollow.Get(srv.URL + "/company")
	if err != nil {
		t.Fatalf("GET /company: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "About Rewritten") {
		t.Fatalf("GET /company rewrite status=%d body=%q", resp.StatusCode, string(body))
	}

	// SPA fallback for unknown client-side route.
	resp, err = noFollow.Get(srv.URL + "/dashboard/settings")
	if err != nil {
		t.Fatalf("GET /dashboard/settings: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Home SPA") {
		t.Fatalf("SPA fallback status=%d body=%q", resp.StatusCode, string(body))
	}

	// Path traversal rejection (raw .. and percent-encoded %2e%2e).
	for _, badPath := range []string{"/../manifest.json", "/assets/../../manifest.json", "/%2e%2e/manifest.json", "/%2e%2e%2fmanifest.json", `/..\manifest.json`} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://preview.local/", nil)
		req.URL.Path = badPath
		req.URL.RawPath = badPath
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("path %q expected 400 Bad Request, got %d", badPath, rec.Code)
		}
		if rec.Header().Get("X-Ton-Bag-Id") != m.BagID {
			t.Fatalf("path %q missing X-Ton-Bag-Id header", badPath)
		}
	}
}

func TestPreviewNonSPAReturns404AndListenAndServeShutsDown(t *testing.T) {
	bagDir, m := buildTestSiteBag(t, false, "")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	addrCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- ListenAndServe(ctx, bagDir, "127.0.0.1:0", func(addr string, _ *bag.Manifest) {
			addrCh <- addr
		})
	}()

	var addr string
	select {
	case addr = <-addrCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("preview server did not start in time")
	}

	resp, err := http.Get("http://" + addr + "/missing-route")
	if err != nil {
		t.Fatalf("GET /missing-route: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("non-SPA missing route expected 404, got %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Ton-Bag-Id") != m.BagID {
		t.Fatalf("missing X-Ton-Bag-Id on 404")
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ListenAndServe returned error on shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("preview server did not shut down in time")
	}
}
