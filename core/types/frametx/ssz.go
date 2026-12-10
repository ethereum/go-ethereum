// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package frametx

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math/bits"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
)

var (
	errSize     = errors.New("frametx: invalid size")
	errOffset   = errors.New("frametx: invalid offset")
	errSelector = errors.New("frametx: invalid union selector")
	errTooLong  = errors.New("frametx: list too long")
	errProofs   = errors.New("frametx: proofs do not match the proof frames")
)

// zeroHashes[i] is the root of a tree of 2^i zero chunks.
var zeroHashes [64][32]byte

func init() {
	for i := 1; i < len(zeroHashes); i++ {
		zeroHashes[i] = hashPair(zeroHashes[i-1], zeroHashes[i-1])
	}
}

func hashPair(a, b [32]byte) [32]byte {
	var buf [64]byte
	copy(buf[:32], a[:])
	copy(buf[32:], b[:])
	return sha256.Sum256(buf[:])
}

// merkleize is the root of the chunks padded with zero chunks to limit, a power
// of two.
func merkleize(chunks [][32]byte, limit int) [32]byte {
	depth := bits.Len(uint(limit - 1))
	if len(chunks) == 0 {
		return zeroHashes[depth]
	}
	layer := slices.Clone(chunks)
	for d := range depth {
		if len(layer)%2 == 1 {
			layer = append(layer, zeroHashes[d])
		}
		for i := range len(layer) / 2 {
			layer[i] = hashPair(layer[2*i], layer[2*i+1])
		}
		layer = layer[:len(layer)/2]
	}
	return layer[0]
}

// merkleizeProgressive is merkleize_progressive of EIP-7916: a subtree of n
// chunks on the left, the remaining chunks in subtrees four times larger on the
// right.
func merkleizeProgressive(chunks [][32]byte, n int) [32]byte {
	if len(chunks) == 0 {
		return [32]byte{}
	}
	k := min(n, len(chunks))
	return hashPair(merkleize(chunks[:k], n), merkleizeProgressive(chunks[k:], 4*n))
}

func mixInLength(root [32]byte, n int) [32]byte {
	var length [32]byte
	binary.LittleEndian.PutUint64(length[:], uint64(n))
	return hashPair(root, length)
}

// progressiveRoot is the root of a ProgressiveList of elements with the given
// roots.
func progressiveRoot(chunks [][32]byte) [32]byte {
	return mixInLength(merkleizeProgressive(chunks, 1), len(chunks))
}

// bytesRoot is the root of a ProgressiveByteList.
func bytesRoot(b []byte) [32]byte {
	chunks := make([][32]byte, (len(b)+31)/32)
	for i := range chunks {
		copy(chunks[i][:], b[32*i:])
	}
	return mixInLength(merkleizeProgressive(chunks, 1), len(b))
}

// containerRoot is the root of an EIP-7495 ProgressiveContainer, given the roots
// of all its field positions (zero for inactive ones) and its active fields
// packed as a bitvector.
func containerRoot(active byte, fields ...[32]byte) [32]byte {
	return hashPair(merkleizeProgressive(fields, 1), [32]byte{active})
}

// unionRoot is the root of an EIP-8016 CompatibleUnion.
func unionRoot(selector byte, root [32]byte) [32]byte {
	return hashPair(root, [32]byte{selector})
}

func uint64Chunk(v uint64) (c [32]byte) {
	binary.LittleEndian.PutUint64(c[:], v)
	return c
}

func addressChunk(a common.Address) (c [32]byte) {
	copy(c[:], a[:])
	return c
}

func uint256Chunk(v *uint256.Int) [32]byte {
	c, _ := v.HashTreeRoot()
	return c
}

func appendUint64(b []byte, v uint64) []byte {
	return binary.LittleEndian.AppendUint64(b, v)
}

func appendUint256(b []byte, v *uint256.Int) []byte {
	b, _ = v.MarshalSSZAppend(b)
	return b
}

// putOffset patches the offset at pos to point at the end of b, relative to
// start.
func putOffset(b []byte, pos, start int) {
	binary.LittleEndian.PutUint32(b[pos:], uint32(len(b)-start))
}

// appendList appends a list of n variable-size elements: its offset table,
// then each element.
func appendList(b []byte, n int, elem func(b []byte, i int) []byte) []byte {
	start := len(b)
	b = append(b, make([]byte, 4*n)...)
	for i := range n {
		putOffset(b, start+4*i, start)
		b = elem(b, i)
	}
	return b
}

// variableParts returns the variable-size fields of a container whose fixed
// part is fixed bytes long and holds their offsets at the given positions. Only
// the canonical layout is accepted: the first field starts right after the fixed
// part and each field ends where the next begins.
func variableParts(buf []byte, fixed int, offsets ...int) ([][]byte, error) {
	if len(buf) < fixed {
		return nil, errSize
	}
	parts := make([][]byte, len(offsets))
	prev := uint64(fixed)
	for i, pos := range offsets {
		off := uint64(binary.LittleEndian.Uint32(buf[pos:]))
		if (i == 0 && off != uint64(fixed)) || off < prev || off > uint64(len(buf)) {
			return nil, errOffset
		}
		if i > 0 {
			parts[i-1] = buf[prev:off]
		}
		prev = off
	}
	parts[len(offsets)-1] = buf[prev:]
	return parts, nil
}

// listParts returns the elements of a list of at most limit variable-size
// elements.
func listParts(buf []byte, limit int) ([][]byte, error) {
	if len(buf) == 0 {
		return nil, nil
	}
	if len(buf) < 4 {
		return nil, errOffset
	}
	first := uint64(binary.LittleEndian.Uint32(buf))
	if first == 0 || first%4 != 0 || first > uint64(len(buf)) {
		return nil, errOffset
	}
	n := int(first / 4)
	if n > limit {
		return nil, errTooLong
	}
	parts := make([][]byte, n)
	prev := first
	for i := range n {
		end := uint64(len(buf))
		if i+1 < n {
			end = uint64(binary.LittleEndian.Uint32(buf[4*(i+1):]))
			if end < prev || end > uint64(len(buf)) {
				return nil, errOffset
			}
		}
		parts[i] = buf[prev:end]
		prev = end
	}
	return parts, nil
}

// fixedParts splits a list of fixed-size elements.
func fixedParts(buf []byte, size, limit int) ([][]byte, error) {
	if len(buf)%size != 0 {
		return nil, errSize
	}
	if len(buf)/size > limit {
		return nil, errTooLong
	}
	parts := make([][]byte, len(buf)/size)
	for i := range parts {
		parts[i] = buf[i*size : (i+1)*size]
	}
	return parts, nil
}
