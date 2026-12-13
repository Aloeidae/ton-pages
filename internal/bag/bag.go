package bag

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/xssnick/tonutils-go/tl"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-storage/storage"
)

const (
	DefaultChunkSize      int64 = 128 * 1024
	MaxChunkSize          int64 = 8 * 1024 * 1024
	FormatVersion               = "ton-storage-v1"
	ManifestFileName            = "manifest.json"
	TorrentInfoFileName         = "torrent.info.boc"
	TorrentHeaderFileName       = "torrent.header.tl"
	FilesDirName                = "files"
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
	Version       string        `json:"version"`
	BagID         string        `json:"bag_id"`
	ChunkSize     int64         `json:"chunk_size"`
	TotalSize     int64         `json:"total_size"`
	DataSize      int64         `json:"data_size"`
	ChunkCount    int64         `json:"chunk_count"`
	RootHash      string        `json:"root_hash"`
	HeaderSize    int64         `json:"header_size"`
	HeaderHash    string        `json:"header_hash"`
	InfoBOCBase64 string        `json:"info_boc_base64"`
	Description   string        `json:"description,omitempty"`
	Routing       RoutingConfig `json:"routing"`
	Files         []FileEntry   `json:"files"`
	ChunkHashes   []string      `json:"chunk_hashes"`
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

type localFileRef struct {
	name string
	path string
	size uint64
}

func (f localFileRef) GetName() string { return f.name }
func (f localFileRef) GetSize() uint64 { return f.size }

func (f localFileRef) CreateReader() (io.ReaderAt, func() error, error) {
	fl, err := os.Open(f.path)
	if err != nil {
		return nil, nil, err
	}
	return fl, fl.Close, nil
}

type memBagStorage struct {
	mu              sync.RWMutex
	forcedPieceSize uint32
	pieces          map[uint32]*storage.PieceInfo
	activeFiles     []uint32
}

func newMemBagStorage(pieceSize uint32) *memBagStorage {
	return &memBagStorage{
		forcedPieceSize: pieceSize,
		pieces:          make(map[uint32]*storage.PieceInfo),
	}
}

func (m *memBagStorage) GetFS() storage.FS                              { return nil }
func (m *memBagStorage) GetAll() []*storage.Torrent                     { return nil }
func (m *memBagStorage) GetTorrentByOverlay([]byte) *storage.Torrent    { return nil }
func (m *memBagStorage) SetTorrent(*storage.Torrent) error              { return nil }
func (m *memBagStorage) UpdateUploadStats([]byte, uint64) error         { return nil }
func (m *memBagStorage) VerifyOnStartup() bool                          { return false }
func (m *memBagStorage) GetForcedPieceSize() uint32                     { return m.forcedPieceSize }

func (m *memBagStorage) SetActiveFiles(_ []byte, ids []uint32) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.activeFiles = append([]uint32(nil), ids...)
	return nil
}

func (m *memBagStorage) GetActiveFiles(_ []byte) ([]uint32, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]uint32(nil), m.activeFiles...), nil
}

func (m *memBagStorage) SetPiece(_ []byte, id uint32, p *storage.PieceInfo) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pieces[id] = p
	return nil
}

func (m *memBagStorage) GetPiece(_ []byte, id uint32) (*storage.PieceInfo, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.pieces[id]
	if !ok {
		return nil, fmt.Errorf("piece %d not found", id)
	}
	return p, nil
}

func (m *memBagStorage) RemovePiece(_ []byte, id uint32) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.pieces, id)
	return nil
}

func (m *memBagStorage) PiecesMask(_ []byte, num uint32) []byte {
	m.mu.RLock()
	defer m.mu.RUnlock()
	n := (num + 7) / 8
	mask := make([]byte, n)
	for id := range m.pieces {
		if id < num {
			mask[id/8] |= 1 << (id % 8)
		}
	}
	return mask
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

	filesRoot := filepath.Join(outAbs, FilesDirName)
	if err := os.RemoveAll(filesRoot); err != nil {
		return nil, fmt.Errorf("clean files directory: %w", err)
	}
	if err := os.MkdirAll(filesRoot, 0o755); err != nil {
		return nil, fmt.Errorf("create files directory: %w", err)
	}

	files := make([]FileEntry, 0, len(scanned))
	refs := make([]storage.FileRef, 0, len(scanned))
	var dataOffset int64
	var redirects []RedirectRule
	hasIndexHTML := false

	for _, sf := range scanned {
		if sf.relPath == "index.html" {
			hasIndexHTML = true
		}

		dstPath := filepath.Join(filesRoot, filepath.FromSlash(sf.relPath))
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			return nil, fmt.Errorf("create parent dir for %q: %w", sf.relPath, err)
		}

		written, fileSHA, redirectRaw, err := copyAndHashFile(sf.absPath, dstPath, sf.relPath == "_redirects")
		if err != nil {
			return nil, fmt.Errorf("copy %q: %w", sf.relPath, err)
		}
		if sf.relPath == "_redirects" {
			redirects = parseRedirects(redirectRaw)
		}

		files = append(files, FileEntry{
			Path:     sf.relPath,
			Size:     written,
			Offset:   dataOffset,
			SHA256:   hex.EncodeToString(fileSHA[:]),
			MIMEType: detectMIME(sf.relPath),
		})
		refs = append(refs, localFileRef{
			name: sf.relPath,
			path: dstPath,
			size: uint64(written),
		})
		dataOffset += written
	}

	memDB := newMemBagStorage(uint32(chunkSize))
	initialHeader := &storage.TorrentHeader{
		DirNameSize: 0,
		DirName:     []byte{},
	}
	torrent, err := storage.CreateTorrentWithInitialHeader(
		context.Background(),
		filesRoot,
		opts.Description,
		initialHeader,
		memDB,
		nil,
		refs,
		nil,
		false,
	)
	if err != nil {
		return nil, fmt.Errorf("create ton storage torrent: %w", err)
	}

	headerBytes, err := tl.Serialize(torrent.Header, true)
	if err != nil {
		return nil, fmt.Errorf("serialize torrent header: %w", err)
	}
	infoCell, err := tlb.ToCell(torrent.Info)
	if err != nil {
		return nil, fmt.Errorf("serialize torrent info cell: %w", err)
	}
	infoBOC := infoCell.ToBOC()

	chunkHashes, err := hashStreamPieces(headerBytes, filesRoot, files, chunkSize)
	if err != nil {
		return nil, fmt.Errorf("compute piece hashes: %w", err)
	}
	chunkHexes := make([]string, len(chunkHashes))
	for i, h := range chunkHashes {
		chunkHexes[i] = hex.EncodeToString(h[:])
	}

	routing := RoutingConfig{
		SPA:       opts.SPA,
		Redirects: redirects,
	}
	if opts.SPA && hasIndexHTML && !hasCatchAllRedirect(redirects) {
		routing.Fallback = "index.html"
	}

	manifest := &Manifest{
		Version:       FormatVersion,
		BagID:         hex.EncodeToString(torrent.BagID),
		ChunkSize:     int64(torrent.Info.PieceSize),
		TotalSize:     int64(torrent.Info.FileSize),
		DataSize:      dataOffset,
		ChunkCount:    int64(torrent.Info.PiecesNum()),
		RootHash:      hex.EncodeToString(torrent.Info.RootHash),
		HeaderSize:    int64(torrent.Info.HeaderSize),
		HeaderHash:    hex.EncodeToString(torrent.Info.HeaderHash),
		InfoBOCBase64: base64.StdEncoding.EncodeToString(infoBOC),
		Description:   opts.Description,
		Routing:       routing,
		Files:         files,
		ChunkHashes:   chunkHexes,
	}

	if err := os.WriteFile(filepath.Join(outAbs, TorrentInfoFileName), infoBOC, 0o644); err != nil {
		return nil, fmt.Errorf("write torrent info boc: %w", err)
	}
	if err := os.WriteFile(filepath.Join(outAbs, TorrentHeaderFileName), headerBytes, 0o644); err != nil {
		return nil, fmt.Errorf("write torrent header: %w", err)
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

func LoadTorrentInfo(bagDir string) (*storage.TorrentInfo, *cell.Cell, error) {
	raw, err := os.ReadFile(filepath.Join(bagDir, TorrentInfoFileName))
	if err != nil {
		return nil, nil, fmt.Errorf("read torrent info boc: %w", err)
	}
	c, err := cell.FromBOC(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("parse torrent info boc: %w", err)
	}
	slice, err := c.BeginParse()
	if err != nil {
		return nil, nil, fmt.Errorf("begin parse torrent info cell: %w", err)
	}
	var ti storage.TorrentInfo
	if err := tlb.LoadFromCell(&ti, slice); err != nil {
		return nil, nil, fmt.Errorf("decode torrent info cell: %w", err)
	}
	return &ti, c, nil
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

	ti, infoCell, err := LoadTorrentInfo(resolvedDir)
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		return res, errors.New(strings.Join(res.Errors, "; "))
	}

	infoBagID := hex.EncodeToString(infoCell.Hash())
	if !strings.EqualFold(infoBagID, m.BagID) {
		res.Errors = append(res.Errors, fmt.Sprintf("torrent.info.boc bag_id mismatch: got %s, want %s", infoBagID, m.BagID))
	}
	if int64(ti.PieceSize) != m.ChunkSize {
		res.Errors = append(res.Errors, fmt.Sprintf("piece size mismatch: boc=%d, manifest=%d", ti.PieceSize, m.ChunkSize))
	}
	if int64(ti.FileSize) != m.TotalSize {
		res.Errors = append(res.Errors, fmt.Sprintf("total size mismatch: boc=%d, manifest=%d", ti.FileSize, m.TotalSize))
	}
	if int64(ti.HeaderSize) != m.HeaderSize {
		res.Errors = append(res.Errors, fmt.Sprintf("header size mismatch: boc=%d, manifest=%d", ti.HeaderSize, m.HeaderSize))
	}
	if !strings.EqualFold(hex.EncodeToString(ti.HeaderHash), m.HeaderHash) {
		res.Errors = append(res.Errors, fmt.Sprintf("header hash mismatch: boc=%x, manifest=%s", ti.HeaderHash, m.HeaderHash))
	}
	if !strings.EqualFold(hex.EncodeToString(ti.RootHash), m.RootHash) {
		res.Errors = append(res.Errors, fmt.Sprintf("root hash mismatch: boc=%x, manifest=%s", ti.RootHash, m.RootHash))
	}

	headerRaw, err := os.ReadFile(filepath.Join(resolvedDir, TorrentHeaderFileName))
	if err != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("read torrent header: %v", err))
		return res, errors.New(strings.Join(res.Errors, "; "))
	}
	var hdr storage.TorrentHeader
	if _, err := tl.Parse(&hdr, headerRaw, true); err != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("parse torrent header: %v", err))
		return res, errors.New(strings.Join(res.Errors, "; "))
	}
	hdrSum := sha256.Sum256(headerRaw)
	if !bytes.Equal(hdrSum[:], ti.HeaderHash) {
		res.Errors = append(res.Errors, fmt.Sprintf("torrent header sha256 mismatch: got %x, want %x", hdrSum, ti.HeaderHash))
	}
	if uint64(len(headerRaw)) != ti.HeaderSize {
		res.Errors = append(res.Errors, fmt.Sprintf("torrent header size mismatch: got %d, want %d", len(headerRaw), ti.HeaderSize))
	}

	filesRoot := filepath.Join(resolvedDir, FilesDirName)
	refs := make([]storage.FileRef, 0, len(m.Files))
	var expectedOffset int64
	for _, entry := range m.Files {
		if entry.Offset != expectedOffset {
			res.Errors = append(res.Errors, fmt.Sprintf("file %q offset mismatch: got %d, want %d", entry.Path, entry.Offset, expectedOffset))
		}
		filePath, err := safeJoin(filesRoot, entry.Path)
		if err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("unsafe file path %q: %v", entry.Path, err))
			continue
		}
		fi, err := os.Stat(filePath)
		if err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("stat file %q: %v", entry.Path, err))
			continue
		}
		if fi.Size() != entry.Size {
			res.Errors = append(res.Errors, fmt.Sprintf("file %q size mismatch: got %d, want %d", entry.Path, fi.Size(), entry.Size))
		}
		gotSHA, err := sha256File(filePath)
		if err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("hash file %q: %v", entry.Path, err))
			continue
		}
		if hex.EncodeToString(gotSHA[:]) != entry.SHA256 {
			res.Errors = append(res.Errors, fmt.Sprintf("file %q sha256 mismatch", entry.Path))
		}
		refs = append(refs, localFileRef{
			name: entry.Path,
			path: filePath,
			size: uint64(fi.Size()),
		})
		res.CheckedFiles++
		expectedOffset += entry.Size
	}

	if len(refs) == 0 {
		res.Errors = append(res.Errors, "no readable files in bag")
		return res, errors.New(strings.Join(res.Errors, "; "))
	}

	memDB := newMemBagStorage(ti.PieceSize)
	rebuilt, err := storage.CreateTorrentWithInitialHeader(
		context.Background(),
		filesRoot,
		ti.Description.Value,
		&storage.TorrentHeader{DirNameSize: 0, DirName: []byte{}},
		memDB,
		nil,
		refs,
		nil,
		false,
	)
	if err != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("rebuild ton storage torrent: %v", err))
		return res, errors.New(strings.Join(res.Errors, "; "))
	}

	res.ComputedBagID = hex.EncodeToString(rebuilt.BagID)
	if !strings.EqualFold(res.ComputedBagID, m.BagID) {
		res.Errors = append(res.Errors, fmt.Sprintf("bag_id mismatch: got %s, want %s", res.ComputedBagID, m.BagID))
	}
	if !bytes.Equal(rebuilt.Info.RootHash, ti.RootHash) {
		res.Errors = append(res.Errors, fmt.Sprintf("merkle root mismatch: got %x, want %x", rebuilt.Info.RootHash, ti.RootHash))
	}

	// Verify every piece against the TON Storage Merkle root using real TON cell Merkle proofs.
	piecesNum := rebuilt.Info.PiecesNum()
	var checkedPieces int64
	streamErr := streamPieces(headerRaw, filesRoot, m.Files, int64(ti.PieceSize), func(i int, pieceData []byte) error {
		checkedPieces++
		gotHash := HashPiece(pieceData)
		if i < len(m.ChunkHashes) && hex.EncodeToString(gotHash[:]) != m.ChunkHashes[i] {
			res.Errors = append(res.Errors, fmt.Sprintf("chunk %d hash mismatch", i))
		}
		if uint32(i) < piecesNum {
			pInfo, pErr := memDB.GetPiece(rebuilt.BagID, uint32(i))
			if pErr != nil {
				res.Errors = append(res.Errors, fmt.Sprintf("missing merkle proof for piece %d: %v", i, pErr))
				return nil
			}
			proofCell, cErr := cell.FromBOC(pInfo.Proof)
			if cErr != nil {
				res.Errors = append(res.Errors, fmt.Sprintf("parse merkle proof for piece %d: %v", i, cErr))
				return nil
			}
			if vErr := VerifyTONMerkleProof(ti.RootHash, proofCell, uint32(i), piecesNum, pieceData); vErr != nil {
				res.Errors = append(res.Errors, fmt.Sprintf("piece %d proof failed: %v", i, vErr))
			}
		}
		return nil
	})
	if streamErr != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("read bag pieces: %v", streamErr))
	} else {
		res.CheckedChunks = checkedPieces
		if checkedPieces != m.ChunkCount {
			res.Errors = append(res.Errors, fmt.Sprintf("chunk count mismatch: got %d, want %d", checkedPieces, m.ChunkCount))
		}
		if int(checkedPieces) != len(m.ChunkHashes) {
			res.Errors = append(res.Errors, fmt.Sprintf("chunk hash list mismatch: got %d, want %d", checkedPieces, len(m.ChunkHashes)))
		}
	}

	res.Valid = len(res.Errors) == 0
	if !res.Valid {
		return res, errors.New(strings.Join(res.Errors, "; "))
	}
	return res, nil
}

// ReadBundleBytes returns the exact TON Storage byte stream (header || files) for gateway upload or hashing.
func ReadBundleBytes(bagDir string) ([]byte, error) {
	m, resolvedDir, err := LoadManifest(bagDir)
	if err != nil {
		return nil, err
	}
	headerRaw, err := os.ReadFile(filepath.Join(resolvedDir, TorrentHeaderFileName))
	if err != nil {
		return nil, fmt.Errorf("read torrent header: %w", err)
	}
	var buf bytes.Buffer
	buf.Grow(len(headerRaw) + int(m.DataSize))
	buf.Write(headerRaw)

	filesRoot := filepath.Join(resolvedDir, FilesDirName)
	for _, entry := range m.Files {
		filePath, err := safeJoin(filesRoot, entry.Path)
		if err != nil {
			return nil, err
		}
		f, err := os.Open(filePath)
		if err != nil {
			return nil, err
		}
		_, copyErr := io.Copy(&buf, f)
		closeErr := f.Close()
		if copyErr != nil {
			return nil, copyErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
	}
	return buf.Bytes(), nil
}

func ExtractFile(bagDir, relPath string) ([]byte, error) {
	m, resolvedDir, err := LoadManifest(bagDir)
	if err != nil {
		return nil, err
	}
	target := strings.TrimPrefix(filepath.ToSlash(relPath), "/")
	if _, ok := FindFileEntry(m, target); !ok {
		return nil, fmt.Errorf("file %q not found in bag", relPath)
	}
	filePath, err := safeJoin(filepath.Join(resolvedDir, FilesDirName), target)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(filePath)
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

func copyAndHashFile(srcPath, dstPath string, captureBytes bool) (int64, [32]byte, []byte, error) {
	src, err := os.Open(srcPath)
	if err != nil {
		return 0, [32]byte{}, nil, err
	}
	defer src.Close()

	dst, err := os.Create(dstPath)
	if err != nil {
		return 0, [32]byte{}, nil, err
	}

	h := sha256.New()
	var captured bytes.Buffer
	writers := []io.Writer{dst, h}
	if captureBytes {
		writers = append(writers, &captured)
	}

	written, copyErr := io.Copy(io.MultiWriter(writers...), src)
	closeErr := dst.Close()
	if copyErr != nil {
		return 0, [32]byte{}, nil, copyErr
	}
	if closeErr != nil {
		return 0, [32]byte{}, nil, closeErr
	}

	var sum [32]byte
	h.Sum(sum[:0])
	return written, sum, captured.Bytes(), nil
}

func sha256File(path string) ([32]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return [32]byte{}, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return [32]byte{}, err
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, nil
}

func hashStreamPieces(headerBytes []byte, filesRoot string, files []FileEntry, pieceSize int64) ([][32]byte, error) {
	var out [][32]byte
	err := streamPieces(headerBytes, filesRoot, files, pieceSize, func(_ int, piece []byte) error {
		out = append(out, HashPiece(piece))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// streamPieces reads header || files one piece at a time to keep memory O(pieceSize).
func streamPieces(headerBytes []byte, filesRoot string, files []FileEntry, pieceSize int64, fn func(index int, piece []byte) error) error {
	if pieceSize <= 0 {
		return errors.New("piece size must be positive")
	}

	cur := make([]byte, 0, pieceSize)
	buf := make([]byte, 32*1024)
	pieceIdx := 0

	feed := func(r io.Reader) error {
		for {
			n, err := r.Read(buf)
			if n > 0 {
				data := buf[:n]
				for len(data) > 0 {
					need := int(pieceSize) - len(cur)
					take := len(data)
					if take > need {
						take = need
					}
					cur = append(cur, data[:take]...)
					data = data[take:]
					if int64(len(cur)) == pieceSize {
						if cbErr := fn(pieceIdx, cur); cbErr != nil {
							return cbErr
						}
						pieceIdx++
						cur = cur[:0]
					}
				}
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}

	if err := feed(bytes.NewReader(headerBytes)); err != nil {
		return err
	}
	for _, entry := range files {
		filePath, err := safeJoin(filesRoot, entry.Path)
		if err != nil {
			return err
		}
		f, err := os.Open(filePath)
		if err != nil {
			return err
		}
		feedErr := feed(f)
		closeErr := f.Close()
		if feedErr != nil {
			return feedErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	if len(cur) > 0 {
		if cbErr := fn(pieceIdx, cur); cbErr != nil {
			return cbErr
		}
	}
	return nil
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

func isPathWithin(path, base string) bool {
	p := filepath.Clean(path)
	b := filepath.Clean(base)
	prefix := b + string(os.PathSeparator)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(p, b) || (len(p) >= len(prefix) && strings.EqualFold(p[:len(prefix)], prefix))
	}
	return p == b || strings.HasPrefix(p, prefix)
}

func collectFiles(srcAbs, outAbs string, includeDotfiles bool) ([]scannedFile, error) {
	var files []scannedFile

	err := filepath.WalkDir(srcAbs, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == srcAbs {
			return nil
		}
		if isPathWithin(path, outAbs) {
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
