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

// Package leansphincs implements leanSPHINCS, the stateless hash-based
// post-quantum signature scheme proposed for Ethereum transactions.
//
// leanSPHINCS is SLH-DSA (FIPS 205) over Keccak-256 truncated to 20 bytes,
// with a WOTS+C one-time signature, a FORS few-time signature of 17 trees of
// height 10, and a three-layer hypertree of heights 5, 5 and 20. A key keeps
// only the first 2^b leaves of its top tree, the rest being replaced by
// pseudorandom surrogates, and grinds the randomizer of each signature into
// them. The package does not count signatures: a key must stay within the
// limit of its profile.
//
// The reference is the Lean specification in ethereum/lean-sphincs at commit
// 27c690a4, module formal/Scheme/Spec.lean, which evm/sphincs.py there follows.
package leansphincs

import (
	"bytes"
	"encoding/binary"
	"errors"
)

// Sizes of the scheme's byte strings.
const (
	SeedSize      = 32    // secret seed; everything else derives from it
	MessageSize   = 40    // a message
	PublicKeySize = 2 * n // P || root
	SignatureSize = n + forsSigSize + 3*(wotsSigSize) + (5+5+20)*n
)

// Profile is the height b of the subtree of the top tree a key keeps. It sets
// the cost of key generation and the number of messages a key may sign.
type Profile int

const (
	// Standard keys keep 2^10 top leaves and may serve 130,687 signing
	// requests.
	Standard Profile = 10

	// Automated keys keep all 2^20 top leaves and may serve 33,981,680 signing
	// requests; key generation takes about 640 million permutations.
	Automated Profile = 20
)

const (
	layers   = 3
	topLayer = layers - 1
	maxTries = 1<<32 - 1 // each search of the signer stops after 2^32 attempts

	tag     = "leanSPHINCS"
	context = "leanSPHINCS:160-v1"
)

// layerHeights are the heights of the hypertree layers, bottom first.
var layerHeights = [layers]uint32{5, 5, 20}

// frame is FIPS 205's framing of a message under the context:
// 0x00 || len(context) || context.
var frame = append([]byte{0, byte(len(context))}, context...)

var (
	errSeedSize    = errors.New("leansphincs: seed must be 32 bytes")
	errMessageSize = errors.New("leansphincs: message must be 40 bytes")
	errProfile     = errors.New("leansphincs: unknown profile")
	errGrind       = errors.New("leansphincs: search exhausted")
)

// position splits a 30-bit hypertree slotIdx into the (tree, leaf) coordinates
// at the given layer (0 = bottom, 1 = middle, 2 = top):
//
//	30-bit hypertree slotIdx (MSB to LSB):
//	+--------------------+-------------------+-------------------+
//	| layer 2 leaf (20b) | layer 1 leaf (5b) | layer 0 leaf (5b) |
//	+--------------------+-------------------+-------------------+
//	  bits [29..10]        bits [9..5]         bits [4..0]
//
//	- layer 0: tree = bits [29..5] (0..2^25-1), leaf = bits [4..0]  (0..31)
//	- layer 1: tree = bits [29..10](0..2^20-1), leaf = bits [9..5]  (0..31)
//	- layer 2: tree = 0,                        leaf = bits [29..10](0..2^20-1)
func position(slotIdx uint32, layer int) (tree uint64, leaf uint32) {
	shifted := slotIdx
	for lowerLayer := range layer {
		shifted >>= layerHeights[lowerLayer]
	}
	height := layerHeights[layer]
	leafMask := uint32(1<<height - 1)
	return uint64(shifted >> height), shifted & leafMask
}

// digest implements FIPS 205's H_msg = Keccak-256(randomizer || P || root || frame || msg),
// slicing the 32-byte hash output into the target coordinates for a signature:
//
//	+------------------------+-------------------------+-------------------------+------------+
//	|   hashOut[0..21] (22B) |   hashOut[22..25] (4B)  |     hashOut[26] (1B)    | [27..31]   |
//	| 17 x 10-bit FORS leaves| low 25b = bottomTreeIdx | low 5b = bottomLeafIdx  | (unused)   |
//	| (170b; low 6b unused)  |                         |                         |            |
//	+------------------------+-------------------------+-------------------------+------------+
func (h *hasher) digest(randomizer, pubKey, msg []byte) (slotIdx uint32, forsLeafIndices [forsTrees]uint32) {
	h.kh.Reset()
	h.kh.Write(randomizer)
	h.kh.Write(pubKey)
	h.kh.Write(frame)
	h.kh.Write(msg)
	h.kh.Read(h.out[:]) //nolint:errcheck

	hashOut := &h.out

	// 1. Unpack 17 contiguous 10-bit integers (MSB-first) from hashOut[0..21] (170 of
	//    its 176 bits). Because 10 bits is not byte-aligned, each index can straddle
	//    byte boundaries.
	//    We load a 3-byte (24-bit) big-endian sliding window starting at byteOffset:
	//
	//      |<───────────────── 24-bit window (3 bytes) ─────────────────>|
	//      +----------------+--------------------+-----------------------+
	//      | bitInByte      | target index (10b) | trailing bits         |
	//      | (already used) |                    | (24 - 10 - bitInByte) |
	//      +----------------+--------------------+-----------------------+
	//
	//    Shifting right drops the trailing bits; masking with 0x3ff drops bitInByte.
	const forsLeafMask = 1<<forsHeight - 1 // 0x3ff (10 bits)
	for forsTreeIdx := range forsLeafIndices {
		bitOffset := forsTreeIdx * forsHeight
		byteOffset := bitOffset / 8
		bitInByte := bitOffset % 8
		window := uint32(hashOut[byteOffset])<<16 | uint32(hashOut[byteOffset+1])<<8 | uint32(hashOut[byteOffset+2])
		rightShift := 24 - forsHeight - bitInByte
		forsLeafIndices[forsTreeIdx] = (window >> rightShift) & forsLeafMask
	}

	// 2. Per FIPS 205 §10.1, extract the bottom-layer tree index (5+20 = 25 bits)
	//    and bottom-layer leaf index (5 bits) from separate ceil-byte chunks
	//    (4 bytes mod 2^25, and 1 byte mod 2^5), then pack them into one 30-bit slotIdx.
	const forsIndexBytes = (forsTrees*forsHeight + 7) / 8 // 22
	bottomTreeIdx := binary.BigEndian.Uint32(hashOut[forsIndexBytes:]) & (1<<25 - 1)
	bottomLeafIdx := uint32(hashOut[forsIndexBytes+4]) & (1<<5 - 1)
	slotIdx = bottomTreeIdx<<5 | bottomLeafIdx
	return slotIdx, forsLeafIndices
}

// Verify reports whether sig is a valid leanSPHINCS signature of msg under
// the public key pubKey. It returns false for any malformed input.
func Verify(pubKey, msg, sig []byte) bool {
	if len(pubKey) != PublicKeySize || len(msg) != MessageSize || len(sig) != SignatureSize {
		return false
	}
	return verify(newHasher(pubKey[:n]), pubKey, msg, sig)
}

func verify(h *hasher, pubKey, msg, sig []byte) bool {
	randomizer := sig[:n]
	slotIdx, forsLeafIndices := h.digest(randomizer, pubKey, msg)

	htTree, htLeaf := position(slotIdx, 0)
	currRoot := h.forsPkFromSig(htTree, htLeaf, &forsLeafIndices, sig[n:n+forsSigSize])

	sigOffset := n + forsSigSize
	for layer := range layers {
		tree, leaf := position(slotIdx, layer)
		wotsLeaf, ok := h.wotsPkFromSig(byte(layer), tree, leaf, &currRoot, sig[sigOffset:sigOffset+wotsSigSize])
		if !ok {
			return false
		}
		sigOffset += wotsSigSize

		authPathSize := int(layerHeights[layer]) * n
		authPath := sig[sigOffset : sigOffset+authPathSize]
		currRoot = h.climb(wotsLeaf, leaf, authPath, func(height, nodeIdx uint32) {
			// layer=layer, tree=tree, typ=TREE, keypair=0,
			// word2=height, word3=nodeIdx.
			h.setAddress(byte(layer), tree, addressTree, 0, height, nodeIdx)
		})
		sigOffset += authPathSize
	}
	expectedRoot := pubKey[n:]
	return bytes.Equal(currRoot[:], expectedRoot)
}

// PrivateKey is a leanSPHINCS signing key: its seed and the nodes of the kept
// subtree of its top tree.
type PrivateKey struct {
	seed       [SeedSize]byte
	pub        [PublicKeySize]byte
	prf        [32]byte
	profile    Profile
	kept       [][]node // levels of the kept subtree, leaves first
	surrogates []node   // the top tree's nodes above the kept subtree, by height
}

// GenerateKey deterministically derives the key pair for profile from a 32-byte
// master secret seed. Different profiles produce different public keys.
//
// Key derivation only materializes the top hypertree layer (layer 2); lower
// hypertree layers (layers 0 and 1) and FORS trees are virtual and derived on
// demand during Sign.
func GenerateKey(seed []byte, profile Profile) (*PrivateKey, error) {
	if len(seed) != SeedSize {
		return nil, errSeedSize
	}
	if profile != Standard && profile != Automated {
		return nil, errProfile
	}
	k := &PrivateKey{
		profile: profile,
	}
	copy(k.seed[:], seed)

	// Step 1: Derive account-level parameters from seed via SHAKE256 (addressKeys):
	//
	//   - pubSeed P (20B): public seed placed at the front of every tweakable hash call.
	//   - prf (32B): secret key used in Sign to derive per-message randomizer R.
	//
	// Since P does not exist yet, the 20-byte P slot temporarily holds
	// "leanSPHINCS" (11B) || 0x00*8 (8B) || byte(profile) (1B).
	h := newHasher(nil)
	copy(h.buf[:n], tag)
	h.buf[n-1] = byte(profile)

	// layer=0, tree=0, typ=KEYS, keypair=0, word2=0, word3=0.
	h.setAddress(0, 0, addressKeys, 0, 0, 0)

	var derivedKeys [n + 32]byte
	h.secrets(seed, derivedKeys[:])
	pubSeed := derivedKeys[:n]

	copy(h.buf[:n], pubSeed) // install P into hasher buffer for all subsequent hashes
	copy(k.prf[:], derivedKeys[n:])

	// Step 2: Derive the first 2^profile WOTS+C leaf public keys of the top tree
	// (layer 2, tree 0) and build the kept Merkle subtree of height `profile`.
	// Lower layers (0 and 1) are NOT computed here because layer-2 leaves are
	// layer-2 WOTS+C public keys (which sign layer-1 roots later at Sign time).
	leaves := make([]node, 1<<profile)
	for leafIdx := range leaves {
		leaves[leafIdx] = h.wotsPk(seed, topLayer, 0, uint32(leafIdx))
	}
	setTopAddress := func(height, nodeIdx uint32) {
		// layer=topLayer (2), tree=0, typ=TREE, keypair=0,
		// word2=height, word3=nodeIdx.
		h.setAddress(topLayer, 0, addressTree, 0, height, nodeIdx)
	}
	k.kept = h.merkleize(leaves, setTopAddress)
	root := k.kept[profile][0]

	// Step 3: For reduced profiles (Standard: profile=10 < topHeight=20), avoid
	// computing the remaining 2^20 - 2^10 top leaves by deriving 10 pseudorandom
	// 20-byte "surrogate" right-sibling nodes from seed (addressSurrogate) to
	// climb from height 10 up to the height-20 master root.
	if topHeight := Profile(layerHeights[topLayer]); profile < topHeight {
		// layer=topLayer (2), tree=0, typ=SURROGATE, keypair=0, word2=0, word3=0.
		h.setAddress(topLayer, 0, addressSurrogate, 0, 0, 0)
		surrogateBytes := make([]byte, int(topHeight-profile)*n)
		h.secrets(seed, surrogateBytes)

		for height := profile + 1; height <= topHeight; height++ {
			surrogateIdx := int(height - profile - 1)
			surrogate := node(surrogateBytes[surrogateIdx*n : (surrogateIdx+1)*n])
			k.surrogates = append(k.surrogates, surrogate)
			setTopAddress(uint32(height), 0)
			root = h.thPair(root[:], surrogate[:])
		}
	}

	// Step 4: Assemble the 40-byte public key = P (20B) || PK.root (20B).
	copy(k.pub[:n], pubSeed)
	copy(k.pub[n:], root[:])
	return k, nil
}

// PublicKey returns the 40-byte public key P || root.
func (k *PrivateKey) PublicKey() []byte {
	return bytes.Clone(k.pub[:])
}

// Sign deterministically signs a 40-byte message, returning a 6,772-byte
// signature: R (20B) || FORS sig (3,740B) || 3 * (WOTS+C sig (804B) + Merkle path).
func (k *PrivateKey) Sign(msg []byte) ([]byte, error) {
	if len(msg) != MessageSize {
		return nil, errMessageSize
	}
	pubSeed := k.pub[:n]
	h := newHasher(pubSeed)
	seed := k.seed[:]

	// Step 1: Derive the per-message 20-byte randomizer R deterministically.
	// Start at R0 = Keccak-256(prf || P || frame || msg)[:20], and increment R
	// (mod 2^160) until H_msg(R, pub, msg) selects a hypertree slot whose
	// top-layer leaf falls inside the kept subtree [0, 2^profile).
	var r0Hash [32]byte
	h.kh.Reset()
	h.kh.Write(k.prf[:])
	h.kh.Write(pubSeed)
	h.kh.Write(frame)
	h.kh.Write(msg)
	h.kh.Read(r0Hash[:]) //nolint:errcheck

	var (
		randomizer      = node(r0Hash[:n])
		slotIdx         uint32
		forsLeafIndices [forsTrees]uint32
	)
	for tries := uint64(0); ; tries++ {
		if tries > maxTries {
			return nil, errGrind
		}
		slotIdx, forsLeafIndices = h.digest(randomizer[:], k.pub[:], msg)
		if _, topLeaf := position(slotIdx, topLayer); topLeaf < 1<<k.profile {
			break
		}
		// randomizer++ as a 160-bit big-endian integer.
		for byteIdx := n - 1; byteIdx >= 0; byteIdx-- {
			if randomizer[byteIdx]++; randomizer[byteIdx] != 0 {
				break
			}
		}
	}

	// Step 2: Derive the chosen FORS instance at bottom-layer slot (htTree, htLeaf)
	// from seed, emit the 17 secret openings, and obtain its 20B FORS public key.
	sig := make([]byte, 0, SignatureSize)
	sig = append(sig, randomizer[:]...)
	htTree, htLeaf := position(slotIdx, 0)
	sig, nodeToSign := h.forsSign(sig, seed, htTree, htLeaf, &forsLeafIndices)

	// Step 3: Climb hypertree layers 0 -> 1 -> 2. At each layer:
	//   - Derive the WOTS+C private key at (layer, tree, leaf) from seed and
	//     sign nodeToSign (FORS PK at layer 0; child Merkle root at layers 1 and 2).
	//   - Emit the Merkle authentication path for `leaf` and update nodeToSign
	//     to this tree's root for the parent layer to sign.
	var err error
	for layer := range layers {
		tree, leaf := position(slotIdx, layer)
		if sig, err = h.wotsSign(sig, seed, byte(layer), tree, leaf, &nodeToSign); err != nil {
			return nil, err
		}
		if layer == topLayer {
			// Top tree is already cached in k.kept + k.surrogates from GenerateKey.
			sig = path(sig, k.kept, leaf)
			for _, surrogate := range k.surrogates {
				sig = append(sig, surrogate[:]...)
			}
			break
		}
		// Lower subtrees (height 5 = 32 WOTS+C leaves each) are derived from
		// seed on the fly at signing time.
		leaves := make([]node, 1<<layerHeights[layer])
		for leafIdx := range leaves {
			leaves[leafIdx] = h.wotsPk(seed, byte(layer), tree, uint32(leafIdx))
		}
		levels := h.merkleize(leaves, func(height, nodeIdx uint32) {
			// layer=layer, tree=tree, typ=TREE, keypair=0,
			// word2=height, word3=nodeIdx.
			h.setAddress(byte(layer), tree, addressTree, 0, height, nodeIdx)
		})
		sig = path(sig, levels, leaf)
		nodeToSign = levels[layerHeights[layer]][0]
	}
	return sig, nil
}
