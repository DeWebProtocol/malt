// Package bloom provides a standard Bloom Filter implementation.
// This is a simple implementation using murmur3 hashing and bitset.
package bloom

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"fmt"
	"math"
	"math/bits"
	"sync"

	"github.com/bits-and-blooms/bitset"
)

// StandardBloom is a standard Bloom Filter implementation.
type StandardBloom struct {
	mu       sync.RWMutex
	bitset   *bitset.BitSet
	k        uint   // number of hash functions
	m        uint   // size of bitset
	n        uint64 // number of items added
	hashSeed uint32 // seed for murmur3
}

// NewStandardBloom creates a new StandardBloom filter.
// expectedItems: expected number of items to add
// falsePositiveRate: desired false positive rate (e.g., 0.01 for 1%)
func NewStandardBloom(expectedItems int, falsePositiveRate float64) *StandardBloom {
	// Calculate optimal m and k using the formulas:
	// m = -n * ln(p) / (ln(2)^2)
	// k = m / n * ln(2)

	n := float64(expectedItems)
	p := falsePositiveRate

	m := uint(math.Ceil(-n * math.Log(p) / math.Pow(math.Log(2), 2)))
	k := uint(math.Ceil(float64(m) / n * math.Log(2)))

	// Ensure minimum reasonable values
	if m < 64 {
		m = 64
	}
	if k < 1 {
		k = 1
	}
	if k > 32 {
		k = 32 // limit hash functions for performance
	}

	return &StandardBloom{
		bitset:   bitset.New(m),
		k:        k,
		m:        m,
		n:        0,
		hashSeed: 0,
	}
}

// NewStandardBloomFromData creates a StandardBloom from serialized data.
func NewStandardBloomFromData(k, m uint, bitsetBytes []byte) (*StandardBloom, error) {
	bs := bitset.New(m)
	buf := bytes.NewBuffer(bitsetBytes)
	dec := gob.NewDecoder(buf)
	if err := dec.Decode(bs); err != nil {
		return nil, err
	}

	return &StandardBloom{
		bitset:   bs,
		k:        k,
		m:        m,
		n:        0,
		hashSeed: 0,
	}, nil
}

// K returns the number of hash functions.
func (b *StandardBloom) K() uint {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.k
}

// M returns the size of the bitset.
func (b *StandardBloom) M() uint {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.m
}

// Bitset returns the serialized bitset.
func (b *StandardBloom) Bitset() []byte {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.bitsetBytesLocked()
}

func (b *StandardBloom) bitsetBytesLocked() []byte {
	var buf bytes.Buffer
	enc := gob.NewEncoder(&buf)
	if err := enc.Encode(b.bitset); err != nil {
		return nil
	}
	return buf.Bytes()
}

// Add adds an item to the bloom filter.
func (b *StandardBloom) Add(item []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	h1, h2 := b.hash(item)
	for i := uint(0); i < b.k; i++ {
		pos := b.position(h1, h2, i)
		b.bitset.Set(pos)
	}
	b.n++
}

// Test checks if an item might be in the set.
func (b *StandardBloom) Test(item []byte) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	h1, h2 := b.hash(item)
	for i := uint(0); i < b.k; i++ {
		pos := b.position(h1, h2, i)
		if !b.bitset.Test(pos) {
			return false
		}
	}
	return true
}

// Clear resets the bloom filter.
func (b *StandardBloom) Clear() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bitset.ClearAll()
	b.n = 0
}

// Size returns the number of items added.
func (b *StandardBloom) Size() uint64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.n
}

// hash computes two hash values using murmur3.
// These are combined to generate k hash positions using double hashing.
func (b *StandardBloom) hash(item []byte) (uint32, uint32) {
	h1 := murmur3Sum32(item, b.hashSeed)
	h2 := murmur3Sum32(item, b.hashSeed+1)
	return h1, h2
}

// murmur3Sum32 implements the same x86 MurmurHash3 variant as the former
// spaolacci/murmur3 dependency without unsafe pointer arithmetic. The unsafe
// fast path in that dependency trips Go's race/checkptr instrumentation.
func murmur3Sum32(data []byte, seed uint32) uint32 {
	const (
		c1 uint32 = 0xcc9e2d51
		c2 uint32 = 0x1b873593
	)

	hash := seed
	blocks := len(data) / 4
	for i := 0; i < blocks; i++ {
		value := binary.LittleEndian.Uint32(data[i*4:])
		value *= c1
		value = bits.RotateLeft32(value, 15)
		value *= c2

		hash ^= value
		hash = bits.RotateLeft32(hash, 13)
		hash = hash*5 + 0xe6546b64
	}

	tail := data[blocks*4:]
	var value uint32
	switch len(tail) {
	case 3:
		value ^= uint32(tail[2]) << 16
		fallthrough
	case 2:
		value ^= uint32(tail[1]) << 8
		fallthrough
	case 1:
		value ^= uint32(tail[0])
		value *= c1
		value = bits.RotateLeft32(value, 15)
		value *= c2
		hash ^= value
	}

	hash ^= uint32(len(data))
	hash ^= hash >> 16
	hash *= 0x85ebca6b
	hash ^= hash >> 13
	hash *= 0xc2b2ae35
	hash ^= hash >> 16
	return hash
}

// position computes the bit position for hash function i.
// Uses the double hashing technique: h(i) = (h1 + i * h2) mod m
func (b *StandardBloom) position(h1, h2 uint32, i uint) uint {
	pos := (uint(h1) + i*uint(h2)) % b.m
	return pos
}

// EstimatedFalsePositiveRate returns the estimated false positive rate
// based on current number of items.
func (b *StandardBloom) EstimatedFalsePositiveRate() float64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.n == 0 {
		return 0
	}
	// p = (1 - e^(-kn/m))^k
	n := float64(b.n)
	k := float64(b.k)
	m := float64(b.m)
	return math.Pow(1-math.Exp(-k*n/m), k)
}

// OptimalItemCount returns the expected optimal number of items for this bloom filter.
func (b *StandardBloom) OptimalItemCount() uint64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return uint64(float64(b.m) * math.Log(2) / float64(b.k))
}

// MarshalBinary implements encoding.BinaryMarshaler.
// Format: [k:4][m:4][bitsetLen:4][bitset:...]
func (b *StandardBloom) MarshalBinary() ([]byte, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	bitsetBytes := b.bitsetBytesLocked()
	if bitsetBytes == nil {
		return nil, nil
	}

	// 4 bytes for k, 4 bytes for m, 4 bytes for bitset length, then bitset
	result := make([]byte, 12+len(bitsetBytes))
	result[0] = byte(b.k >> 24)
	result[1] = byte(b.k >> 16)
	result[2] = byte(b.k >> 8)
	result[3] = byte(b.k)
	result[4] = byte(b.m >> 24)
	result[5] = byte(b.m >> 16)
	result[6] = byte(b.m >> 8)
	result[7] = byte(b.m)
	result[8] = byte(len(bitsetBytes) >> 24)
	result[9] = byte(len(bitsetBytes) >> 16)
	result[10] = byte(len(bitsetBytes) >> 8)
	result[11] = byte(len(bitsetBytes))
	copy(result[12:], bitsetBytes)

	return result, nil
}

// UnmarshalBinary implements encoding.BinaryUnmarshaler.
func (b *StandardBloom) UnmarshalBinary(data []byte) error {
	if len(data) < 12 {
		return fmt.Errorf("corrupted data: too short for header (%d bytes)", len(data))
	}

	k := uint(data[0])<<24 | uint(data[1])<<16 | uint(data[2])<<8 | uint(data[3])
	m := uint(data[4])<<24 | uint(data[5])<<16 | uint(data[6])<<8 | uint(data[7])
	bitsetLen := int(data[8])<<24 | int(data[9])<<16 | int(data[10])<<8 | int(data[11])

	if len(data) < 12+bitsetLen {
		return fmt.Errorf("corrupted data: bitset length %d exceeds available data %d", bitsetLen, len(data)-12)
	}

	bitsetBytes := data[12 : 12+bitsetLen]
	bs := bitset.New(m)
	buf := bytes.NewBuffer(bitsetBytes)
	dec := gob.NewDecoder(buf)
	if err := dec.Decode(bs); err != nil {
		return err
	}

	b.mu.Lock()
	b.bitset = bs
	b.k = k
	b.m = m
	b.n = 0
	b.hashSeed = 0
	b.mu.Unlock()

	return nil
}
