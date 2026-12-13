package bag

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func HashPiece(data []byte) [32]byte {
	return sha256.Sum256(data)
}

// BuildTONMerkleTree constructs the standard TON Storage binary cell Merkle tree.
// Leaf cells hold 256-bit SHA-256 piece hashes padded with zero hashes to a power of two.
func BuildTONMerkleTree(pieceHashes [][32]byte) (*cell.Cell, error) {
	if len(pieceHashes) == 0 {
		return nil, errors.New("empty merkle tree")
	}

	_, paddedLeaves, err := merkleTreeShape(len(pieceHashes))
	if err != nil {
		return nil, err
	}

	cells := make([]*cell.Cell, paddedLeaves)
	for i := range cells {
		var h [32]byte
		if i < len(pieceHashes) {
			h = pieceHashes[i]
		}
		cells[i] = cell.BeginCell().MustStoreSlice(h[:], 256).EndCell()
	}

	for len(cells) > 1 {
		parents := make([]*cell.Cell, len(cells)/2)
		for i := range parents {
			parents[i] = cell.BeginCell().
				MustStoreRef(cells[i*2]).
				MustStoreRef(cells[i*2+1]).
				EndCell()
		}
		cells = parents
	}

	return cells[0], nil
}

func CreateTONMerkleProof(root *cell.Cell, pieceIdx, piecesNum uint32) (*cell.Cell, error) {
	if root == nil {
		return nil, errors.New("merkle root is nil")
	}
	if pieceIdx >= piecesNum {
		return nil, fmt.Errorf("piece index %d out of range [0, %d)", pieceIdx, piecesNum)
	}

	depth, _, err := merkleTreeShape(int(piecesNum))
	if err != nil {
		return nil, err
	}

	builder := cell.NewMerkleProofBuilder(root)
	cur := builder.Root()
	if _, err := cur.BeginParse(); err != nil {
		return nil, err
	}
	for bit := int(depth) - 1; bit >= 0; bit-- {
		refIdx := int((pieceIdx >> uint(bit)) & 1)
		cur, err = cur.PeekRef(refIdx)
		if err != nil {
			return nil, err
		}
		if _, err := cur.BeginParse(); err != nil {
			return nil, err
		}
	}

	return builder.CreateProof()
}

func VerifyTONMerkleProof(rootHash []byte, proofCell *cell.Cell, pieceIdx, piecesNum uint32, pieceData []byte) error {
	if proofCell == nil {
		return errors.New("proof cell is nil")
	}
	if pieceIdx >= piecesNum {
		return fmt.Errorf("piece index %d out of range [0, %d)", pieceIdx, piecesNum)
	}

	if err := cell.CheckProof(proofCell, rootHash); err != nil {
		return fmt.Errorf("merkle proof root check failed: %w", err)
	}
	unwrapped, err := cell.UnwrapProof(proofCell, rootHash)
	if err != nil {
		return fmt.Errorf("unwrap merkle proof: %w", err)
	}

	depth, _, err := merkleTreeShape(int(piecesNum))
	if err != nil {
		return err
	}

	cur, err := unwrapped.BeginParse()
	if err != nil {
		return fmt.Errorf("parse unwrapped proof: %w", err)
	}
	for bit := int(depth) - 1; bit >= 0; bit-- {
		isLeft := (pieceIdx & (1 << uint(bit))) == 0
		leftRef, err := cur.LoadRef()
		if err != nil {
			return fmt.Errorf("load left merkle branch: %w", err)
		}
		if isLeft {
			cur = leftRef
			continue
		}
		rightRef, err := cur.LoadRef()
		if err != nil {
			return fmt.Errorf("load right merkle branch: %w", err)
		}
		cur = rightRef
	}

	leafHash, err := cur.LoadSlice(256)
	if err != nil {
		return fmt.Errorf("load leaf hash: %w", err)
	}

	got := HashPiece(pieceData)
	if !bytes.Equal(leafHash, got[:]) {
		return fmt.Errorf("piece %d hash mismatch", pieceIdx)
	}
	return nil
}

func merkleTreeShape(leaves int) (uint16, int, error) {
	if leaves <= 0 {
		return 0, 0, errors.New("empty merkle tree")
	}
	var depth uint16
	padded := 1
	for padded < leaves {
		if padded > int(^uint(0)>>1)/2 {
			return 0, 0, errors.New("merkle tree too large")
		}
		padded <<= 1
		depth++
	}
	return depth, padded, nil
}
