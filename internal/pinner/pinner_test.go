package pinner

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-storage-provider/pkg/contract"
	"github.com/xssnick/tonutils-storage-provider/pkg/transport"

	"github.com/Aloeidae/ton-pages/internal/bag"
	"github.com/Aloeidae/ton-pages/internal/dns"
)

func buildTestBag(t *testing.T) (*bag.Manifest, string) {
	t.Helper()
	src := t.TempDir()
	out := filepath.Join(t.TempDir(), "bag")
	if err := os.WriteFile(filepath.Join(src, "index.html"), []byte("<h1>hello ton</h1>"), 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}
	m, err := bag.Pack(bag.PackOptions{SourceDir: src, OutDir: out})
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	return m, out
}

func TestPinPriceFilteringAndBackupSpillover(t *testing.T) {
	m, bagDir := buildTestBag(t)

	pCheapFail := NewMockProvider("p-fail", 100_000)
	pCheapFail.SetFailUpload(true)
	defer pCheapFail.Close()

	pGood1 := NewMockProvider("p-good-1", 200_000)
	defer pGood1.Close()

	pGood2 := NewMockProvider("p-good-2", 300_000)
	defer pGood2.Close()

	pExpensive := NewMockProvider("p-expensive", 5_000_000)
	defer pExpensive.Close()

	pUnhealthy := NewMockProvider("p-down", 50_000)
	pUnhealthy.SetHealthy(false)
	defer pUnhealthy.Close()

	client := NewClient(5 * time.Second)
	res, err := client.Pin(context.Background(), PinOptions{
		BagID:           m.BagID,
		BagDir:          bagDir,
		TotalSize:       m.TotalSize,
		ChunkCount:      m.ChunkCount,
		HeaderHash:      m.HeaderHash,
		Providers:       []string{pCheapFail.URL(), pGood1.URL(), pGood2.URL(), pExpensive.URL(), pUnhealthy.URL()},
		Replicas:        2,
		MaxPriceNanoton: 20_000_000,
		LeaseDays:       30,
	})
	if err != nil {
		t.Fatalf("pin failed: %v", err)
	}
	if res.Mode != ModeHTTPGateway {
		t.Fatalf("expected http-gateway mode, got %q", res.Mode)
	}
	if len(res.Leases) != 2 {
		t.Fatalf("expected 2 leases, got %d", len(res.Leases))
	}
	if len(res.Failures) != 1 {
		t.Fatalf("expected 1 spillover failure, got %d", len(res.Failures))
	}
	if !pGood1.HasBag(m.BagID) || !pGood2.HasBag(m.BagID) {
		t.Fatalf("expected both healthy affordable providers to hold bag")
	}
	if pExpensive.HasBag(m.BagID) {
		t.Fatalf("expensive provider should have been filtered out")
	}
}

func TestPinTONStorageProvidersAndContractPayload(t *testing.T) {
	m, bagDir := buildTestBag(t)

	kCheap1 := strings.Repeat("11", 32)
	kCheap2 := strings.Repeat("22", 32)
	kExpensive := strings.Repeat("33", 32)
	kDown := strings.Repeat("44", 32)
	ownerAddr := "EQCD39VS5jcptHL8vMjEXrzGaRcCVYto7HUn4bpAOg8xqB2N"

	mockTr := NewMockTONProviderTransport()
	mockTr.Rates[kCheap1] = &transport.StorageRatesResponse{
		Available:        true,
		RatePerMBDay:     big.NewInt(1_000_000).Bytes(),
		MinBounty:        big.NewInt(500_000).Bytes(),
		SpaceAvailableMB: 1024,
		MinSpan:          3600,
		MaxSpan:          86400,
	}
	mockTr.Rates[kCheap2] = &transport.StorageRatesResponse{
		Available:        true,
		RatePerMBDay:     big.NewInt(2_000_000).Bytes(),
		MinBounty:        big.NewInt(1_000_000).Bytes(),
		SpaceAvailableMB: 1024,
		MinSpan:          3600,
		MaxSpan:          86400,
	}
	mockTr.Rates[kExpensive] = &transport.StorageRatesResponse{
		Available:        true,
		RatePerMBDay:     big.NewInt(500_000_000).Bytes(),
		MinBounty:        big.NewInt(500_000_000).Bytes(),
		SpaceAvailableMB: 1024,
		MinSpan:          3600,
		MaxSpan:          86400,
	}
	mockTr.Rates[kDown] = &transport.StorageRatesResponse{
		Available: false,
	}

	client := NewClient(5 * time.Second)
	client.TONTransport = mockTr

	res, err := client.Pin(context.Background(), PinOptions{
		BagID:           m.BagID,
		BagDir:          bagDir,
		RootHash:        m.RootHash,
		PieceSize:       m.ChunkSize,
		TotalSize:       m.TotalSize,
		ChunkCount:      m.ChunkCount,
		Providers:       []string{"provider:" + kExpensive, kCheap2, kDown, kCheap1},
		Replicas:        2,
		MaxPriceNanoton: 500_000_000,
		LeaseDays:       30,
		OwnerAddress:    ownerAddr,
	})
	if err != nil {
		t.Fatalf("TON provider pin failed: %v", err)
	}
	if res.Mode != ModeTONProvider {
		t.Fatalf("expected ton-storage-provider mode, got %q", res.Mode)
	}
	if len(res.Leases) != 2 {
		t.Fatalf("expected 2 leases, got %d", len(res.Leases))
	}
	if res.StorageContract == nil {
		t.Fatalf("expected StorageContract payload")
	}

	sc := res.StorageContract
	if _, err := dns.ValidateTONAddress(sc.ContractAddress); err != nil {
		t.Fatalf("invalid generated storage contract address %q: %v", sc.ContractAddress, err)
	}
	if sc.OpCodeHex != "0x3dc680ae" {
		t.Fatalf("unexpected storage contract op: %s", sc.OpCodeHex)
	}

	bodyRaw, err := hex.DecodeString(sc.BodyBOCHex)
	if err != nil || !dns.VerifyBOCCRC32C(bodyRaw) {
		t.Fatalf("invalid storage contract body boc: %v", err)
	}
	bodyCell, err := cell.FromBOC(bodyRaw)
	if err != nil {
		t.Fatalf("parse body cell: %v", err)
	}
	bs, err := bodyCell.BeginParse()
	if err != nil {
		t.Fatalf("begin parse body cell: %v", err)
	}
	op, err := bs.LoadUInt(32)
	if err != nil || op != uint64(OpModifyStorageProviders) {
		t.Fatalf("unexpected body op: 0x%x err=%v", op, err)
	}

	siRaw, err := hex.DecodeString(sc.StateInitBOCHex)
	if err != nil || !dns.VerifyBOCCRC32C(siRaw) {
		t.Fatalf("invalid storage contract state init boc: %v", err)
	}

	parsedLink, err := url.Parse(sc.TonTransferLink)
	if err != nil {
		t.Fatalf("parse ton transfer link: %v", err)
	}
	if parsedLink.Scheme != "ton" || parsedLink.Host != "transfer" {
		t.Fatalf("unexpected ton link: %s", sc.TonTransferLink)
	}
	if _, err := base64.RawURLEncoding.DecodeString(parsedLink.Query().Get("bin")); err != nil {
		t.Fatalf("invalid bin param: %v", err)
	}
	if _, err := base64.RawURLEncoding.DecodeString(parsedLink.Query().Get("init")); err != nil {
		t.Fatalf("invalid init param: %v", err)
	}
	if sc.TonConnectMessage.StateInit == "" || sc.TonConnectMessage.Payload == "" {
		t.Fatalf("expected tonconnect message payload and stateInit")
	}

	// Build a genuine TON Merkle proof for piece 0 and verify status check passes with valid proof
	// and rejects corrupted proof.
	pieceHashBytes, _ := hex.DecodeString(m.ChunkHashes[0])
	var pieceHash [32]byte
	copy(pieceHash[:], pieceHashBytes)
	merkleRootCell, err := bag.BuildTONMerkleTree([][32]byte{pieceHash})
	if err != nil {
		t.Fatalf("build merkle tree: %v", err)
	}
	proofCell, err := bag.CreateTONMerkleProof(merkleRootCell, 0, 1)
	if err != nil {
		t.Fatalf("create merkle proof: %v", err)
	}
	proofBOC := proofCell.ToBOC()

	mockTr.Storage[kCheap1] = &transport.StorageResponse{
		Status:     "active",
		Downloaded: uint64(m.TotalSize),
		Proof:      proofBOC,
	}
	mockTr.Storage[kCheap2] = &transport.StorageResponse{
		Status:     "active",
		Downloaded: uint64(m.TotalSize),
		Proof:      proofBOC,
	}

	st := NewState()
	st.UpsertBagMeta(m.BagID, "app.ton", m.RootHash, m.ChunkSize, m.TotalSize, m.ChunkCount, res.Leases, time.Now().UTC().Unix())
	report := client.CheckStatus(context.Background(), st, StatusOptions{
		MinReplicas: 2,
		RenewBefore: 72 * time.Hour,
	})
	if !report.Healthy || report.HealthyBags != 1 {
		t.Fatalf("expected healthy TON provider status with valid proof, got %+v", report)
	}

	// Corrupt proof on second provider -> must be marked untrusted and degraded.
	mockTr.Storage[kCheap2] = &transport.StorageResponse{
		Status:     "active",
		Downloaded: uint64(m.TotalSize),
		Proof:      []byte{0x01, 0x02, 0x03},
	}
	badReport := client.CheckStatus(context.Background(), st, StatusOptions{
		MinReplicas: 2,
		RenewBefore: 72 * time.Hour,
	})
	if badReport.Healthy || badReport.DegradedBags != 1 {
		t.Fatalf("expected degraded status on invalid storage proof, got %+v", badReport)
	}
}

func TestPinDryRunAndQuorumErrors(t *testing.T) {
	m, bagDir := buildTestBag(t)

	p1 := NewMockProvider("p1", 100_000)
	defer p1.Close()
	p2 := NewMockProvider("p2", 200_000)
	defer p2.Close()

	client := NewClient(5 * time.Second)
	dryRes, err := client.Pin(context.Background(), PinOptions{
		BagID:     m.BagID,
		BagDir:    bagDir,
		TotalSize: m.TotalSize,
		Providers: []string{p2.URL(), p1.URL()},
		Replicas:  2,
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("dry-run pin failed: %v", err)
	}
	if !dryRes.DryRun || len(dryRes.Selected) != 2 {
		t.Fatalf("unexpected dry-run result: %+v", dryRes)
	}
	if dryRes.Selected[0] != p1.URL() {
		t.Fatalf("expected cheapest provider first, got %v", dryRes.Selected)
	}
	if p1.HasBag(m.BagID) || p2.HasBag(m.BagID) {
		t.Fatalf("dry-run should not upload bag")
	}

	pTamper := NewMockProvider("p-tamper", 100_000)
	pTamper.TamperBagID = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	defer pTamper.Close()

	_, err = client.Pin(context.Background(), PinOptions{
		BagID:     m.BagID,
		BagDir:    bagDir,
		TotalSize: m.TotalSize,
		Providers: []string{p1.URL(), pTamper.URL()},
		Replicas:  2,
	})
	if err == nil {
		t.Fatalf("expected quorum error when provider returns mismatched bag_id")
	}
}

func TestStateAndStatusHealthChecks(t *testing.T) {
	m, bagDir := buildTestBag(t)

	p1 := NewMockProvider("p1", 100_000)
	defer p1.Close()
	p2 := NewMockProvider("p2", 100_000)
	defer p2.Close()

	client := NewClient(5 * time.Second)
	res, err := client.Pin(context.Background(), PinOptions{
		BagID:      m.BagID,
		BagDir:     bagDir,
		TotalSize:  m.TotalSize,
		ChunkCount: m.ChunkCount,
		Providers:  []string{p1.URL(), p2.URL()},
		Replicas:   2,
		LeaseDays:  30,
	})
	if err != nil {
		t.Fatalf("pin: %v", err)
	}

	statePath := filepath.Join(t.TempDir(), "state.json")
	st := NewState()
	st.UpsertBag(m.BagID, "app.ton", m.TotalSize, m.ChunkCount, res.Leases, time.Now().UTC().Unix())
	if err := SaveState(statePath, st); err != nil {
		t.Fatalf("save state: %v", err)
	}

	loaded, err := LoadState(statePath)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}

	report := client.CheckStatus(context.Background(), loaded, StatusOptions{
		MinReplicas: 2,
		RenewBefore: 72 * time.Hour,
	})
	if !report.Healthy || report.HealthyBags != 1 || report.DegradedBags != 0 {
		t.Fatalf("expected healthy status, got %+v", report)
	}

	p2.SetBagExpiry(m.BagID, time.Now().UTC().Add(12*time.Hour).Unix())
	expiringReport := client.CheckStatus(context.Background(), loaded, StatusOptions{
		MinReplicas: 2,
		RenewBefore: 72 * time.Hour,
	})
	if expiringReport.Healthy || expiringReport.ExpiringBags != 1 {
		t.Fatalf("expected expiring lease warning, got %+v", expiringReport)
	}

	p2.SetHealthy(false)
	degradedReport := client.CheckStatus(context.Background(), loaded, StatusOptions{
		MinReplicas: 2,
		RenewBefore: 72 * time.Hour,
	})
	if degradedReport.Healthy || degradedReport.DegradedBags != 1 {
		t.Fatalf("expected degraded status when replica offline, got %+v", degradedReport)
	}
}

func TestMergeExistingOnChainStorageContractV1Providers(t *testing.T) {
	m, bagDir := buildTestBag(t)
	existingKeyHex := strings.Repeat("aa", 32)
	existingKeyBytes, _ := hex.DecodeString(existingKeyHex)
	newKeyHex := strings.Repeat("bb", 32)
	ownerAddr := "EQCD39VS5jcptHL8vMjEXrzGaRcCVYto7HUn4bpAOg8xqB2N"

	mockTr := NewMockTONProviderTransport()
	mockTr.Rates[newKeyHex] = &transport.StorageRatesResponse{
		Available:        true,
		RatePerMBDay:     big.NewInt(2_000_000).Bytes(),
		MinBounty:        big.NewInt(1_000_000).Bytes(),
		SpaceAvailableMB: 1024,
		MinSpan:          3600,
		MaxSpan:          86400,
	}

	client := NewClient(5 * time.Second)
	client.TONTransport = mockTr
	client.FetchContractProviders = func(_ context.Context, _ *address.Address, _ string) ([]contract.ProviderDataV1, error) {
		return []contract.ProviderDataV1{
			{
				Key:       existingKeyBytes,
				MaxSpan:   43200,
				RatePerMB: tlb.FromNanoTON(big.NewInt(1_500_000)),
			},
		}, nil
	}

	res, err := client.Pin(context.Background(), PinOptions{
		BagID:        m.BagID,
		BagDir:       bagDir,
		RootHash:     m.RootHash,
		PieceSize:    m.ChunkSize,
		TotalSize:    m.TotalSize,
		ChunkCount:   m.ChunkCount,
		Providers:    []string{"provider:" + newKeyHex},
		Replicas:     1,
		LeaseDays:    30,
		OwnerAddress: ownerAddr,
	})
	if err != nil {
		t.Fatalf("Pin with existing on-chain provider merge: %v", err)
	}
	if res.StorageContract == nil || len(res.StorageContract.Providers) != 2 {
		t.Fatalf("expected 2 merged providers in storage contract, got %+v", res.StorageContract)
	}
	if res.StorageContract.Providers[0].ProviderKeyHex != existingKeyHex || res.StorageContract.Providers[0].MaxSpan != 43200 {
		t.Fatalf("existing on-chain provider was not preserved: %+v", res.StorageContract.Providers[0])
	}
	if res.StorageContract.Providers[1].ProviderKeyHex != newKeyHex {
		t.Fatalf("new provider missing after merge: %+v", res.StorageContract.Providers[1])
	}
}
