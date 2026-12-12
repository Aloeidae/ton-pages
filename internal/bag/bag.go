package bag

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	DefaultChunkSize int64 = 128 * 1024
	MaxChunkSize     int64 = 64 * 1024 * 1024
	FormatVersion          = "ton-pages-bag-v1"
	ManifestFileName       = "manifest.json"
	ArchiveFileName        = "bag.bin"
)

type PackOptions struct {
	SourceDir       string
	OutDir          string
	ChunkSize       int64
	SPA             bool
	IncludeDotfiles bool
	Description     string
}

type FileEntry struct {
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Offset   int64  `json:"offset"`
	SHA256   string `json:"sha256"`
	MIMEType string `json:"mime_type"`
}

type RedirectRule struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Status int    `json:"status"`
}

type RoutingConfig struct {
	SPA       bool           `json:"spa"`
	Fallback  string         `json:"fallback,omitempty"`
	Redirects []RedirectRule `json:"redirects,omitempty"`
}

type Manifest struct {
	Version     string        `json:"version"`
	BagID       string        `json:"bag_id"`
	ChunkSize   int64         `json:"chunk_size"`
	TotalSize   int64         `json:"total_size"`
	ChunkCount  int64         `json:"chunk_count"`
	RootHash    string        `json:"root_hash"`
	HeaderSize  int64         `json:"header_size"`
	HeaderHash  string        `json:"header_hash"`
	Description string        `json:"description,omitempty"`
	Routing     RoutingConfig `json:"routing"`
	Files       []FileEntry   `json:"files"`
	ChunkHashes []string      `json:"chunk_hashes"`
}

type canonicalHeader struct {
	Version   string        `json:"version"`
	ChunkSize int64         `json:"chunk_size"`
	Routing   RoutingConfig `json:"routing"`
	Files     []FileEntry   `json:"files"`
}

type VerifyResult struct {
	Valid         bool     `json:"valid"`
	BagDir        string   `json:"bag_dir"`
	BagID         string   `json:"bag_id"`
	ComputedBagID string   `json:"computed_bag_id"`
	CheckedFiles  int      `json:"checked_files"`
	CheckedChunks int64    `json:"checked_chunks"`
	Errors        []string `json:"errors,omitempty"`
}

type scannedFile struct {
	relPath string
	absPath string
	size    int64
}

func Pack(opts PackOptions) (*Manifest, error) {
	if strings.TrimSpace(opts.SourceDir) == "" {
		return nil, errors.New("source directory is required")
	}
	if strings.TrimSpace(opts.OutDir) == "" {
		return nil, errors.New("output directory is required")
	}
	chunkSize := opts.ChunkSize
	if chunkSize <= 0 {
		chunkSize = DefaultChunkSize
	}
	if chunkSize > MaxChunkSize {
		return nil, fmt.Errorf("chunk size %d exceeds maximum %d", chunkSize, MaxChunkSize)
	}

	srcAbs, err := filepath.Abs(opts.SourceDir)
	if err != nil {
		return nil, fmt.Errorf("resolve source directory: %w", err)
	}
	info, err := os.Stat(srcAbs)
	if err != nil {
		return nil, fmt.Errorf("stat source directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("source path %q is not a directory", opts.SourceDir)
	}

	outAbs, err := filepath.Abs(opts.OutDir)
	if err != nil {
		return nil, fmt.Errorf("resolve output directory: %w", err)
	}

	scanned, err := collectFiles(srcAbs, outAbs, opts.IncludeDotfiles)
	if err != nil {
		return nil, err
	}
	if len(scanned) == 0 {
		return nil, fmt.Errorf("source directory %q contains no files", opts.SourceDir)
	}

	if err := os.MkdirAll(outAbs, 0o755); err != nil {
		return nil, fmt.Errorf("create output directory: %w", err)
	}

	archivePath := filepath.Join(outAbs, ArchiveFileName)
	archiveFile, err := os.Create(archivePath)
	if err != nil {
		return nil, fmt.Errorf("create archive %q: %w", archivePath, err)
	}

	files := make([]FileEntry, 0, len(scanned))
	chunker := newChunkHasher(chunkSize)
	var offset int64
	var redirects []RedirectRule
	hasIndexHTML := false

	writeErr := func() error {
		defer archiveFile.Close()
		bufWriter := bufio.NewWriterSize(archiveFile, 64*1024)

		for _, sf := range scanned {
			if sf.relPath == "index.html" {
				hasIndexHTML = true
			}
			f, err := os.Open(sf.absPath)
			if err != nil {
				return fmt.Errorf("open %q: %w", sf.relPath, err)
			}

			fileHash := sha256.New()
			var redirectBuf bytes.Buffer
			writers := []io.Writer{bufWriter, chunker, fileHash}
			if sf.relPath == "_redirects" {
				writers = append(writers, &redirectBuf)
			}

			written, copyErr := io.Copy(io.MultiWriter(writers...), f)
			closeErr := f.Close()
			if copyErr != nil {
				return fmt.Errorf("read %q: %w", sf.relPath, copyErr)
			}
			if closeErr != nil {
				return fmt.Errorf("close %q: %w", sf.relPath, closeErr)
			}

			if sf.relPath == "_redirects" {
				redirects = parseRedirects(redirectBuf.Bytes())
			}

			files = append(files, FileEntry{
				Path:     sf.relPath,
				Size:     written,
				Offset:   offset,
				SHA256:   hex.EncodeToString(fileHash.Sum(nil)),
				MIMEType: detectMIME(sf.relPath),
			})
			offset += written
		}

		if err := bufWriter.Flush(); err != nil {
			return fmt.Errorf("flush archive: %w", err)
		}
		return nil
	}()
	if writeErr != nil {
		return nil, writeErr
	}

	chunkHashes := chunker.Finalize()
	tree := BuildMerkleTree(chunkHashes)
	rootHash := tree.Root()

	routing := RoutingConfig{
		SPA:       opts.SPA,
		Redirects: redirects,
	}
	if opts.SPA && hasIndexHTML && !hasCatchAllRedirect(redirects) {
		routing.Fallback = "index.html"
	}

	headerBytes, headerHash, err := encodeCanonicalHeader(chunkSize, routing, files)
	if err != nil {
		return nil, err
	}

	chunkHexes := make([]string, len(chunkHashes))
	for i, h := range chunkHashes {
		chunkHexes[i] = hex.EncodeToString(h[:])
	}

	bagID := computeBagID(chunkSize, offset, int64(len(chunkHashes)), rootHash, int64(len(headerBytes)), headerHash, opts.Description)

	manifest := &Manifest{
		Version:     FormatVersion,
		BagID:       hex.EncodeToString(bagID[:]),
		ChunkSize:   chunkSize,
		TotalSize:   offset,
		ChunkCount:  int64(len(chunkHashes)),
		RootHash:    hex.EncodeToString(rootHash[:]),
		HeaderSize:  int64(len(headerBytes)),
		HeaderHash:  hex.EncodeToString(headerHash[:]),
		Description: opts.Description,
		Routing:     routing,
		Files:       files,
		ChunkHashes: chunkHexes,
	}

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal manifest: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')

	manifestPath := filepath.Join(outAbs, ManifestFileName)
	if err := os.WriteFile(manifestPath, manifestBytes, 0o644); err != nil {
		return nil, fmt.Errorf("write manifest: %w", err)
	}

	return manifest, nil
}

func LoadManifest(bagDirOrFile string) (*Manifest, string, error) {
	info, err := os.Stat(bagDirOrFile)
	if err != nil {
		return nil, "", fmt.Errorf("stat bag path: %w", err)
	}
	var bagDir, manifestPath string
	if info.IsDir() {
		bagDir = bagDirOrFile
		manifestPath = filepath.Join(bagDir, ManifestFileName)
	} else {
		manifestPath = bagDirOrFile
		bagDir = filepath.Dir(bagDirOrFile)
	}

	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, "", fmt.Errorf("read manifest: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, "", fmt.Errorf("parse manifest: %w", err)
	}
	return &m, bagDir, nil
}

func Verify(bagDir string) (*VerifyResult, error) {
	m, resolvedDir, err := LoadManifest(bagDir)
	if err != nil {
		return nil, err
	}

	res := &VerifyResult{
		BagDir: resolvedDir,
		BagID:  m.BagID,
	}

	if m.Version != FormatVersion {
		res.Errors = append(res.Errors, fmt.Sprintf("unsupported manifest version %q", m.Version))
	}
	if m.ChunkSize <= 0 || m.ChunkSize > MaxChunkSize {
		res.Errors = append(res.Errors, fmt.Sprintf("invalid chunk size %d", m.ChunkSize))
		return res, errors.New(strings.Join(res.Errors, "; "))
	}

	archivePath := filepath.Join(resolvedDir, ArchiveFileName)
	archiveInfo, err := os.Stat(archivePath)
	if err != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("stat archive: %v", err))
		return res, errors.New(strings.Join(res.Errors, "; "))
	}
	if archiveInfo.Size() != m.TotalSize {
		res.Errors = append(res.Errors, fmt.Sprintf("archive size mismatch: got %d, want %d", archiveInfo.Size(), m.TotalSize))
	}

	f, err := os.Open(archivePath)
	if err != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("open archive: %v", err))
		return res, errors.New(strings.Join(res.Errors, "; "))
	}
	defer f.Close()

	chunker := newChunkHasher(m.ChunkSize)
	if _, err := io.Copy(chunker, f); err != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("read archive: %v", err))
		return res, errors.New(strings.Join(res.Errors, "; "))
	}
	computedChunks := chunker.Finalize()
	res.CheckedChunks = int64(len(computedChunks))

	if int64(len(computedChunks)) != m.ChunkCount {
		res.Errors = append(res.Errors, fmt.Sprintf("chunk count mismatch: got %d, want %d", len(computedChunks), m.ChunkCount))
	}
	if len(computedChunks) != len(m.ChunkHashes) {
		res.Errors = append(res.Errors, fmt.Sprintf("chunk hash list mismatch: got %d, want %d", len(computedChunks), len(m.ChunkHashes)))
	} else {
		for i, h := range computedChunks {
			gotHex := hex.EncodeToString(h[:])
			if gotHex != m.ChunkHashes[i] {
				res.Errors = append(res.Errors, fmt.Sprintf("chunk %d hash mismatch", i))
			}
		}
	}

	tree := BuildMerkleTree(computedChunks)
	computedRoot := tree.Root()
	computedRootHex := hex.EncodeToString(computedRoot[:])
	if computedRootHex != m.RootHash {
		res.Errors = append(res.Errors, fmt.Sprintf("merkle root mismatch: got %s, want %s", computedRootHex, m.RootHash))
	}

	var expectedOffset int64
	for _, entry := range m.Files {
		if entry.Offset != expectedOffset {
			res.Errors = append(res.Errors, fmt.Sprintf("file %q offset mismatch: got %d, want %d", entry.Path, entry.Offset, expectedOffset))
		}
		if entry.Size < 0 || entry.Offset < 0 || entry.Offset+entry.Size > archiveInfo.Size() {
			res.Errors = append(res.Errors, fmt.Sprintf("file %q range [%d, %d) exceeds archive size %d", entry.Path, entry.Offset, entry.Offset+entry.Size, archiveInfo.Size()))
			continue
		}
		sr := io.NewSectionReader(f, entry.Offset, entry.Size)
		fh := sha256.New()
		if _, err := io.Copy(fh, sr); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("hash file %q: %v", entry.Path, err))
			continue
		}
		gotFileHash := hex.EncodeToString(fh.Sum(nil))
		if gotFileHash != entry.SHA256 {
			res.Errors = append(res.Errors, fmt.Sprintf("file %q sha256 mismatch", entry.Path))
		}
		res.CheckedFiles++
		expectedOffset += entry.Size
	}

	headerBytes, headerHash, err := encodeCanonicalHeader(m.ChunkSize, m.Routing, m.Files)
	if err != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("encode canonical header: %v", err))
		return res, errors.New(strings.Join(res.Errors, "; "))
	}
	headerHashHex := hex.EncodeToString(headerHash[:])
	if int64(len(headerBytes)) != m.HeaderSize {
		res.Errors = append(res.Errors, fmt.Sprintf("header size mismatch: got %d, want %d", len(headerBytes), m.HeaderSize))
	}
	if headerHashHex != m.HeaderHash {
		res.Errors = append(res.Errors, fmt.Sprintf("header hash mismatch: got %s, want %s", headerHashHex, m.HeaderHash))
	}

	computedBagID := computeBagID(
		m.ChunkSize,
		archiveInfo.Size(),
		int64(len(computedChunks)),
		computedRoot,
		int64(len(headerBytes)),
		headerHash,
		m.Description,
	)
	res.ComputedBagID = hex.EncodeToString(computedBagID[:])
	if res.ComputedBagID != m.BagID {
		res.Errors = append(res.Errors, fmt.Sprintf("bag_id mismatch: got %s, want %s", res.ComputedBagID, m.BagID))
	}

	res.Valid = len(res.Errors) == 0
	if !res.Valid {
		return res, errors.New(strings.Join(res.Errors, "; "))
	}
	return res, nil
}

func ExtractFile(bagDir, relPath string) ([]byte, error) {
	m, resolvedDir, err := LoadManifest(bagDir)
	if err != nil {
		return nil, err
	}
	target := strings.TrimPrefix(filepath.ToSlash(relPath), "/")
	for _, entry := range m.Files {
		if entry.Path != target {
			continue
		}
		f, err := os.Open(filepath.Join(resolvedDir, ArchiveFileName))
		if err != nil {
			return nil, err
		}
		defer f.Close()

		data := make([]byte, entry.Size)
		if _, err := io.ReadFull(io.NewSectionReader(f, entry.Offset, entry.Size), data); err != nil {
			return nil, err
		}
		return data, nil
	}
	return nil, fmt.Errorf("file %q not found in bag", relPath)
}

func FindFileEntry(m *Manifest, relPath string) (*FileEntry, bool) {
	if m == nil {
		return nil, false
	}
	target := strings.TrimPrefix(filepath.ToSlash(relPath), "/")
	for i := range m.Files {
		if m.Files[i].Path == target {
			return &m.Files[i], true
		}
	}
	return nil, false
}

func IsValidBagID(id string) bool {
	if len(id) != 64 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func collectFiles(srcAbs, outAbs string, includeDotfiles bool) ([]scannedFile, error) {
	var files []scannedFile
	outPrefix := outAbs + string(os.PathSeparator)

	err := filepath.WalkDir(srcAbs, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == srcAbs {
			return nil
		}
		if path == outAbs || strings.HasPrefix(path, outPrefix) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		name := d.Name()
		if name == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !includeDotfiles && strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}

		rel, err := filepath.Rel(srcAbs, path)
		if err != nil {
			return err
		}
		files = append(files, scannedFile{
			relPath: filepath.ToSlash(rel),
			absPath: path,
			size:    info.Size(),
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk source directory: %w", err)
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].relPath < files[j].relPath
	})
	return files, nil
}

func encodeCanonicalHeader(chunkSize int64, routing RoutingConfig, files []FileEntry) ([]byte, [32]byte, error) {
	hdr := canonicalHeader{
		Version:   FormatVersion,
		ChunkSize: chunkSize,
		Routing:   routing,
		Files:     files,
	}
	raw, err := json.Marshal(hdr)
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("marshal canonical header: %w", err)
	}
	return raw, sha256.Sum256(raw), nil
}

// Deterministic torrent info preimage mirroring TON Storage metadata commitment.
func computeBagID(chunkSize, totalSize, chunkCount int64, rootHash [32]byte, headerSize int64, headerHash [32]byte, description string) [32]byte {
	var buf bytes.Buffer
	buf.WriteString(FormatVersion)

	var u64 [8]byte
	binary.BigEndian.PutUint64(u64[:], uint64(chunkSize))
	buf.Write(u64[:])
	binary.BigEndian.PutUint64(u64[:], uint64(totalSize))
	buf.Write(u64[:])
	binary.BigEndian.PutUint64(u64[:], uint64(chunkCount))
	buf.Write(u64[:])
	buf.Write(rootHash[:])
	binary.BigEndian.PutUint64(u64[:], uint64(headerSize))
	buf.Write(u64[:])
	buf.Write(headerHash[:])

	var u32 [4]byte
	binary.BigEndian.PutUint32(u32[:], uint32(len(description)))
	buf.Write(u32[:])
	buf.WriteString(description)

	return sha256.Sum256(buf.Bytes())
}

type chunkHasher struct {
	chunkSize int64
	buf       []byte
	hashes    [][32]byte
}

func newChunkHasher(chunkSize int64) *chunkHasher {
	return &chunkHasher{
		chunkSize: chunkSize,
		buf:       make([]byte, 0, chunkSize),
	}
}

func (c *chunkHasher) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		need := int(c.chunkSize) - len(c.buf)
		take := len(p)
		if take > need {
			take = need
		}
		c.buf = append(c.buf, p[:take]...)
		p = p[take:]
		if int64(len(c.buf)) == c.chunkSize {
			c.hashes = append(c.hashes, HashChunk(c.buf))
			c.buf = c.buf[:0]
		}
	}
	return total, nil
}

func (c *chunkHasher) Finalize() [][32]byte {
	if len(c.buf) > 0 {
		c.hashes = append(c.hashes, HashChunk(c.buf))
		c.buf = c.buf[:0]
	}
	return c.hashes
}

func parseRedirects(raw []byte) []RedirectRule {
	var rules []RedirectRule
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		status := 301
		if len(fields) >= 3 {
			rawStatus := strings.TrimSuffix(fields[2], "!")
			if n, err := strconv.Atoi(rawStatus); err == nil && n >= 200 && n < 600 {
				status = n
			}
		}
		rules = append(rules, RedirectRule{
			From:   fields[0],
			To:     fields[1],
			Status: status,
		})
	}
	return rules
}

func hasCatchAllRedirect(rules []RedirectRule) bool {
	for _, r := range rules {
		if r.From == "/*" {
			return true
		}
	}
	return false
}

var builtinMIMETypes = map[string]string{
	".html":        "text/html; charset=utf-8",
	".htm":         "text/html; charset=utf-8",
	".css":         "text/css; charset=utf-8",
	".js":          "text/javascript; charset=utf-8",
	".mjs":         "text/javascript; charset=utf-8",
	".json":        "application/json",
	".map":         "application/json",
	".webmanifest": "application/manifest+json",
	".svg":         "image/svg+xml",
	".png":         "image/png",
	".jpg":         "image/jpeg",
	".jpeg":        "image/jpeg",
	".gif":         "image/gif",
	".webp":        "image/webp",
	".ico":         "image/x-icon",
	".woff":        "font/woff",
	".woff2":       "font/woff2",
	".ttf":         "font/ttf",
	".wasm":        "application/wasm",
	".txt":         "text/plain; charset=utf-8",
	".xml":         "application/xml; charset=utf-8",
}

func detectMIME(relPath string) string {
	ext := strings.ToLower(filepath.Ext(relPath))
	if mt, ok := builtinMIMETypes[ext]; ok {
		return mt
	}
	if ext != "" {
		if mt := mime.TypeByExtension(ext); mt != "" {
			return mt
		}
	}
	return "application/octet-stream"
}
