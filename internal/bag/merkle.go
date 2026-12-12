package bag

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
)

// Domain-separation prefixes prevent second-preimage ambiguity between leaves and inner nodes.
const (
	leafPrefix     byte = 0x00
	internalPrefix byte = 0x01
)

type ProofStep struct {
	Hash   [32]byte `json:"hash"`
	IsLeft bool     `json:"is_left"`
}

type MerkleProof struct {
	ChunkIndex int64       `json:"chunk_index"`
	LeafHash   [32]byte    `json:"leaf_hash"`
	Steps      []ProofStep `json:"steps"`
}

type MerkleTree struct {
	levels [][][32]byte
	root   [32]byte
}

func HashChunk(data []byte) [32]byte {
	h := sha256.New()
	h.Write([]byte{leafPrefix})
	h.Write(data)
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func hashInternal(left, right [32]byte) [32]byte {
	h := sha256.New()
	h.Write([]byte{internalPrefix})
	h.Write(left[:])
	h.Write(right[:])
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func BuildMerkleTree(leaves [][32]byte) *MerkleTree {
	if len(leaves) == 0 {
		return &MerkleTree{
			root: sha256.Sum256(nil),
		}
	}

	cur := make([][32]byte, len(leaves))
	copy(cur, leaves)
	levels := [][][32]byte{cur}

	for len(cur) > 1 {
		nextLen := (len(cur) + 1) / 2
		next := make([][32]byte, 0, nextLen)
		for i := 0; i < len(cur); i += 2 {
			left := cur[i]
			right := left
			if i+1 < len(cur) {
				right = cur[i+1]
			}
			next = append(next, hashInternal(left, right))
		}
		levels = append(levels, next)
		cur = next
	}

	return &MerkleTree{
		levels: levels,
		root:   cur[0],
	}
}

func (t *MerkleTree) Root() [32]byte {
	if t == nil {
		return sha256.Sum256(nil)
	}
	return t.root
}

func (t *MerkleTree) RootHex() string {
	r := t.Root()
	return hex.EncodeToString(r[:])
}

func (t *MerkleTree) LeafCount() int64 {
	if t == nil || len(t.levels) == 0 {
		return 0
	}
	return int64(len(t.levels[0]))
}

func (t *MerkleTree) Proof(index int64) (MerkleProof, error) {
	if t == nil || len(t.levels) == 0 {
		return MerkleProof{}, errors.New("merkle tree is empty")
	}
	if index < 0 || index >= int64(len(t.levels[0])) {
		return MerkleProof{}, fmt.Errorf("chunk index %d out of range [0, %d)", index, len(t.levels[0]))
	}

	steps := make([]ProofStep, 0, len(t.levels)-1)
	idx := int(index)
	for lvl := 0; lvl < len(t.levels)-1; lvl++ {
		nodes := t.levels[lvl]
		if idx%2 == 0 {
			siblingIdx := idx + 1
			if siblingIdx >= len(nodes) {
				siblingIdx = idx
			}
			steps = append(steps, ProofStep{
				Hash:   nodes[siblingIdx],
				IsLeft: false,
			})
		} else {
			steps = append(steps, ProofStep{
				Hash:   nodes[idx-1],
				IsLeft: true,
			})
		}
		idx /= 2
	}

	return MerkleProof{
		ChunkIndex: index,
		LeafHash:   t.levels[0][int(index)],
		Steps:      steps,
	}, nil
}

func VerifyProof(root [32]byte, proof MerkleProof) bool {
	cur := proof.LeafHash
	for _, step := range proof.Steps {
		if step.IsLeft {
			cur = hashInternal(step.Hash, cur)
		} else {
			cur = hashInternal(cur, step.Hash)
		}
	}
	return cur == root
}

func VerifyChunkData(root [32]byte, index int64, data []byte, steps []ProofStep) bool {
	return VerifyProof(root, MerkleProof{
		ChunkIndex: index,
		LeafHash:   HashChunk(data),
		Steps:      steps,
	})
}
