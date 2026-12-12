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

import "encoding/binary"

// WOTS+C parameters: chains of chainLength positions (4-bit digits) whose
// digits must sum to targetSum, found by grinding a 4-byte counter.
const (
	chains      = 36
	chainLength = 16
	targetSum   = 340
	counterLen  = 4

	wotsSigSize = counterLen + chains*n
)

// digits are the chain positions a one-time key at (layer, tree, leaf) signs
// for m under counter: the first 144 bits of Keccak-256(P || ADRSc || m ||
// counter), 4 bits each, most significant first.
func (h *hasher) digits(layer byte, tree uint64, leaf uint32, m *node, counter []byte) (x [chains]byte, sum int) {
	h.setAdrs(layer, tree, adrsEncoding, leaf, 0, 0)
	copy(h.buf[offMsg:], m[:])
	copy(h.buf[offMsg+n:], counter)
	h.keccak(n + counterLen)
	for i := range x {
		x[i] = h.out[i/2] >> (4 * (1 - i%2)) & 0xf
		sum += int(x[i])
	}
	return x, sum
}

// chain walks chain i of a one-time key from position start to end.
func (h *hasher) chain(layer byte, tree uint64, leaf, i uint32, v node, start, end byte) node {
	for j := start; j < end; j++ {
		h.setAdrs(layer, tree, adrsChain, leaf, i, uint32(j))
		v = h.thNode(&v)
	}
	return v
}

// wotsPkFromEnds hashes the chain ends of a one-time key into its leaf.
func (h *hasher) wotsPkFromEnds(layer byte, tree uint64, leaf uint32, ends *[chains * n]byte) node {
	h.setAdrs(layer, tree, adrsWotsPk, leaf, 0, 0)
	copy(h.buf[offMsg:], ends[:])
	return h.th(chains * n)
}

// wotsPkFromSig recovers the leaf of a one-time key from its signature of m.
func (h *hasher) wotsPkFromSig(layer byte, tree uint64, leaf uint32, m *node, sig []byte) (node, bool) {
	x, sum := h.digits(layer, tree, leaf, m, sig[:counterLen])
	if sum != targetSum {
		return node{}, false
	}
	var ends [chains * n]byte
	for i := range chains {
		v := node(sig[counterLen+i*n:])
		v = h.chain(layer, tree, leaf, uint32(i), v, x[i], chainLength-1)
		copy(ends[i*n:], v[:])
	}
	return h.wotsPkFromEnds(layer, tree, leaf, &ends), true
}

// wotsStarts derives the chain starts of the one-time key at (layer, tree, leaf).
func (h *hasher) wotsStarts(seed []byte, layer byte, tree uint64, leaf uint32) (starts [chains * n]byte) {
	h.setAdrs(layer, tree, adrsWotsPrf, leaf, 0, 0)
	h.secrets(seed, starts[:])
	return starts
}

// wotsPk computes the leaf of the one-time key at (layer, tree, leaf).
func (h *hasher) wotsPk(seed []byte, layer byte, tree uint64, leaf uint32) node {
	ends := h.wotsStarts(seed, layer, tree, leaf)
	for i := range chains {
		v := h.chain(layer, tree, leaf, uint32(i), node(ends[i*n:]), 0, chainLength-1)
		copy(ends[i*n:], v[:])
	}
	return h.wotsPkFromEnds(layer, tree, leaf, &ends)
}

// wotsSign appends the one-time signature of m: the least counter whose
// digits sum to targetSum, then each chain walked to its digit.
func (h *hasher) wotsSign(dst, seed []byte, layer byte, tree uint64, leaf uint32, m *node) ([]byte, error) {
	var counter [counterLen]byte
	for c := uint64(0); ; c++ {
		if c > maxTries {
			return nil, errGrind
		}
		binary.BigEndian.PutUint32(counter[:], uint32(c))
		x, sum := h.digits(layer, tree, leaf, m, counter[:])
		if sum != targetSum {
			continue
		}
		starts := h.wotsStarts(seed, layer, tree, leaf)
		dst = append(dst, counter[:]...)
		for i := range chains {
			v := h.chain(layer, tree, leaf, uint32(i), node(starts[i*n:]), 0, x[i])
			dst = append(dst, v[:]...)
		}
		return dst, nil
	}
}
