package dns

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

var (
	bocMagic    = [4]byte{0xb5, 0xee, 0x9c, 0x72}
	crc32cTable = crc32.MakeTable(crc32.Castagnoli)
)

func ParseBOC(boc []byte) (*cell.Cell, error) {
	return cell.FromBOC(boc)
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
	if got != want {
		return false
	}
	_, err := cell.FromBOC(boc)
	return err == nil
}
