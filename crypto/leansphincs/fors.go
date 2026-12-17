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

// FORS (Forest of Random Subsets) few-time signature parameters.
// Each leaf (htTree, htLeaf) of hypertree layer 0 owns an independent FORS
// instance consisting of 16 Merkle trees (forsTreeIdx = 0..15), each of height
// 10 (1024 secret leaves).
//
// Serialized FORS signature layout (forsSigSize = 16 * 11 * 18 = 3,168 bytes):
//
//	+-----------------------------------+-----+------------------------------------+
//	| opening[0]: secret (18B)          | ... | opening[15]: secret (18B)          |
//	|           + 10-node path (180B)   |     |            + 10-node path (180B)   |
//	+-----------------------------------+-----+------------------------------------+
const (
	forsTrees  = 16
	forsHeight = 10

	forsOpeningSize = (forsHeight + 1) * n // 198B: 1 revealed secret + 10 sibling hashes
	forsSigSize     = forsTrees * forsOpeningSize
)

// setForsAddress sets the tweakable hash address for nodeIdx at Merkle height
// (0 = leaf, 10 = root) inside forsTreeIdx (0..15) of the FORS instance owned
// by hypertree bottom-layer position (layer=0, htTree, htLeaf).
//
// Why flatNodeIdx? The 22-byte address only has two remaining 4-byte slots
// (word2 and word3) after storing (layer=0, htTree, type, htLeaf): word2 holds
// height, while word3 packs (forsTreeIdx, nodeIdx) into one continuous
// left-to-right index across all 16 trees at that height (where each tree has
// width 2^(10 - height)):
//
//	height 0  (1024 nodes/tree): tree 0 -> [0..1023], tree 1 -> [1024..2047], ...
//	height 1  ( 512 nodes/tree): tree 0 -> [0..511],  tree 1 -> [512..1023],  ...
//	...
//	height 10 (   1 root/tree ): tree 0 -> [0],       tree 1 -> [1], ..., tree 15 -> [15]
func (h *hasher) setForsAddress(htTree uint64, htLeaf, forsTreeIdx, height, nodeIdx uint32) {
	flatNodeIdx := forsTreeIdx<<(forsHeight-height) + nodeIdx

	// layer=0, tree=htTree, typ=FORS_TREE, keypair=htLeaf,
	// word2=height, word3=flatNodeIdx (c * 2^(A - z) + i in the spec).
	h.setAddress(0, htTree, addressForsTree, htLeaf, height, flatNodeIdx)
}

// forsPkFromRoots compresses the 16 FORS Merkle tree roots (288 bytes) into
// the single 18-byte FORS public key signed by layer-0 WOTS+C.
func (h *hasher) forsPkFromRoots(htTree uint64, htLeaf uint32, roots *[forsTrees * n]byte) node {
	// layer=0, tree=htTree, typ=FORS_ROOTS,
	// keypair=htLeaf, word2=0, word3=0.
	h.setAddress(0, htTree, addressForsRoots, htLeaf, 0, 0)
	copy(h.buf[offPayload:], roots[:])
	return h.th(forsTrees * n)
}

// forsPkFromSig verifies a 3,168-byte FORS signature against the 16 10-bit
// message leafIndices by hashing each revealed secret into a leaf, climbing its
// 10-level authentication path to recover that tree's root, and compressing all
// 16 roots into the candidate 18-byte FORS public key.
func (h *hasher) forsPkFromSig(htTree uint64, htLeaf uint32, leafIndices *[forsTrees]uint32, sig []byte) node {
	var roots [forsTrees * n]byte
	for forsTreeIdx := range uint32(forsTrees) {
		opening := sig[forsTreeIdx*forsOpeningSize : (forsTreeIdx+1)*forsOpeningSize]
		chosenLeafIdx := leafIndices[forsTreeIdx]

		// Hash the revealed 18-byte secret into its leaf at height 0.
		h.setForsAddress(htTree, htLeaf, forsTreeIdx, 0, chosenLeafIdx)
		revealedSecret := node(opening[:n])
		leafNode := h.thNode(&revealedSecret)

		// Climb the 10-level Merkle path to reconstruct forsTreeIdx's root.
		authPath := opening[n:]
		treeRoot := h.climb(leafNode, chosenLeafIdx, authPath, func(height, nodeIdx uint32) {
			h.setForsAddress(htTree, htLeaf, forsTreeIdx, height, nodeIdx)
		})
		copy(roots[forsTreeIdx*n:(forsTreeIdx+1)*n], treeRoot[:])
	}
	return h.forsPkFromRoots(htTree, htLeaf, &roots)
}

// forsSign derives all 16 FORS trees at bottom-layer position (htTree, htLeaf)
// from seed on the fly, appends the 16 openings for leafIndices[0..15] to dst,
// and returns the 18-byte FORS public key (to be signed by layer-0 WOTS+C).
func (h *hasher) forsSign(dst, seed []byte, htTree uint64, htLeaf uint32, leafIndices *[forsTrees]uint32) ([]byte, node) {
	var (
		roots       [forsTrees * n]byte
		treeSecrets [(1 << forsHeight) * n]byte // 1024 * 18 = 18,432B buffer for one tree's secrets
	)
	for forsTreeIdx := range uint32(forsTrees) {
		// 1. Derive all 1024 raw 18-byte secrets of FORS tree forsTreeIdx in one
		//    SHAKE256 stream, keyed by the flat index of this tree's 0th leaf
		//    (forsTreeIdx * 2^10 = 0, 1024, 2048, ...).
		firstLeafFlatIdx := forsTreeIdx << forsHeight

		// layer=0, tree=htTree, typ=FORS_PRF, keypair=htLeaf,
		// word2=0, word3=firstLeafFlatIdx (c * 2^A in the spec).
		h.setAddress(0, htTree, addressForsPrf, htLeaf, 0, firstLeafFlatIdx)
		h.secrets(seed, treeSecrets[:])

		// 2. Hash each raw secret once into its Merkle leaf (so sibling hashes in
		//    the auth path never expose adjacent unrevealed secrets), then build the tree.
		leaves := make([]node, 1<<forsHeight)
		for leafIdx := range leaves {
			h.setForsAddress(htTree, htLeaf, forsTreeIdx, 0, uint32(leafIdx))
			rawSecret := node(treeSecrets[leafIdx*n : (leafIdx+1)*n])
			leaves[leafIdx] = h.thNode(&rawSecret)
		}
		levels := h.merkleize(leaves, func(height, nodeIdx uint32) {
			h.setForsAddress(htTree, htLeaf, forsTreeIdx, height, nodeIdx)
		})
		copy(roots[forsTreeIdx*n:(forsTreeIdx+1)*n], levels[forsHeight][0][:])

		// 3. Reveal the single chosen secret leafIndices[forsTreeIdx] and its 10 sibling hashes.
		chosenLeafIdx := leafIndices[forsTreeIdx]
		dst = append(dst, treeSecrets[chosenLeafIdx*n:(chosenLeafIdx+1)*n]...)
		dst = path(dst, levels, chosenLeafIdx)
	}
	return dst, h.forsPkFromRoots(htTree, htLeaf, &roots)
}
