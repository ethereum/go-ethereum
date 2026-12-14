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

// Address types (domain separators placed in the 1-byte type field of the
// 22-byte address). Types 0..6 match FIPS 205; types 7..9 are leanSPHINCS
// extensions.
//
// They split into two roles:
//   - Tweakable hashing (Keccak-256 via th / keccak, shared by signer & verifier):
//     types 0, 1, 2, 3, 4, 7.
//   - Secret derivation from the 32-byte master seed (SHAKE256 via secrets,
//     used only off-chain during GenerateKey / Sign): types 5, 6, 8, 9.
const (
	addressChain     byte = 0 // WOTS+C hash chain step (word2 = chainIdx, word3 = pos)
	addressWotsPk    byte = 1 // WOTS+C leaf public key compressed from 36 chain ends
	addressTree      byte = 2 // Hypertree Merkle internal node (word2 = height, word3 = index)
	addressForsTree  byte = 3 // FORS leaf (height=0) or Merkle internal node (height=1..10)
	addressForsRoots byte = 4 // FORS public key compressed from its 16 tree roots
	addressWotsPrf   byte = 5 // PRF: derives 36 secret WOTS+C chain starts from seed
	addressForsPrf   byte = 6 // PRF: derives 1024 secret FORS leaves of one tree from seed
	addressEncoding  byte = 7 // WOTS+C message+counter hashing into 36 4-bit digits
	addressSurrogate byte = 8 // PRF: derives top-tree surrogate sibling nodes from seed
	addressKeys      byte = 9 // PRF: derives public seed P and message PRF key from seed
)

// Layout of hasher.buf — a single reusable scratch buffer shared by all
// tweakable Keccak-256 calls (to avoid heap allocations):
//
//   - Bytes [0..40) are the fixed 40-byte header: P (18B) || address (22B)
//     (called ADRSc in FIPS 205 Section 11.2).
//   - Bytes [40..) (starting at offPayload) are the variable payload slot,
//     whose contents depend on address.type:
//       * addressChain (0):     1 chain node (18B)
//       * addressWotsPk (1):    36 WOTS+C chain ends (648B, max payload)
//       * addressTree (2):      left (18B) || right (18B) Merkle children (36B)
//       * addressForsTree (3):  1 FORS secret (18B) or left || right (36B)
//       * addressForsRoots (4): 16 FORS tree roots (288B)
//       * addressEncoding (7):  msgNode (18B) || counter (4B) (22B)
//
//	+---------+--------------------------------------------------------------+---------------+
//	| P (18B) |                   address (22B, big-endian)                  | payload (var) |
//	| [0..18) | layer(1) | tree(8) | type(1) | keyPair(4) | word2(4)|word3(4)| [40..40+len)  |
//	+---------+----------+---------+---------+------------+---------+--------+---------------+
//	0         18         19        27        28           32        36       40
const (
	offLayer   = n
	offTree    = n + 1
	offType    = n + 9
	offKeyPair = n + 10
	offWord2   = n + 14 // chain index (WOTS+C) or tree height (Merkle / FORS)
	offWord3   = n + 18 // chain position (WOTS+C) or node index (Merkle / FORS)
	offPayload = n + 22
)

// hasher owns one Keccak state and the input buffer of the tweakable hash, so
// that verification does not allocate. The largest payload is the 36 chain
// ends of a one-time key.
type hasher struct {
	kh  crypto.KeccakState
	buf [offPayload + chains*n]byte
	out [32]byte
}

func newHasher(pubSeed []byte) *hasher {
	h := &hasher{kh: crypto.NewKeccakState()}
	copy(h.buf[:n], pubSeed)
	return h
}

// setAddress writes the 22-byte compressed address into h.buf[18:40] as specified by
// adrs layer tree typ keypair word2 word3 in Scheme/Spec.lean. The fields are
// big-endian and occupy 1, 8, 1, 4, 4 and 4 bytes respectively. Lean defaults
// omitted keypair, word2 and word3 arguments to zero.
//
// layer is the hypertree layer (0 = bottom, 1 = middle, 2 = top).
// tree is the tree index within that layer. The top layer has only tree 0.
// leaf is the leaf index within that tree. For leaf-specific addresses, callers
// pass leaf as keyPair.
//
// https://github.com/ethereum/lean-sphincs/blob/a6d1db60a25539857124079b45ddc0c08d9fca65/formal/Scheme/Spec.lean#L102-L105
func (h *hasher) setAddress(layer byte, tree uint64, typ byte, keyPair, word2, word3 uint32) {
	h.buf[offLayer] = layer
	binary.BigEndian.PutUint64(h.buf[offTree:], tree)
	h.buf[offType] = typ
	binary.BigEndian.PutUint32(h.buf[offKeyPair:], keyPair)
	binary.BigEndian.PutUint32(h.buf[offWord2:], word2)
	binary.BigEndian.PutUint32(h.buf[offWord3:], word3)
}

// keccak computes Keccak-256 over the 40-byte header plus payloadLen bytes at
// buf[offPayload:], writing the 32-byte digest into h.out.
func (h *hasher) keccak(payloadLen int) {
	h.kh.Reset()
	h.kh.Write(h.buf[:offPayload+payloadLen])
	h.kh.Read(h.out[:]) //nolint:errcheck
}

// th is the tweakable hash: the first n bytes of Keccak-256(P || address || payload).
func (h *hasher) th(payloadLen int) (out node) {
	h.keccak(payloadLen)
	copy(out[:], h.out[:n])
	return out
}

// thNode hashes a single 18-byte node under the current address.
func (h *hasher) thNode(val *node) node {
	copy(h.buf[offPayload:], val[:])
	return h.th(n)
}

// thPair hashes the concatenation of two 18-byte sibling nodes under the current address.
func (h *hasher) thPair(left, right []byte) node {
	copy(h.buf[offPayload:], left)
	copy(h.buf[offPayload+n:], right)
	return h.th(2 * n)
}

// secrets is the core off-chain secret derivation PRF: it squeezes len(out)
// pseudorandom bytes from SHAKE256(buf[:40] || seed), where buf[:40] holds
// P (18B) || address (22B). By varying address (type + layer/tree/leaf
// coordinates), a single 32-byte seed deterministically expands into all
// account keys, top-tree surrogates, WOTS+C chain starts, and FORS leaf secrets
// on demand. On-chain verification never calls secrets.
func (h *hasher) secrets(seed, out []byte) {
	s := sha3.NewSHAKE256()
	s.Write(h.buf[:offPayload])
	s.Write(seed)
	s.Read(out)
}

// climb reconstructs a Merkle root by walking upward from leafIdx using the
// sibling hashes in authPath; setAddress configures the tree address for the
// parent node at (height, nodeIdx).
func (h *hasher) climb(currNode node, leafIdx uint32, authPath []byte, setAddress func(height, nodeIdx uint32)) node {
	for height := uint32(1); len(authPath) > 0; height++ {
		parentIdx := leafIdx >> height
		setAddress(height, parentIdx)

		sibling := authPath[:n]
		isLeftChild := (leafIdx>>(height-1))&1 == 0
		if isLeftChild {
			currNode = h.thPair(currNode[:], sibling)
		} else {
			currNode = h.thPair(sibling, currNode[:])
		}
		authPath = authPath[n:]
	}
	return currNode
}

// merkleize builds all levels of a binary Merkle tree from leaves upward
// (levels[0] = leaves, levels[top][0] = root); setAddress configures the tree
// address for each internal node at (height, nodeIdx).
func (h *hasher) merkleize(leaves []node, setAddress func(height, nodeIdx uint32)) [][]node {
	levels := [][]node{leaves}
	for height := uint32(1); len(levels[height-1]) > 1; height++ {
		children := levels[height-1]
		parents := make([]node, len(children)/2)
		for nodeIdx := range parents {
			setAddress(height, uint32(nodeIdx))
			parents[nodeIdx] = h.thPair(children[2*nodeIdx][:], children[2*nodeIdx+1][:])
		}
		levels = append(levels, parents)
	}
	return levels
}

// path appends the Merkle authentication path (sibling nodes from bottom to top)
// for leafIdx from precomputed tree levels.
func path(dst []byte, levels [][]node, leafIdx uint32) []byte {
	for height := range len(levels) - 1 {
		siblingIdx := (leafIdx >> height) ^ 1
		dst = append(dst, levels[height][siblingIdx][:]...)
	}
	return dst
}
