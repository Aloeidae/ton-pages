package scaffold

import (
	"path/filepath"
	"testing"

	"github.com/Aloeidae/ton-pages/internal/audit"
	"github.com/Aloeidae/ton-pages/internal/bag"
)

func TestAllTemplatesPassAuditAndPackVerify(t *testing.T) {
	for _, tmpl := range ValidTemplates() {
		t.Run(tmpl, func(t *testing.T) {
			siteDir := filepath.Join(t.TempDir(), tmpl)
			res, err := Init(Options{
				Dir:      siteDir,
				Template: tmpl,
			})
			if err != nil {
				t.Fatalf("Init(%s): %v", tmpl, err)
			}
			if len(res.Files) < 3 {
				t.Fatalf("expected template files, got %v", res.Files)
			}

			// Refuses overwrite without --force.
			if _, err := Init(Options{Dir: siteDir, Template: tmpl}); err == nil {
				t.Fatalf("expected overwrite guard error without Force")
			}

			aud, err := audit.Run(siteDir)
			if err != nil {
				t.Fatalf("audit.Run(%s): %v", tmpl, err)
			}
			if !aud.OK || aud.Errors != 0 || aud.Warnings != 0 {
				t.Fatalf("template %s failed clean audit: %+v", tmpl, aud)
			}

			bagDir := filepath.Join(t.TempDir(), "bag")
			m, err := bag.Pack(bag.PackOptions{
				SourceDir: siteDir,
				OutDir:    bagDir,
				SPA:       tmpl == TemplateSPA,
			})
			if err != nil {
				t.Fatalf("bag.Pack(%s): %v", tmpl, err)
			}
			ver, err := bag.Verify(bagDir)
			if err != nil || !ver.Valid || ver.BagID != m.BagID {
				t.Fatalf("bag.Verify(%s): ver=%+v err=%v", tmpl, ver, err)
			}
		})
	}
}
