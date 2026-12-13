package audit

import (
	"bufio"
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	SeverityError   = "error"
	SeverityWarning = "warning"
)

type Finding struct {
	Severity string `json:"severity"`
	Code     string `json:"code"`
	File     string `json:"file"`
	Line     int    `json:"line,omitempty"`
	Target   string `json:"target,omitempty"`
	Message  string `json:"message"`
}

type Report struct {
	Dir          string    `json:"dir"`
	FilesScanned int       `json:"files_scanned"`
	Errors       int       `json:"errors"`
	Warnings     int       `json:"warnings"`
	OK           bool      `json:"ok"`
	Findings     []Finding `json:"findings"`
}

var (
	reHTMLTag    = regexp.MustCompile(`(?is)<(script|link|img|iframe|audio|video|source|embed|object|a)\b([^>]*)>`)
	reHTMLAttr   = regexp.MustCompile(`(?is)\b([a-zA-Z_:][-a-zA-Z0-9_:.]*)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>` + "`" + `]+))`)
	reStyleBlock = regexp.MustCompile(`(?is)<style\b[^>]*>(.*?)</style>`)
	reCSSURL     = regexp.MustCompile(`(?i)url\(\s*['"]?([^)'"\s]+)['"]?\s*\)`)
	reCSSImport  = regexp.MustCompile(`(?i)@import\s+(?:url\(\s*)?['"]([^'"]+)['"]`)
	reJSFetch    = regexp.MustCompile(`(?i)\b(?:fetch|import|importScripts)\s*\(\s*['"]((?:https?:)?//[^'"]+)['"]`)
	reJSCDN      = regexp.MustCompile(`(?i)['"]((?:https?:)?//(?:fonts\.googleapis\.com|fonts\.gstatic\.com|cdn\.jsdelivr\.net|unpkg\.com|cdnjs\.cloudflare\.com|www\.googletagmanager\.com|www\.google-analytics\.com|analytics\.google\.com)[^'"]*)['"]`)
)

func Run(dir string) (*Report, error) {
	absDir, err := filepath.Abs(strings.TrimSpace(dir))
	if err != nil {
		return nil, fmt.Errorf("resolve directory: %w", err)
	}
	fi, err := os.Stat(absDir)
	if err != nil {
		return nil, fmt.Errorf("stat directory: %w", err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%q is not a directory", dir)
	}

	report := &Report{
		Dir:      absDir,
		Findings: []Finding{},
	}

	existingFiles := make(map[string]struct{})
	var allFiles []string
	var redirectFroms map[string]struct{}

	err = filepath.WalkDir(absDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == absDir {
			return nil
		}
		name := d.Name()
		if name == ".git" || name == ".ton-pages" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		rel, relErr := filepath.Rel(absDir, p)
		if relErr != nil {
			return relErr
		}
		relSlash := filepath.ToSlash(rel)

		if strings.HasPrefix(name, ".") && name != ".well-known" {
			if isSensitiveDotfile(name) {
				report.add(Finding{
					Severity: SeverityError,
					Code:     "sensitive_dotfile",
					File:     relSlash,
					Message:  fmt.Sprintf("sensitive dotfile %q should not be in the site directory", relSlash),
				})
			} else {
				report.add(Finding{
					Severity: SeverityWarning,
					Code:     "dotfile",
					File:     relSlash,
					Message:  fmt.Sprintf("accidental dotfile %q present in site directory", relSlash),
				})
			}
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if d.IsDir() {
			return nil
		}

		existingFiles[relSlash] = struct{}{}
		allFiles = append(allFiles, relSlash)

		if strings.HasSuffix(strings.ToLower(name), ".map") {
			report.add(Finding{
				Severity: SeverityWarning,
				Code:     "source_map",
				File:     relSlash,
				Message:  fmt.Sprintf("source map %q increases bag size and exposes source code", relSlash),
			})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk directory: %w", err)
	}

	sort.Strings(allFiles)
	report.FilesScanned = len(allFiles)

	if _, ok := existingFiles["index.html"]; !ok {
		report.add(Finding{
			Severity: SeverityError,
			Code:     "missing_index",
			File:     "index.html",
			Message:  "missing root index.html required for .ton Sites",
		})
	}

	if _, ok := existingFiles["_redirects"]; ok {
		if raw, err := os.ReadFile(filepath.Join(absDir, "_redirects")); err == nil {
			redirectFroms = parseRedirectPaths(raw)
		}
	}

	for _, rel := range allFiles {
		ext := strings.ToLower(filepath.Ext(rel))
		fullPath := filepath.Join(absDir, filepath.FromSlash(rel))
		switch ext {
		case ".html", ".htm":
			raw, readErr := os.ReadFile(fullPath)
			if readErr != nil {
				continue
			}
			scanHTML(report, rel, raw, existingFiles, redirectFroms)
		case ".css":
			raw, readErr := os.ReadFile(fullPath)
			if readErr != nil {
				continue
			}
			scanCSS(report, rel, raw, 0, existingFiles)
		case ".js", ".mjs":
			raw, readErr := os.ReadFile(fullPath)
			if readErr != nil {
				continue
			}
			scanJS(report, rel, raw)
		}
	}

	sort.Slice(report.Findings, func(i, j int) bool {
		a, b := report.Findings[i], report.Findings[j]
		if a.Severity != b.Severity {
			return a.Severity == SeverityError
		}
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.Message < b.Message
	})

	report.OK = report.Errors == 0
	return report, nil
}

func (r *Report) add(f Finding) {
	r.Findings = append(r.Findings, f)
	if f.Severity == SeverityError {
		r.Errors++
	} else {
		r.Warnings++
	}
}

func isSensitiveDotfile(name string) bool {
	lower := strings.ToLower(name)
	return lower == ".env" || strings.HasPrefix(lower, ".env.") || lower == ".npmrc" || lower == ".netrc"
}

func scanHTML(report *Report, relFile string, raw []byte, existing map[string]struct{}, redirects map[string]struct{}) {
	content := string(raw)

	for _, match := range reHTMLTag.FindAllStringSubmatchIndex(content, -1) {
		tagName := strings.ToLower(content[match[2]:match[3]])
		attrStr := content[match[4]:match[5]]
		line := lineNumberAt(content, match[0])
		attrs := parseAttrs(attrStr)

		switch tagName {
		case "script", "img", "iframe", "audio", "video", "source", "embed":
			if src := strings.TrimSpace(attrs["src"]); src != "" {
				checkAssetRef(report, relFile, line, src, existing, true)
			}
			if srcset := strings.TrimSpace(attrs["srcset"]); srcset != "" {
				for _, candidate := range parseSrcset(srcset) {
					checkAssetRef(report, relFile, line, candidate, existing, true)
				}
			}
			if poster := strings.TrimSpace(attrs["poster"]); poster != "" {
				checkAssetRef(report, relFile, line, poster, existing, true)
			}
		case "object":
			if data := strings.TrimSpace(attrs["data"]); data != "" {
				checkAssetRef(report, relFile, line, data, existing, true)
			}
		case "link":
			href := strings.TrimSpace(attrs["href"])
			if href == "" {
				continue
			}
			relAttr := strings.ToLower(strings.TrimSpace(attrs["rel"]))
			isExternalBlocking := relAttr == "" ||
				strings.Contains(relAttr, "stylesheet") ||
				strings.Contains(relAttr, "preload") ||
				strings.Contains(relAttr, "modulepreload") ||
				strings.Contains(relAttr, "icon") ||
				strings.Contains(relAttr, "manifest") ||
				strings.Contains(relAttr, "preconnect") ||
				strings.Contains(relAttr, "dns-prefetch")
			if isExternalBlocking {
				checkAssetRef(report, relFile, line, href, existing, true)
			}
		case "a":
			href := strings.TrimSpace(attrs["href"])
			if href == "" || isExternalURL(href) || isIgnoredScheme(href) {
				continue
			}
			if !localTargetExists(relFile, href, existing, redirects) {
				report.add(Finding{
					Severity: SeverityWarning,
					Code:     "broken_link",
					File:     relFile,
					Line:     line,
					Target:   href,
					Message:  fmt.Sprintf("broken local link %q", href),
				})
			}
		}
	}

	for _, m := range reStyleBlock.FindAllStringSubmatchIndex(content, -1) {
		styleStartLine := lineNumberAt(content, m[2]) - 1
		scanCSS(report, relFile, []byte(content[m[2]:m[3]]), styleStartLine, existing)
	}
}

func scanCSS(report *Report, relFile string, raw []byte, baseLine int, existing map[string]struct{}) {
	content := string(raw)
	for _, m := range reCSSImport.FindAllStringSubmatchIndex(content, -1) {
		target := strings.TrimSpace(content[m[2]:m[3]])
		line := baseLine + lineNumberAt(content, m[0])
		checkAssetRef(report, relFile, line, target, existing, true)
	}
	for _, m := range reCSSURL.FindAllStringSubmatchIndex(content, -1) {
		target := strings.TrimSpace(content[m[2]:m[3]])
		line := baseLine + lineNumberAt(content, m[0])
		checkAssetRef(report, relFile, line, target, existing, true)
	}
}

func scanJS(report *Report, relFile string, raw []byte) {
	content := string(raw)
	seen := make(map[string]struct{})
	for _, re := range []*regexp.Regexp{reJSFetch, reJSCDN} {
		for _, m := range re.FindAllStringSubmatchIndex(content, -1) {
			target := strings.TrimSpace(content[m[2]:m[3]])
			line := lineNumberAt(content, m[0])
			key := fmt.Sprintf("%d:%s", line, target)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			report.add(Finding{
				Severity: SeverityWarning,
				Code:     "external_url_js",
				File:     relFile,
				Line:     line,
				Target:   target,
				Message:  fmt.Sprintf("external clearnet URL %q in script will fail in Tonnet-Browser", target),
			})
		}
	}
}

func checkAssetRef(report *Report, relFile string, line int, target string, existing map[string]struct{}, isError bool) {
	if target == "" || isIgnoredScheme(target) || hasTemplateExpr(target) {
		return
	}
	if isExternalURL(target) {
		sev := SeverityWarning
		if isError {
			sev = SeverityError
		}
		report.add(Finding{
			Severity: sev,
			Code:     "external_asset",
			File:     relFile,
			Line:     line,
			Target:   target,
			Message:  fmt.Sprintf("external clearnet asset %q will not load in Tonnet-Browser", target),
		})
		return
	}
	if !localTargetExists(relFile, target, existing, nil) {
		report.add(Finding{
			Severity: SeverityError,
			Code:     "broken_asset",
			File:     relFile,
			Line:     line,
			Target:   target,
			Message:  fmt.Sprintf("referenced local asset %q not found", target),
		})
	}
}

func isExternalURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "//")
}

func isIgnoredScheme(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "#") || strings.HasPrefix(s, "?") {
		return true
	}
	lower := strings.ToLower(s)
	for _, prefix := range []string{"data:", "blob:", "mailto:", "tel:", "javascript:", "ton:", "about:"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func hasTemplateExpr(raw string) bool {
	return strings.Contains(raw, "${") || strings.Contains(raw, "{{")
}

func localTargetExists(fromFile, rawTarget string, existing map[string]struct{}, redirects map[string]struct{}) bool {
	cleanTarget := rawTarget
	if idx := strings.IndexAny(cleanTarget, "?#"); idx >= 0 {
		cleanTarget = cleanTarget[:idx]
	}
	cleanTarget = strings.TrimSpace(cleanTarget)
	if cleanTarget == "" || cleanTarget == "/" {
		_, ok := existing["index.html"]
		return ok
	}

	if redirects != nil {
		reqPath := cleanTarget
		if !strings.HasPrefix(reqPath, "/") {
			reqPath = "/" + path.Clean(path.Join(path.Dir(fromFile), reqPath))
		}
		if _, ok := redirects[reqPath]; ok {
			return true
		}
		if _, ok := redirects["/*"]; ok {
			return true
		}
	}

	var resolved string
	if strings.HasPrefix(cleanTarget, "/") {
		resolved = strings.TrimPrefix(path.Clean(cleanTarget), "/")
	} else {
		dir := path.Dir(fromFile)
		if dir == "." {
			dir = ""
		}
		resolved = strings.TrimPrefix(path.Clean(path.Join(dir, cleanTarget)), "/")
	}
	if resolved == "" || resolved == "." {
		_, ok := existing["index.html"]
		return ok
	}
	if _, ok := existing[resolved]; ok {
		return true
	}
	if _, ok := existing[resolved+"/index.html"]; ok {
		return true
	}
	return false
}

func parseAttrs(raw string) map[string]string {
	out := make(map[string]string)
	for _, m := range reHTMLAttr.FindAllStringSubmatch(raw, -1) {
		key := strings.ToLower(m[1])
		val := m[2]
		if val == "" {
			val = m[3]
		}
		if val == "" {
			val = m[4]
		}
		out[key] = val
	}
	return out
}

func parseSrcset(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		fields := strings.Fields(strings.TrimSpace(part))
		if len(fields) > 0 {
			out = append(out, fields[0])
		}
	}
	return out
}

func parseRedirectPaths(raw []byte) map[string]struct{} {
	out := make(map[string]struct{})
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			out[fields[0]] = struct{}{}
		}
	}
	return out
}

func lineNumberAt(content string, offset int) int {
	if offset < 0 || offset > len(content) {
		return 1
	}
	return strings.Count(content[:offset], "\n") + 1
}
