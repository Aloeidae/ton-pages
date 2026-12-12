package bag

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func writeSiteFile(t *testing.T, root, rel string, content []byte) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, content, 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func TestMerkleTreeProofVerification(t *testing.T) {
	counts := []int{1, 2, 3, 4, 5, 7, 8, 13}
	for _, n := range counts {
		chunks := make([][]byte, n)
		leaves := make([][32]byte, n)
		for i := 0; i < n; i++ {
			chunks[i] = bytes.Repeat([]byte{byte(i + 1)}, 64+i)
			leaves[i] = HashChunk(chunks[i])
		}

		tree := BuildMerkleTree(leaves)
		root := tree.Root()

		for i := 0; i < n; i++ {
			proof, err := tree.Proof(int64(i))
			if err != nil {
				t.Fatalf("count=%d index=%d proof: %v", n, i, err)
			}
			if !VerifyProof(root, proof) {
				t.Fatalf("count=%d index=%d proof failed verification", n, i)
			}
			if !VerifyChunkData(root, int64(i), chunks[i], proof.Steps) {
				t.Fatalf("count=%d index=%d chunk data verification failed", n, i)
			}

			tampered := append([]byte(nil), chunks[i]...)
			tampered[0] ^= 0xff
			if VerifyChunkData(root, int64(i), tampered, proof.Steps) {
				t.Fatalf("count=%d index=%d accepted tampered chunk", n, i)
			}
		}

		if _, err := tree.Proof(int64(n)); err == nil {
			t.Fatalf("count=%d expected out-of-range error", n)
		}
	}
}

func TestPackDeterministicBagIDAndManifest(t *testing.T) {
	src1 := t.TempDir()
	src2 := t.TempDir()
	out1 := filepath.Join(t.TempDir(), "bag1")
	out2 := filepath.Join(t.TempDir(), "bag2")

	payload := bytes.Repeat([]byte("ton-pages-static-asset-"), 200)
	for _, src := range []string{src1, src2} {
		writeSiteFile(t, src, "index.html", []byte("<!doctype html><h1>Hello TON</h1>"))
		writeSiteFile(t, src, "assets/app.js", payload)
		writeSiteFile(t, src, "assets/style.css", []byte("body { color: #0088cc; }"))
		writeSiteFile(t, src, ".git/HEAD", []byte("ref: refs/heads/main\n"))
		writeSiteFile(t, src, ".env", []byte("SECRET=do-not-pack\n"))
	}

	m1, err := Pack(PackOptions{
		SourceDir: src1,
		OutDir:    out1,
		ChunkSize: 1024,
		SPA:       true,
	})
	if err != nil {
		t.Fatalf("pack 1: %v", err)
	}

	m2, err := Pack(PackOptions{
		SourceDir: src2,
		OutDir:    out2,
		ChunkSize: 1024,
		SPA:       true,
	})
	if err != nil {
		t.Fatalf("pack 2: %v", err)
	}

	if !IsValidBagID(m1.BagID) {
		t.Fatalf("invalid bag id: %q", m1.BagID)
	}
	if m1.BagID != m2.BagID {
		t.Fatalf("bag id not deterministic: %s != %s", m1.BagID, m2.BagID)
	}
	if m1.RootHash != m2.RootHash {
		t.Fatalf("merkle root mismatch: %s != %s", m1.RootHash, m2.RootHash)
	}
	if len(m1.Files) != 3 {
		t.Fatalf("expected 3 files (skipping .git and .env), got %d", len(m1.Files))
	}
	if m1.Files[0].Path != "assets/app.js" || m1.Files[1].Path != "assets/style.css" || m1.Files[2].Path != "index.html" {
		t.Fatalf("unexpected file order: %+v", m1.Files)
	}
	if !m1.Routing.SPA || m1.Routing.Fallback != "index.html" {
		t.Fatalf("expected SPA fallback index.html, got %+v", m1.Routing)
	}

	raw1, err := os.ReadFile(filepath.Join(out1, ManifestFileName))
	if err != nil {
		t.Fatalf("read manifest 1: %v", err)
	}
	raw2, err := os.ReadFile(filepath.Join(out2, ManifestFileName))
	if err != nil {
		t.Fatalf("read manifest 2: %v", err)
	}
	if !bytes.Equal(raw1, raw2) {
		t.Fatalf("manifests differ between repeated packs")
	}

	gotHTML, err := ExtractFile(out1, "index.html")
	if err != nil {
		t.Fatalf("extract index.html: %v", err)
	}
	if string(gotHTML) != "<!doctype html><h1>Hello TON</h1>" {
		t.Fatalf("unexpected extracted content: %q", string(gotHTML))
	}
}

func TestPackRedirectsAndDotfileOption(t *testing.T) {
	src := t.TempDir()
	out := filepath.Join(t.TempDir(), "bag")

	writeSiteFile(t, src, "index.html", []byte("<h1>SPA</h1>"))
	writeSiteFile(t, src, "_redirects", []byte("# comment\n/old /new 302\n/* /index.html 200\n"))
	writeSiteFile(t, src, ".well-known/tonconnect-manifest.json", []byte(`{"url":"https://app.ton"}`))

	m, err := Pack(PackOptions{
		SourceDir:       src,
		OutDir:          out,
		SPA:             true,
		IncludeDotfiles: true,
	})
	if err != nil {
		t.Fatalf("pack: %v", err)
	}

	if len(m.Routing.Redirects) != 2 {
		t.Fatalf("expected 2 redirects, got %d", len(m.Routing.Redirects))
	}
	if m.Routing.Redirects[0].Status != 302 || m.Routing.Redirects[1].Status != 200 {
		t.Fatalf("unexpected redirect statuses: %+v", m.Routing.Redirects)
	}
	if m.Routing.Fallback != "" {
		t.Fatalf("expected empty fallback when catch-all redirect exists, got %q", m.Routing.Fallback)
	}
	if _, ok := FindFileEntry(m, ".well-known/tonconnect-manifest.json"); !ok {
		t.Fatalf("expected dotfile to be included when IncludeDotfiles is true")
	}
}

func TestVerifyDetectsBitRotAndManifestTampering(t *testing.T) {
	src := t.TempDir()
	out := filepath.Join(t.TempDir(), "bag")

	writeSiteFile(t, src, "index.html", []byte("<html><body>clean site</body></html>"))
	writeSiteFile(t, src, "app.js", bytes.Repeat([]byte("console.log('ton');\n"), 120))

	if _, err := Pack(PackOptions{
		SourceDir: src,
		OutDir:    out,
		ChunkSize: 512,
	}); err != nil {
		t.Fatalf("pack: %v", err)
	}

	res, err := Verify(out)
	if err != nil || !res.Valid {
		t.Fatalf("expected clean bag to verify, res=%+v err=%v", res, err)
	}
	if res.CheckedFiles != 2 || res.CheckedChunks < 2 {
		t.Fatalf("unexpected verify counts: %+v", res)
	}

	archivePath := filepath.Join(out, ArchiveFileName)
	origArchive, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}

	corrupted := append([]byte(nil), origArchive...)
	corrupted[len(corrupted)/2] ^= 0x01
	if err := os.WriteFile(archivePath, corrupted, 0o644); err != nil {
		t.Fatalf("write corrupted archive: %v", err)
	}

	badRes, err := Verify(out)
	if err == nil || badRes.Valid {
		t.Fatalf("expected bit-rot to fail verification, res=%+v", badRes)
	}

	if err := os.WriteFile(archivePath, origArchive, 0o644); err != nil {
		t.Fatalf("restore archive: %v", err)
	}

	manifestPath := filepath.Join(out, ManifestFileName)
	rawManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var m Manifest
	if err := json.Unmarshal(rawManifest, &m); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	m.BagID = "0000000000000000000000000000000000000000000000000000000000000000"
	tamperedManifest, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatalf("marshal tampered manifest: %v", err)
	}
	if err := os.WriteFile(manifestPath, tamperedManifest, 0o644); err != nil {
		t.Fatalf("write tampered manifest: %v", err)
	}

	tamperRes, err := Verify(out)
	if err == nil || tamperRes.Valid {
		t.Fatalf("expected tampered bag_id to fail verification, res=%+v", tamperRes)
	}
}
