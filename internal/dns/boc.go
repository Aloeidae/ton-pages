package dns

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
)

const (
	maxCellBits = 1023
	maxCellRefs = 4
)

var (
	bocMagic     = [4]byte{0xb5, 0xee, 0x9c, 0x72}
	crc32cTable  = crc32.MakeTable(crc32.Castagnoli)
)

type Cell struct {
	bits   []byte
	bitLen int
	refs   []*Cell
}

type CellBuilder struct {
	bits   []byte
	bitLen int
	refs   []*Cell
	err    error
}

func NewCellBuilder() *CellBuilder {
	return &CellBuilder{}
}

func (b *CellBuilder) StoreBit(v bool) *CellBuilder {
	if b.err != nil {
		return b
	}
	if b.bitLen+1 > maxCellBits {
		b.err = errors.New("cell bit capacity exceeded")
		return b
	}
	byteIdx := b.bitLen / 8
	bitOffset := uint(7 - (b.bitLen % 8))
	if byteIdx >= len(b.bits) {
		b.bits = append(b.bits, 0)
	}
	if v {
		b.bits[byteIdx] |= 1 << bitOffset
	}
	b.bitLen++
	return b
}

func (b *CellBuilder) StoreUint(val uint64, width int) *CellBuilder {
	if b.err != nil {
		return b
	}
	if width < 0 || width > 64 {
		b.err = fmt.Errorf("invalid uint width %d", width)
		return b
	}
	if b.bitLen+width > maxCellBits {
		b.err = errors.New("cell bit capacity exceeded")
		return b
	}
	for i := width - 1; i >= 0; i-- {
		b.StoreBit(((val >> uint(i)) & 1) == 1)
	}
	return b
}

func (b *CellBuilder) StoreBytes(data []byte) *CellBuilder {
	if b.err != nil {
		return b
	}
	if b.bitLen+len(data)*8 > maxCellBits {
		b.err = errors.New("cell bit capacity exceeded")
		return b
	}
	if b.bitLen%8 == 0 {
		b.bits = append(b.bits, data...)
		b.bitLen += len(data) * 8
		return b
	}
	for _, byt := range data {
		b.StoreUint(uint64(byt), 8)
	}
	return b
}

func (b *CellBuilder) StoreRef(ref *Cell) *CellBuilder {
	if b.err != nil {
		return b
	}
	if ref == nil {
		b.err = errors.New("cannot store nil ref cell")
		return b
	}
	if len(b.refs) >= maxCellRefs {
		b.err = errors.New("cell ref capacity exceeded")
		return b
	}
	b.refs = append(b.refs, ref)
	return b
}

func (b *CellBuilder) EndCell() (*Cell, error) {
	if b.err != nil {
		return nil, b.err
	}
	bitsCopy := make([]byte, len(b.bits))
	copy(bitsCopy, b.bits)
	refsCopy := make([]*Cell, len(b.refs))
	copy(refsCopy, b.refs)
	return &Cell{
		bits:   bitsCopy,
		bitLen: b.bitLen,
		refs:   refsCopy,
	}, nil
}

// SerializeBOC encodes a cell DAG into TON serialized_boc#b5ee9c72 with CRC32-C.
func SerializeBOC(root *Cell) ([]byte, error) {
	if root == nil {
		return nil, errors.New("root cell is nil")
	}

	var order []*Cell
	indexByCell := make(map[*Cell]int)
	queue := []*Cell{root}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if _, seen := indexByCell[cur]; seen {
			continue
		}
		indexByCell[cur] = len(order)
		order = append(order, cur)
		for _, ref := range cur.refs {
			if _, seen := indexByCell[ref]; !seen {
				queue = append(queue, ref)
			}
		}
	}

	sizeBytes := minUintBytes(uint64(len(order)))
	var cellsBuf bytes.Buffer
	for _, c := range order {
		d1 := byte(len(c.refs))
		fullBytes := c.bitLen / 8
		remBits := c.bitLen % 8
		dataBytes := fullBytes
		d2 := byte(fullBytes * 2)
		if remBits != 0 {
			dataBytes++
			d2 = byte(fullBytes + dataBytes)
		}

		cellsBuf.WriteByte(d1)
		cellsBuf.WriteByte(d2)

		encoded := make([]byte, dataBytes)
		copy(encoded, c.bits)
		if remBits != 0 {
			// TON cell completion tag: set bit immediately following payload bits.
			encoded[dataBytes-1] |= 1 << uint(7-remBits)
		}
		cellsBuf.Write(encoded)

		for _, ref := range c.refs {
			writeBigEndianUint(&cellsBuf, uint64(indexByCell[ref]), sizeBytes)
		}
	}

	cellsBytes := cellsBuf.Bytes()
	offBytes := minUintBytes(uint64(len(cellsBytes)))

	var out bytes.Buffer
	out.Write(bocMagic[:])
	// Flags: has_idx=0, has_crc32c=1 (0x40), has_cache_bits=0, flags=0, size_bytes in low 3 bits.
	out.WriteByte(0x40 | byte(sizeBytes))
	out.WriteByte(byte(offBytes))
	writeBigEndianUint(&out, uint64(len(order)), sizeBytes)
	writeBigEndianUint(&out, 1, sizeBytes)
	writeBigEndianUint(&out, 0, sizeBytes)
	writeBigEndianUint(&out, uint64(len(cellsBytes)), offBytes)
	writeBigEndianUint(&out, 0, sizeBytes)
	out.Write(cellsBytes)

	checksum := crc32.Checksum(out.Bytes(), crc32cTable)
	var crcBuf [4]byte
	binary.LittleEndian.PutUint32(crcBuf[:], checksum)
	out.Write(crcBuf[:])

	return out.Bytes(), nil
}

func VerifyBOCCRC32C(boc []byte) bool {
	if len(boc) < 12 {
		return false
	}
	if !bytes.Equal(boc[:4], bocMagic[:]) {
		return false
	}
	hasCRC := (boc[4] & 0x40) != 0
	if !hasCRC {
		return false
	}
	payload := boc[:len(boc)-4]
	want := binary.LittleEndian.Uint32(boc[len(boc)-4:])
	got := crc32.Checksum(payload, crc32cTable)
	return got == want
}

func minUintBytes(n uint64) int {
	switch {
	case n < 1<<8:
		return 1
	case n < 1<<16:
		return 2
	case n < 1<<24:
		return 3
	default:
		return 4
	}
}

func writeBigEndianUint(buf *bytes.Buffer, v uint64, width int) {
	for i := width - 1; i >= 0; i-- {
		buf.WriteByte(byte(v >> uint(i*8)))
	}
}
