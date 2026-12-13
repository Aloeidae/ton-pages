package bag

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/xssnick/tonutils-go/tlb"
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

func TestTONMerkleTreeProofVerification(t *testing.T) {
	counts := []int{1, 2, 3, 4, 5, 7, 8, 13}
	for _, n := range counts {
		chunks := make([][]byte, n)
		leaves := make([][32]byte, n)
		for i := 0; i < n; i++ {
			chunks[i] = bytes.Repeat([]byte{byte(i + 1)}, 64+i)
			leaves[i] = HashPiece(chunks[i])
		}

		rootCell, err := BuildTONMerkleTree(leaves)
		if err != nil {
			t.Fatalf("count=%d build merkle tree: %v", n, err)
		}
		rootHash := rootCell.Hash()

		for i := 0; i < n; i++ {
			proofCell, err := CreateTONMerkleProof(rootCell, uint32(i), uint32(n))
			if err != nil {
				t.Fatalf("count=%d index=%d create proof: %v", n, i, err)
			}
			if err := VerifyTONMerkleProof(rootHash, proofCell, uint32(i), uint32(n), chunks[i]); err != nil {
				t.Fatalf("count=%d index=%d verify proof failed: %v", n, i, err)
			}

			tampered := append([]byte(nil), chunks[i]...)
			tampered[0] ^= 0xff
			if err := VerifyTONMerkleProof(rootHash, proofCell, uint32(i), uint32(n), tampered); err == nil {
				t.Fatalf("count=%d index=%d accepted tampered chunk", n, i)
			}
		}

		if _, err := CreateTONMerkleProof(rootCell, uint32(n), uint32(n)); err == nil {
			t.Fatalf("count=%d expected out-of-range error", n)
		}
	}
}

func TestPackDeterministicTONStorageBagIDAndManifest(t *testing.T) {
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
		SourceDir:   src1,
		OutDir:      out1,
		ChunkSize:   1024,
		SPA:         true,
		Description: "myapp.ton release",
	})
	if err != nil {
		t.Fatalf("pack 1: %v", err)
	}

	m2, err := Pack(PackOptions{
		SourceDir:   src2,
		OutDir:      out2,
		ChunkSize:   1024,
		SPA:         true,
		Description: "myapp.ton release",
	})
	if err != nil {
		t.Fatalf("pack 2: %v", err)
	}

	if m1.Version != FormatVersion {
		t.Fatalf("unexpected format version: %q", m1.Version)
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

	ti, infoCell, err := LoadTorrentInfo(out1)
	if err != nil {
		t.Fatalf("load torrent info: %v", err)
	}
	if hex.EncodeToString(infoCell.Hash()) != m1.BagID {
		t.Fatalf("bag id does not match TorrentInfo cell hash: %x != %s", infoCell.Hash(), m1.BagID)
	}
	reCell, err := tlb.ToCell(ti)
	if err != nil {
		t.Fatalf("re-encode torrent info: %v", err)
	}
	if hex.EncodeToString(reCell.Hash()) != m1.BagID {
		t.Fatalf("re-encoded TorrentInfo hash mismatch")
	}
	if ti.Description.Value != "myapp.ton release" {
		t.Fatalf("unexpected torrent description: %q", ti.Description.Value)
	}

	for _, name := range []string{ManifestFileName, TorrentInfoFileName, TorrentHeaderFileName} {
		raw1, err := os.ReadFile(filepath.Join(out1, name))
		if err != nil {
			t.Fatalf("read %s 1: %v", name, err)
		}
		raw2, err := os.ReadFile(filepath.Join(out2, name))
		if err != nil {
			t.Fatalf("read %s 2: %v", name, err)
		}
		if !bytes.Equal(raw1, raw2) {
			t.Fatalf("%s differs between repeated packs", name)
		}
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

func TestVerifyDetectsBitRotAndMetadataTampering(t *testing.T) {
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

	filePath := filepath.Join(out, FilesDirName, "app.js")
	origFile, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("read packed file: %v", err)
	}
	corrupted := append([]byte(nil), origFile...)
	corrupted[len(corrupted)/2] ^= 0x01
	if err := os.WriteFile(filePath, corrupted, 0o644); err != nil {
		t.Fatalf("write corrupted file: %v", err)
	}

	badRes, err := Verify(out)
	if err == nil || badRes.Valid {
		t.Fatalf("expected file bit-rot to fail verification, res=%+v", badRes)
	}

	if err := os.WriteFile(filePath, origFile, 0o644); err != nil {
		t.Fatalf("restore file: %v", err)
	}

	headerPath := filepath.Join(out, TorrentHeaderFileName)
	origHeader, err := os.ReadFile(headerPath)
	if err != nil {
		t.Fatalf("read header: %v", err)
	}
	corruptHeader := append([]byte(nil), origHeader...)
	corruptHeader[len(corruptHeader)-1] ^= 0x01
	if err := os.WriteFile(headerPath, corruptHeader, 0o644); err != nil {
		t.Fatalf("write corrupt header: %v", err)
	}
	hdrRes, err := Verify(out)
	if err == nil || hdrRes.Valid {
		t.Fatalf("expected header tampering to fail verification, res=%+v", hdrRes)
	}
	if err := os.WriteFile(headerPath, origHeader, 0o644); err != nil {
		t.Fatalf("restore header: %v", err)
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
