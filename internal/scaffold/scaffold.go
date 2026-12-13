package scaffold

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	TemplateMinimal = "minimal"
	TemplateLanding = "landing"
	TemplateSPA     = "spa"
)

type Options struct {
	Dir      string
	Template string
	Force    bool
}

type Result struct {
	Dir      string   `json:"dir"`
	Template string   `json:"template"`
	Files    []string `json:"files"`
}

func ValidTemplates() []string {
	return []string{TemplateMinimal, TemplateLanding, TemplateSPA}
}

func Init(opts Options) (*Result, error) {
	dir := strings.TrimSpace(opts.Dir)
	if dir == "" {
		dir = "."
	}
	tmpl := strings.ToLower(strings.TrimSpace(opts.Template))
	if tmpl == "" {
		tmpl = TemplateMinimal
	}

	files, err := templateFiles(tmpl)
	if err != nil {
		return nil, err
	}

	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve directory: %w", err)
	}
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		return nil, fmt.Errorf("create directory: %w", err)
	}

	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)

	if !opts.Force {
		for _, name := range names {
			target := filepath.Join(absDir, filepath.FromSlash(name))
			if _, statErr := os.Stat(target); statErr == nil {
				return nil, fmt.Errorf("file %q already exists (pass --force to overwrite)", name)
			}
		}
	}

	for _, name := range names {
		target := filepath.Join(absDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, fmt.Errorf("create parent dir for %q: %w", name, err)
		}
		if err := os.WriteFile(target, []byte(files[name]), 0o644); err != nil {
			return nil, fmt.Errorf("write %q: %w", name, err)
		}
	}

	return &Result{
		Dir:      absDir,
		Template: tmpl,
		Files:    names,
	}, nil
}

func templateFiles(tmpl string) (map[string]string, error) {
	switch tmpl {
	case TemplateMinimal:
		return map[string]string{
			"index.html":  minimalIndexHTML,
			"styles.css":  minimalStylesCSS,
			"favicon.svg": sharedFaviconSVG,
			"_redirects":  "# Add redirect rules as: /from /to 302\n",
		}, nil
	case TemplateLanding:
		return map[string]string{
			"index.html":  landingIndexHTML,
			"styles.css":  landingStylesCSS,
			"app.js":      landingAppJS,
			"favicon.svg": sharedFaviconSVG,
			"_redirects":  "/docs /#features 302\n",
		}, nil
	case TemplateSPA:
		return map[string]string{
			"index.html":  spaIndexHTML,
			"styles.css":  spaStylesCSS,
			"app.js":      spaAppJS,
			"favicon.svg": sharedFaviconSVG,
			"_redirects":  "/* /index.html 200\n",
		}, nil
	default:
		return nil, fmt.Errorf("unknown template %q (expected minimal, landing, or spa)", tmpl)
	}
}

const sharedFaviconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64" width="64" height="64">
  <rect width="64" height="64" rx="14" fill="#1D56B3"/>
  <path d="M20 20h24L32 48 20 20z" fill="none" stroke="#FFFFFF" stroke-width="5" stroke-linejoin="round"/>
</svg>
`

const minimalIndexHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <title>My .ton Site</title>
  <link rel="icon" type="image/svg+xml" href="./favicon.svg" />
  <link rel="stylesheet" href="./styles.css" />
</head>
<body>
  <main class="wrap">
    <img class="logo" src="./favicon.svg" alt="Site icon" width="44" height="44" />
    <h1>Hello from TON Storage</h1>
    <p>This static site has zero external dependencies and runs natively in Tonnet-Browser and Tonutils-Proxy.</p>
    <pre><code>ton-pages publish . mysite.ton</code></pre>
  </main>
</body>
</html>
`

const minimalStylesCSS = `:root {
  --bg: #F7F6F2;
  --surface: #FFFFFF;
  --ink: #16181D;
  --muted: #555B66;
  --border: #E2E0D8;
  --accent: #1D56B3;
}
@media (prefers-color-scheme: dark) {
  :root {
    --bg: #111318;
    --surface: #1A1D24;
    --ink: #F2F4F8;
    --muted: #A3ABB8;
    --border: #2B303B;
  }
}
* { box-sizing: border-box; }
body {
  margin: 0;
  min-height: 100vh;
  display: grid;
  place-items: center;
  padding: 24px;
  background: var(--bg);
  color: var(--ink);
  font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Helvetica, Arial, sans-serif;
  line-height: 1.6;
}
.wrap {
  max-width: 560px;
  width: 100%;
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: 16px;
  padding: 32px;
}
.logo { display: block; margin-bottom: 16px; }
h1 { margin: 0 0 10px; font-size: 28px; letter-spacing: -0.02em; }
p { margin: 0 0 18px; color: var(--muted); }
pre {
  margin: 0;
  padding: 12px 14px;
  border-radius: 10px;
  background: var(--bg);
  border: 1px solid var(--border);
  overflow-x: auto;
  font-family: ui-monospace, "SFMono-Regular", Menlo, Consolas, monospace;
  font-size: 13px;
}
`

const landingIndexHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <title>TON Site Landing</title>
  <link rel="icon" type="image/svg+xml" href="./favicon.svg" />
  <link rel="stylesheet" href="./styles.css" />
</head>
<body>
  <header class="topbar">
    <div class="inner">
      <a class="brand" href="#top">
        <img src="./favicon.svg" alt="" width="26" height="26" />
        <span>mysite.ton</span>
      </a>
      <nav class="nav">
        <a href="#features">Features</a>
        <a href="#deploy">Deploy</a>
        <button class="theme-btn" id="theme-toggle" type="button">Theme</button>
      </nav>
    </div>
  </header>

  <main class="container" id="top">
    <section class="hero">
      <h1>Self-contained static site on TON.</h1>
      <p>Built with system typography, inline assets, and zero clearnet dependencies so every page loads cleanly inside Tonnet-Browser.</p>
      <div class="actions">
        <a class="btn btn-primary" href="#deploy">Publish Now</a>
        <a class="btn" href="#features">Explore</a>
      </div>
    </section>

    <section class="grid" id="features">
      <article class="card">
        <h2>Deterministic Bags</h2>
        <p>Every build hashes to a verifiable 256-bit TON Storage Bag ID with 128 KiB Cell Merkle proofs.</p>
      </article>
      <article class="card">
        <h2>Tonnet Ready</h2>
        <p>Zero external fonts, scripts, or CDNs. Passes ton-pages audit with zero warnings.</p>
      </article>
      <article class="card">
        <h2>Single Approval</h2>
        <p>Deploy storage contracts and update .ton DNS records atomically from your own wallet.</p>
      </article>
    </section>

    <section class="card deploy-card" id="deploy">
      <h2>Publish Command</h2>
      <pre id="cmd">ton-pages publish . mysite.ton</pre>
      <button class="btn" id="copy-btn" type="button">Copy command</button>
    </section>
  </main>

  <script src="./app.js"></script>
</body>
</html>
`

const landingStylesCSS = `:root {
  --bg: #F7F6F2;
  --surface: #FFFFFF;
  --ink: #16181D;
  --muted: #555B66;
  --border: #E2E0D8;
  --accent: #1D56B3;
}
:root[data-theme="dark"] {
  --bg: #111318;
  --surface: #1A1D24;
  --ink: #F2F4F8;
  --muted: #A3ABB8;
  --border: #2B303B;
  --accent: #4D8BF5;
}
* { box-sizing: border-box; }
body {
  margin: 0;
  background: var(--bg);
  color: var(--ink);
  font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Helvetica, Arial, sans-serif;
  line-height: 1.55;
}
.topbar { background: var(--surface); border-bottom: 1px solid var(--border); }
.inner, .container { max-width: 920px; margin: 0 auto; padding: 16px 24px; }
.inner { display: flex; align-items: center; justify-content: space-between; gap: 16px; }
.brand { display: flex; align-items: center; gap: 8px; color: inherit; text-decoration: none; font-weight: 700; }
.nav { display: flex; align-items: center; gap: 16px; }
.nav a { color: var(--muted); text-decoration: none; font-size: 14px; font-weight: 500; }
.theme-btn, .btn {
  padding: 9px 14px;
  border-radius: 10px;
  border: 1px solid var(--border);
  background: var(--surface);
  color: var(--ink);
  font: inherit;
  font-size: 14px;
  font-weight: 600;
  cursor: pointer;
  text-decoration: none;
}
.btn-primary { background: var(--accent); border-color: var(--accent); color: #FFFFFF; }
.container { padding: 48px 24px 72px; display: flex; flex-direction: column; gap: 28px; }
.hero h1 { margin: 0 0 10px; font-size: 38px; letter-spacing: -0.03em; line-height: 1.1; }
.hero p { margin: 0 0 20px; max-width: 620px; color: var(--muted); font-size: 17px; }
.actions { display: flex; gap: 10px; flex-wrap: wrap; }
.grid { display: grid; grid-template-columns: repeat(3, 1fr); gap: 16px; }
.card {
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: 16px;
  padding: 22px;
}
.card h2 { margin: 0 0 8px; font-size: 18px; }
.card p { margin: 0; color: var(--muted); font-size: 14px; }
.deploy-card pre {
  margin: 12px 0 14px;
  padding: 12px 14px;
  border-radius: 10px;
  background: var(--bg);
  border: 1px solid var(--border);
  font-family: ui-monospace, "SFMono-Regular", Menlo, Consolas, monospace;
  font-size: 13px;
  overflow-x: auto;
}
@media (max-width: 720px) { .grid { grid-template-columns: 1fr; } }
`

const landingAppJS = `(function () {
  var root = document.documentElement;
  var saved = localStorage.getItem('theme');
  if (saved === 'dark' || saved === 'light') {
    root.setAttribute('data-theme', saved);
  }
  var toggle = document.getElementById('theme-toggle');
  if (toggle) {
    toggle.addEventListener('click', function () {
      var next = root.getAttribute('data-theme') === 'dark' ? 'light' : 'dark';
      root.setAttribute('data-theme', next);
      localStorage.setItem('theme', next);
    });
  }
  var copyBtn = document.getElementById('copy-btn');
  var cmd = document.getElementById('cmd');
  if (copyBtn && cmd) {
    copyBtn.addEventListener('click', function () {
      if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(cmd.textContent || '').then(function () {
          copyBtn.textContent = 'Copied';
          setTimeout(function () { copyBtn.textContent = 'Copy command'; }, 1200);
        });
      }
    });
  }
})();
`

const spaIndexHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <title>TON SPA Starter</title>
  <link rel="icon" type="image/svg+xml" href="./favicon.svg" />
  <link rel="stylesheet" href="./styles.css" />
</head>
<body>
  <header class="topbar">
    <div class="inner">
      <div class="brand">
        <img src="./favicon.svg" alt="" width="24" height="24" />
        <span>TON SPA</span>
      </div>
      <nav class="nav" id="nav">
        <a href="#/">Home</a>
        <a href="#/about">About</a>
        <a href="#/bag">Bag Info</a>
      </nav>
    </div>
  </header>
  <main class="container">
    <section class="card" id="view"></section>
  </main>
  <script src="./app.js"></script>
</body>
</html>
`

const spaStylesCSS = `:root {
  --bg: #F7F6F2;
  --surface: #FFFFFF;
  --ink: #16181D;
  --muted: #555B66;
  --border: #E2E0D8;
  --accent: #1D56B3;
}
@media (prefers-color-scheme: dark) {
  :root {
    --bg: #111318;
    --surface: #1A1D24;
    --ink: #F2F4F8;
    --muted: #A3ABB8;
    --border: #2B303B;
  }
}
* { box-sizing: border-box; }
body {
  margin: 0;
  background: var(--bg);
  color: var(--ink);
  font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Helvetica, Arial, sans-serif;
  line-height: 1.6;
}
.topbar { background: var(--surface); border-bottom: 1px solid var(--border); }
.inner, .container { max-width: 780px; margin: 0 auto; padding: 16px 24px; }
.inner { display: flex; align-items: center; justify-content: space-between; }
.brand { display: flex; align-items: center; gap: 8px; font-weight: 700; }
.nav { display: flex; gap: 16px; }
.nav a { color: var(--muted); text-decoration: none; font-size: 14px; font-weight: 600; }
.nav a.active { color: var(--accent); }
.container { padding-top: 36px; }
.card {
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: 16px;
  padding: 28px;
}
h1 { margin: 0 0 10px; font-size: 26px; letter-spacing: -0.02em; }
p { margin: 0 0 12px; color: var(--muted); }
code {
  font-family: ui-monospace, "SFMono-Regular", Menlo, Consolas, monospace;
  font-size: 13px;
}
`

const spaAppJS = `(function () {
  var view = document.getElementById('view');
  var bagId = 'Checking X-Ton-Bag-Id header...';

  function renderView(title, body) {
    view.textContent = '';
    var h1 = document.createElement('h1');
    h1.textContent = title;
    var p = document.createElement('p');
    p.textContent = body;
    view.appendChild(h1);
    view.appendChild(p);
  }

  function route() {
    var hash = window.location.hash || '#/';
    var links = document.querySelectorAll('#nav a');
    for (var i = 0; i < links.length; i++) {
      links[i].classList.toggle('active', links[i].getAttribute('href') === hash);
    }
    if (hash === '#/about') {
      renderView('About this SPA', 'Client-side routing with _redirects fallback to index.html and zero external dependencies.');
      return;
    }
    if (hash === '#/bag') {
      renderView('TON Storage Bag', 'Active bag header: ' + bagId);
      return;
    }
    renderView('Home', 'This single-page app is ready for ton-pages publish --spa.');
  }

  fetch('./favicon.svg', { cache: 'no-store' })
    .then(function (res) {
      bagId = res.headers.get('X-Ton-Bag-Id') || 'Not served through a TON Storage preview or proxy';
      route();
    })
    .catch(function () {
      bagId = 'Unavailable';
      route();
    });

  window.addEventListener('hashchange', route);
  route();
})();
`
