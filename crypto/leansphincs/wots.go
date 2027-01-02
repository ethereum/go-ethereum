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

// WOTS+C (Winternitz One-Time Signature with Counter) signs an n-byte (160-bit)
// message node m — either a FORS public key at layer 0 or a child Merkle tree
// root at upper layers — using 40 parallel hash chains of 16 positions (0..15).
//
// How a single chain works for a 4-bit digit d_i in [0, 15]:
//
//	pos 0 (secret start) ──[d_i hashes]──▶ pos d_i (in sig) ──[15-d_i hashes]──▶ pos 15 (public end)
//	|<───────────── Signer walks ─────────────>|<──────────── Verifier walks ────────────>|
//
// Instead of appending explicit checksum chains (as in standard WOTS+), WOTS+C
// prevents forward-hashing forgeries by grinding a 4-byte big-endian counter
// until the 40 digits sum to targetSum (375): increasing any digit would force
// another digit to decrease, requiring a preimage on its hash chain.
//
// Serialized WOTS+C signature layout (wotsSigSize = 4 + 40*20 = 804 bytes):
//
//	+-----------------------+---------------+---------------+-----+----------------+
//	| counter (4B, big-end) | chain[0] (20B)| chain[1] (20B)| ... | chain[39] (20B)|
//	+-----------------------+---------------+---------------+-----+----------------+
const (
	chains      = 2 * n           // 40 chains: two 4-bit nibbles per byte of a 20-byte digest
	chainLength = 16              // positions 0..15 per chain (Winternitz parameter w = 16)
	chainEnd    = chainLength - 1 // position 15: public endpoint of every chain
	targetSum   = 375             // required sum of all 40 digits (verifier walks 40*15 - 375 = 225 steps)
	counterLen  = 4               // byte length of the big-endian grinding counter

	wotsSigSize = counterLen + chains*n // 804 bytes total
)

// digits hashes msgNode with counter under addressEncoding and unpacks the
// first n bytes (160 bits) of Keccak-256(P || address || msgNode || counter)
// into 40 4-bit chain positions (most-significant nibble first), returning the
// digits and their sum.
func (h *hasher) digits(layer byte, tree uint64, leaf uint32, msgNode *node, counter []byte) (chainDigits [chains]byte, sum int) {
	// layer=layer, tree=tree, typ=ENCODING,
	// keypair=leaf, word2=0, word3=0.
	h.setAddress(layer, tree, addressEncoding, leaf, 0, 0)
	copy(h.buf[offPayload:], msgNode[:])
	copy(h.buf[offPayload+n:], counter)
	h.keccak(n + counterLen)

	for byteIdx, digestByte := range h.out[:n] {
		highNibble, lowNibble := digestByte>>4, digestByte&0x0f
		chainDigits[2*byteIdx] = highNibble
		chainDigits[2*byteIdx+1] = lowNibble
		sum += int(highNibble) + int(lowNibble)
	}
	return chainDigits, sum
}

// chain walks a single WOTS+C hash chain (chainIdx) of the one-time key at
// (layer, tree, leaf) forward from position fromPos to toPos, applying
// (toPos - fromPos) tweakable hashes. Each step pos -> pos+1 hashes currNode
// under addressChain with word2 = chainIdx and word3 = pos.
func (h *hasher) chain(layer byte, tree uint64, leaf, chainIdx uint32, currNode node, fromPos, toPos byte) node {
	for pos := fromPos; pos < toPos; pos++ {
		// layer=layer, tree=tree, typ=CHAIN,
		// keypair=leaf, word2=chainIdx, word3=pos.
		h.setAddress(layer, tree, addressChain, leaf, chainIdx, uint32(pos))
		currNode = h.thNode(&currNode)
	}
	return currNode
}

// wotsStarts derives all 40 secret chain start nodes (position 0, 20 bytes each)
// for the one-time key at (layer, tree, leaf) via SHAKE256(P || address || seed).
func (h *hasher) wotsStarts(seed []byte, layer byte, tree uint64, leaf uint32) (starts [chains * n]byte) {
	// layer=layer, tree=tree, typ=WOTS_PRF,
	// keypair=leaf, word2=0, word3=0.
	h.setAddress(layer, tree, addressWotsPrf, leaf, 0, 0)
	h.secrets(seed, starts[:])
	return starts
}

// wotsPkFromEnds compresses the 40 chain end nodes (position 15, 800 bytes total)
// of a one-time key into a single 20-byte Merkle leaf public key.
func (h *hasher) wotsPkFromEnds(layer byte, tree uint64, leaf uint32, ends *[chains * n]byte) node {
	// layer=layer, tree=tree, typ=WOTS_PK,
	// keypair=leaf, word2=0, word3=0.
	h.setAddress(layer, tree, addressWotsPk, leaf, 0, 0)
	copy(h.buf[offPayload:], ends[:])
	return h.th(chains * n)
}

// wotsPk computes the 20-byte Merkle leaf public key of the one-time key at
// (layer, tree, leaf) by deriving its 40 secret chain starts (position 0),
// walking every chain to chainEnd (position 15), and compressing the ends.
func (h *hasher) wotsPk(seed []byte, layer byte, tree uint64, leaf uint32) node {
	starts := h.wotsStarts(seed, layer, tree, leaf)
	var ends [chains * n]byte
	for chainIdx := range chains {
		start := node(starts[chainIdx*n : (chainIdx+1)*n])
		end := h.chain(layer, tree, leaf, uint32(chainIdx), start, 0, chainEnd)
		copy(ends[chainIdx*n:(chainIdx+1)*n], end[:])
	}
	return h.wotsPkFromEnds(layer, tree, leaf, &ends)
}

// wotsSign computes an 804-byte WOTS+C one-time signature of msgNode using the
// key at (layer, tree, leaf) and appends it to dst.
//
// Signing proceeds in two phases:
//
//  1. Counter grinding: try counter = 0, 1, 2, ... (big-endian uint32) until
//     the 40 4-bit digits of Keccak-256(P || address || msgNode || counter) sum
//     to targetSum (375). Fixing the digit sum eliminates separate checksum chains.
//
//  2. Chain walking: derive the 40 secret chain starts (position 0) from seed,
//     walk each chain forward by targetDigits[chainIdx] steps, and append
//     counter (4B) || chain[0] (20B) || ... || chain[39] (20B).
func (h *hasher) wotsSign(dst, seed []byte, layer byte, tree uint64, leaf uint32, msgNode *node) ([]byte, error) {
	// Phase 1: Grind a 4-byte counter until the 40 message digits sum to targetSum.
	var (
		counter      [counterLen]byte
		targetDigits [chains]byte
		sum          int
	)
	for tries := uint64(0); ; tries++ {
		if tries > maxTries {
			return nil, errGrind
		}
		binary.BigEndian.PutUint32(counter[:], uint32(tries))
		targetDigits, sum = h.digits(layer, tree, leaf, msgNode, counter[:])
		if sum == targetSum {
			break
		}
	}

	// Phase 2: Derive secret chain starts and walk each chain to targetDigits[chainIdx].
	starts := h.wotsStarts(seed, layer, tree, leaf)
	dst = append(dst, counter[:]...)
	for chainIdx := range chains {
		start := node(starts[chainIdx*n : (chainIdx+1)*n])
		sigNode := h.chain(layer, tree, leaf, uint32(chainIdx), start, 0, targetDigits[chainIdx])
		dst = append(dst, sigNode[:]...)
	}
	return dst, nil
}

// wotsPkFromSig verifies an 804-byte WOTS+C signature of msgNode by recovering
// the 20-byte Merkle leaf public key of the one-time key at (layer, tree, leaf).
// It returns (_, false) if the counter's digit sum does not equal targetSum.
//
// Verification mirrors wotsSign:
//  1. Split sig into its 4-byte counter and 40 20-byte chain nodes, recompute
//     the 40 4-bit digits for (msgNode, counter), and enforce sum == targetSum (375).
//  2. For each chain, walk from the signed node (at position targetDigits[chainIdx])
//     the remaining (15 - targetDigits[chainIdx]) steps to reach chainEnd (position 15).
//     Across all 40 chains, verification always performs 40*15 - 375 = 225 hashes.
//  3. Compress all 40 recovered chain endpoints into the candidate Merkle leaf.
func (h *hasher) wotsPkFromSig(layer byte, tree uint64, leaf uint32, msgNode *node, sig []byte) (node, bool) {
	counter, chainNodes := sig[:counterLen], sig[counterLen:]

	// Step 1: Recompute the 40 chain digits and enforce the fixed targetSum.
	targetDigits, sum := h.digits(layer, tree, leaf, msgNode, counter)
	if sum != targetSum {
		return node{}, false
	}

	// Step 2: Complete each chain from position targetDigits[chainIdx] to chainEnd (15).
	var ends [chains * n]byte
	for chainIdx := range chains {
		sigNode := node(chainNodes[chainIdx*n : (chainIdx+1)*n])
		end := h.chain(layer, tree, leaf, uint32(chainIdx), sigNode, targetDigits[chainIdx], chainEnd)
		copy(ends[chainIdx*n:(chainIdx+1)*n], end[:])
	}

	// Step 3: Compress the 40 chain endpoints into the WOTS+C leaf public key.
	return h.wotsPkFromEnds(layer, tree, leaf, &ends), true
}
