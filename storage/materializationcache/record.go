package materializationcache

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"sort"

	"github.com/dewebprotocol/malt-core/auth/arcset/materializer"
	"github.com/dewebprotocol/malt-core/auth/commitment"
	"github.com/dewebprotocol/malt-core/maltcid"
)

const (
	recordVersion = byte(3)
	recordMagic   = "MNC1"
)

// Keep the index namespace stable so older derived entries still count toward
// the existing FIFO budgets. Version 3 records use 32-bit cell lengths to retain
// full original labels. Obsolete records are rejected and expire through normal
// eviction; the authoritative node source repopulates the cache.
var (
	dataKeyPrefix = []byte("gateway/materialization-cache/v1/data/")
	metaKeyPrefix = []byte("gateway/materialization-cache/v1/meta/")
)

type nodeRecord struct {
	ref   maltcid.NodeRef
	width int
	slots map[uint16]commitment.Cell
	size  int64
}

func newNodeRecord(ref maltcid.NodeRef, cells []commitment.Cell) (*nodeRecord, error) {
	profile, err := maltcid.Profile(ref.Profile)
	if err != nil {
		return nil, err
	}
	if len(cells) != profile.Slots {
		return nil, materializer.ErrIncomplete
	}
	ref.Commitment = bytes.Clone(ref.Commitment)
	slots := make(map[uint16]commitment.Cell)
	for index, cell := range cells {
		if len(cell) > 0 {
			slots[uint16(index)] = commitment.NewCell(cell)
		}
	}
	record := &nodeRecord{ref: ref, width: len(cells), slots: slots}
	encoded, err := encodeNodeRecord(record)
	if err != nil {
		return nil, err
	}
	record.size = memoryRecordSize(record, len(encoded))
	return record, nil
}

func (r *nodeRecord) result() []commitment.Cell {
	cells := make([]commitment.Cell, r.width)
	for index, cell := range r.slots {
		cells[index] = commitment.NewCell(cell)
	}
	return cells
}

func recordID(namespace string, ref maltcid.NodeRef) string {
	scope := sha256.Sum256([]byte(namespace))
	key, _ := ref.Bytes() // checked at the typed lookup boundary
	return hex.EncodeToString(scope[:]) + "/" + base64.RawURLEncoding.EncodeToString(key)
}

func dataKey(id string) []byte { return append(append([]byte(nil), dataKeyPrefix...), id...) }
func metaKey(id string) []byte { return append(append([]byte(nil), metaKeyPrefix...), id...) }

func encodeNodeRecord(record *nodeRecord) ([]byte, error) {
	if record == nil || record.width <= 0 || record.width > int(^uint16(0)) {
		return nil, fmt.Errorf("invalid materialization cache record")
	}
	rootBytes, err := record.ref.Bytes()
	if err != nil {
		return nil, err
	}
	profile, err := maltcid.Profile(record.ref.Profile)
	if err != nil || record.width != profile.Slots {
		return nil, fmt.Errorf("materialization cache node width mismatch")
	}
	if len(rootBytes) == 0 || len(rootBytes) > int(^uint16(0)) || len(record.slots) > int(^uint16(0)) {
		return nil, fmt.Errorf("materialization cache record is too large")
	}
	indices := make([]int, 0, len(record.slots))
	for index := range record.slots {
		indices = append(indices, int(index))
	}
	sort.Ints(indices)
	buffer := bytes.NewBuffer(make([]byte, 0, 16+len(rootBytes)+len(indices)*48))
	buffer.WriteString(recordMagic)
	buffer.WriteByte(recordVersion)
	writeUint16(buffer, uint16(record.width))
	writeUint16(buffer, uint16(len(rootBytes)))
	buffer.Write(rootBytes)
	writeUint16(buffer, uint16(len(indices)))
	for _, rawIndex := range indices {
		value := record.slots[uint16(rawIndex)]
		valueBytes := []byte(value)
		if rawIndex >= record.width || len(valueBytes) == 0 || uint64(len(valueBytes)) > uint64(^uint32(0)) {
			return nil, fmt.Errorf("invalid materialization cache slot %d", rawIndex)
		}
		writeUint16(buffer, uint16(rawIndex))
		writeUint32(buffer, uint32(len(valueBytes)))
		buffer.Write(valueBytes)
	}
	payload := buffer.Bytes()
	checksum := sha256.Sum256(payload)
	return append(append([]byte(nil), payload...), checksum[:]...), nil
}

func decodeNodeRecord(encoded []byte, expectedRef maltcid.NodeRef) (*nodeRecord, error) {
	profile, err := maltcid.Profile(expectedRef.Profile)
	if err != nil {
		return nil, err
	}
	expectedWidth := profile.Slots
	if len(encoded) < len(recordMagic)+1+2+2+2+sha256.Size {
		return nil, fmt.Errorf("materialization cache record is truncated")
	}
	payload := encoded[:len(encoded)-sha256.Size]
	wantChecksum := encoded[len(encoded)-sha256.Size:]
	checksum := sha256.Sum256(payload)
	if !bytes.Equal(checksum[:], wantChecksum) {
		return nil, fmt.Errorf("materialization cache checksum mismatch")
	}
	reader := bytes.NewReader(payload)
	magic := make([]byte, len(recordMagic))
	if _, err := reader.Read(magic); err != nil || string(magic) != recordMagic {
		return nil, fmt.Errorf("invalid materialization cache magic")
	}
	version, err := reader.ReadByte()
	if err != nil || version != recordVersion {
		return nil, fmt.Errorf("unsupported materialization cache version")
	}
	width, err := readUint16(reader)
	if err != nil || int(width) != expectedWidth {
		return nil, fmt.Errorf("materialization cache node width mismatch")
	}
	rootLength, err := readUint16(reader)
	if err != nil || rootLength == 0 || int(rootLength) > reader.Len() {
		return nil, fmt.Errorf("invalid materialization cache root length")
	}
	rootBytes := make([]byte, rootLength)
	if _, err := reader.Read(rootBytes); err != nil {
		return nil, err
	}
	ref, err := maltcid.ParseNodeRef(rootBytes)
	expectedBytes, refErr := expectedRef.Bytes()
	if err != nil || refErr != nil || !bytes.Equal(rootBytes, expectedBytes) {
		return nil, fmt.Errorf("materialization cache root mismatch")
	}
	count, err := readUint16(reader)
	if err != nil || int(count) > expectedWidth {
		return nil, fmt.Errorf("invalid materialization cache slot count")
	}
	slots := make(map[uint16]commitment.Cell, count)
	for range int(count) {
		index, err := readUint16(reader)
		if err != nil || int(index) >= expectedWidth {
			return nil, fmt.Errorf("invalid materialization cache slot index")
		}
		if _, duplicate := slots[index]; duplicate {
			return nil, fmt.Errorf("duplicate materialization cache slot %d", index)
		}
		valueLength, err := readUint32(reader)
		if err != nil || valueLength == 0 || uint64(valueLength) > uint64(reader.Len()) {
			return nil, fmt.Errorf("invalid materialization cache cell length")
		}
		valueBytes := make([]byte, int(valueLength))
		if _, err := reader.Read(valueBytes); err != nil {
			return nil, err
		}
		slots[index] = commitment.Cell(valueBytes)
	}
	if reader.Len() != 0 {
		return nil, fmt.Errorf("materialization cache record has trailing bytes")
	}
	record := &nodeRecord{ref: ref, width: int(width), slots: slots}
	record.size = memoryRecordSize(record, len(encoded))
	return record, nil
}

func memoryRecordSize(record *nodeRecord, encodedLength int) int64 {
	return int64(encodedLength) + int64(len(record.slots))*64
}

func writeUint16(buffer *bytes.Buffer, value uint16) {
	var encoded [2]byte
	binary.BigEndian.PutUint16(encoded[:], value)
	buffer.Write(encoded[:])
}

func readUint16(reader *bytes.Reader) (uint16, error) {
	var encoded [2]byte
	if _, err := io.ReadFull(reader, encoded[:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint16(encoded[:]), nil
}

func writeUint32(buffer *bytes.Buffer, value uint32) {
	var encoded [4]byte
	binary.BigEndian.PutUint32(encoded[:], value)
	buffer.Write(encoded[:])
}

func readUint32(reader *bytes.Reader) (uint32, error) {
	var encoded [4]byte
	if _, err := io.ReadFull(reader, encoded[:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(encoded[:]), nil
}

func encodeMeta(created int64, size int64) []byte {
	var encoded [16]byte
	binary.BigEndian.PutUint64(encoded[:8], uint64(created))
	binary.BigEndian.PutUint64(encoded[8:], uint64(size))
	return encoded[:]
}

func decodeMeta(encoded []byte) (int64, int64, bool) {
	if len(encoded) != 16 {
		return 0, 0, false
	}
	created := int64(binary.BigEndian.Uint64(encoded[:8]))
	size := int64(binary.BigEndian.Uint64(encoded[8:]))
	return created, size, created > 0 && size > 0
}
