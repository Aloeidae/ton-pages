package audit

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRunCleanTonnetSitePasses(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"index.html": `<!doctype html>
<html>
<head>
  <link rel="stylesheet" href="./styles.css" />
</head>
<body>
  <img src="./logo.svg" alt="logo" />
  <a href="https://github.com/Aloeidae/ton-pages">GitHub</a>
  <a href="./about.html">About</a>
  <script src="./app.js"></script>
</body>
</html>`,
		"about.html": `<!doctype html><h1>About</h1>`,
		"styles.css": `body { background: #fff; }`,
		"logo.svg":   `<svg xmlns="http://www.w3.org/2000/svg"></svg>`,
		"app.js":     `console.log("ok");`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	rep, err := Run(dir)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !rep.OK || rep.Errors != 0 || rep.Warnings != 0 {
		t.Fatalf("expected clean audit, got %+v", rep)
	}
}

func TestRunCatchesExternalAssetsBrokenLinksAndDotfiles(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"index.html": `<!doctype html>
<html>
<head>
  <link rel="stylesheet" href="https://fonts.googleapis.com/css2?family=Inter" />
  <script src="//cdn.jsdelivr.net/npm/pkg/index.js"></script>
</head>
<body>
  <img src="./missing.png" />
  <a href="./does-not-exist.html">Dead</a>
  <style>body { background: url("https://example.com/bg.jpg"); }</style>
</body>
</html>`,
		"app.js":     `fetch("https://api.example.com/data");`,
		"bundle.map": `{"version":3}`,
		".env":       `SECRET=1`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	rep, err := Run(dir)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.OK {
		t.Fatalf("expected audit failure, got %+v", rep)
	}

	codes := make(map[string]int)
	for _, f := range rep.Findings {
		codes[f.Code]++
	}
	for _, want := range []string{"external_asset", "broken_asset", "broken_link", "external_url_js", "source_map", "sensitive_dotfile"} {
		if codes[want] == 0 {
			t.Fatalf("expected finding code %q, got %+v", want, rep.Findings)
		}
	}
}

func TestRunCatchesMissingIndex(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "about.html"), []byte("<h1>Hi</h1>"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	rep, err := Run(dir)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.OK || rep.Errors != 1 || rep.Findings[0].Code != "missing_index" {
		t.Fatalf("expected missing_index error, got %+v", rep)
	}
}
