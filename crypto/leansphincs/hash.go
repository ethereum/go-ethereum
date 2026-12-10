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

package leansphincs

import (
	"crypto/sha3"
	"encoding/binary"

	"github.com/ethereum/go-ethereum/crypto"
)

// n is the byte length of a hash value, a Merkle node and the public seed P.
const n = 18

// node is an 18-byte hash value.
type node = [n]byte

// Address types. 0 to 6 are the FIPS 205 address types.
const (
	adrsChain     byte = 0 // one step along a WOTS+C chain
	adrsWotsPk    byte = 1 // Merkle leaf of a one-time key, from its chain ends
	adrsTree      byte = 2 // Merkle node of the hypertree
	adrsForsTree  byte = 3 // FORS leaf or node
	adrsForsRoots byte = 4 // FORS public key, from the roots of its trees
	adrsWotsPrf   byte = 5 // chain starts of a one-time key, derived from the secret seed
	adrsForsPrf   byte = 6 // leaf secrets of a FORS tree, derived from the secret seed
	adrsEncoding  byte = 7 // WOTS+C digits a one-time key signs
	adrsSurrogate byte = 8 // pseudorandom nodes of the top tree above the kept subtree
	adrsKeys      byte = 9 // P and the message PRF key, derived from the secret seed
)

// Layout of the tweakable hash input P || ADRSc || message, where ADRSc is the
// 22-byte compressed address of FIPS 205 (Section 11.2): layer (1 byte), tree
// (8), type (1), then the key pair and two words (4 each), big-endian.
const (
	offLayer   = n
	offTree    = n + 1
	offType    = n + 9
	offKeyPair = n + 10
	offWord2   = n + 14 // chain index or tree height
	offWord3   = n + 18 // chain position or node index
	offMsg     = n + 22
)

// hasher owns one Keccak state and the input buffer of the tweakable hash, so
// that verification does not allocate. The largest message is the 36 chain
// ends of a one-time key.
type hasher struct {
	kh  crypto.KeccakState
	buf [offMsg + chains*n]byte
	out [32]byte
}

func newHasher(pubSeed []byte) *hasher {
	h := &hasher{kh: crypto.NewKeccakState()}
	copy(h.buf[:n], pubSeed)
	return h
}

func (h *hasher) setAdrs(layer byte, tree uint64, typ byte, keyPair, word2, word3 uint32) {
	h.buf[offLayer] = layer
	binary.BigEndian.PutUint64(h.buf[offTree:], tree)
	h.buf[offType] = typ
	binary.BigEndian.PutUint32(h.buf[offKeyPair:], keyPair)
	binary.BigEndian.PutUint32(h.buf[offWord2:], word2)
	binary.BigEndian.PutUint32(h.buf[offWord3:], word3)
}

// keccak is Keccak-256 of the input buffer up to the msgLen message bytes at
// buf[offMsg:], written to h.out.
func (h *hasher) keccak(msgLen int) {
	h.kh.Reset()
	h.kh.Write(h.buf[:offMsg+msgLen])
	h.kh.Read(h.out[:]) //nolint:errcheck
}

// th is the tweakable hash: the first n bytes of Keccak-256(P || ADRSc || msg).
func (h *hasher) th(msgLen int) (out node) {
	h.keccak(msgLen)
	copy(out[:], h.out[:n])
	return out
}

// thNode hashes one node under the current address.
func (h *hasher) thNode(v *node) node {
	copy(h.buf[offMsg:], v[:])
	return h.th(n)
}

// thPair hashes the concatenation of two nodes under the current address.
func (h *hasher) thPair(left, right []byte) node {
	copy(h.buf[offMsg:], left)
	copy(h.buf[offMsg+n:], right)
	return h.th(2 * n)
}

// secrets fills out with SHAKE256(P || ADRSc || seed), the secrets of the
// current address, n bytes each.
func (h *hasher) secrets(seed, out []byte) {
	s := sha3.NewSHAKE256()
	s.Write(h.buf[:offMsg])
	s.Write(seed)
	s.Read(out)
}

// climb computes a Merkle root from a node at index and its siblings; adrs
// sets the address of the node at height z and index i.
func (h *hasher) climb(value node, index uint32, path []byte, adrs func(z, i uint32)) node {
	for z := uint32(1); len(path) > 0; z++ {
		adrs(z, index>>z)
		if (index>>(z-1))&1 == 0 {
			value = h.thPair(value[:], path[:n])
		} else {
			value = h.thPair(path[:n], value[:])
		}
		path = path[n:]
	}
	return value
}

// merkle returns the levels of a tree, leaves first; adrs sets the address of
// the node at height z and index i.
func (h *hasher) merkle(leaves []node, adrs func(z, i uint32)) [][]node {
	levels := [][]node{leaves}
	for z := uint32(1); len(levels[z-1]) > 1; z++ {
		low := levels[z-1]
		level := make([]node, len(low)/2)
		for i := range level {
			adrs(z, uint32(i))
			level[i] = h.thPair(low[2*i][:], low[2*i+1][:])
		}
		levels = append(levels, level)
	}
	return levels
}

// path appends the siblings of leaf index from the levels of its tree.
func path(dst []byte, levels [][]node, index uint32) []byte {
	for z := range len(levels) - 1 {
		dst = append(dst, levels[z][(index>>z)^1][:]...)
	}
	return dst
}
