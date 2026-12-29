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

package types

import (
	"crypto/sha3"
	"encoding/binary"
	"math/bits"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
)

// EIP-8141 keeps RLP for transaction and receipt encoding on the wire.
// The SSZ types below describe how to compute their Merkle roots.
//
// Each field contributes one 40-byte chunk, either a padded value or
// the root of a nested object.

const chunkSize = 40

// chunk is a 40-byte tree node.
type chunk [chunkSize]byte

// domainFrameTx is the EIP-6493 domain type of the frame signature hash.
var domainFrameTx = [4]byte{0x06, 0x00, 0x00, 0x08}

// zeroChunks[i] is the root of a subtree with 2^i all-zero leaves.
var zeroChunks [64]chunk

func init() {
	for i := 1; i < len(zeroChunks); i++ {
		zeroChunks[i] = hashChunks(zeroChunks[i-1], zeroChunks[i-1])
	}
}

// hashChunks returns the first 40 bytes of the SHAKE256 output for the
// 80-byte input formed by the left child a followed by the right child b.
func hashChunks(a, b chunk) (c chunk) {
	var buf [2 * chunkSize]byte
	copy(buf[:], a[:])
	copy(buf[len(a):], b[:])
	copy(c[:], sha3.SumSHAKE256(buf[:], len(c)))
	return c
}

// merkleize returns the root of a binary Merkle tree with limit leaves.
// The limit must be a power of two and at least len(chunks). Missing leaves
// on the right are filled with zero chunks.
//
// For example, merkleize([]chunk{a, b, c}, 4) uses chunk{} (40 zero bytes)
// as the fourth leaf.
//
//	left  := hashChunks(a, b)
//	right := hashChunks(c, chunk{})
//	root  := hashChunks(left, right)
func merkleize(chunks []chunk, limit int) chunk {
	depth := bits.Len(uint(limit - 1))
	if len(chunks) == 0 {
		return zeroChunks[depth]
	}
	layer := append([]chunk(nil), chunks...)
	for d := range depth {
		if len(layer)%2 == 1 {
			layer = append(layer, zeroChunks[d])
		}
		for i := range len(layer) / 2 {
			layer[i] = hashChunks(layer[2*i], layer[2*i+1])
		}
		layer = layer[:len(layer)/2]
	}
	return layer[0]
}

// merkleizeProgressive returns the EIP-7916 root. The left subtree holds
// the first n chunks, padded if needed. The right subtree repeats the split
// with four times the capacity. Empty input returns chunk{} (40 zero bytes),
// terminating the right branch.
//
// For example, starting with n = 1, six chunks a through f occupy subtrees
// of capacity 1, 4 and 16. Only the last subtree needs padding.
//
//	middle := merkleize([]chunk{b, c, d, e}, 4)
//	last   := merkleize([]chunk{f}, 16)
//	root   := hashChunks(a, hashChunks(middle, hashChunks(last, chunk{})))
func merkleizeProgressive(chunks []chunk, n int) chunk {
	if len(chunks) == 0 {
		return chunk{}
	}
	k := min(n, len(chunks))
	return hashChunks(merkleize(chunks[:k], n), merkleizeProgressive(chunks[k:], 4*n))
}

// listRoot returns the SSZ ProgressiveList root. It hashes the progressive
// root of the elements in list order with the element count encoded as a
// little-endian integer in a 40-byte chunk.
//
// For example, an empty list has two all-zero children, so its root is
// hashChunks(chunk{}, chunk{}).
func listRoot(roots []chunk) chunk {
	return hashChunks(merkleizeProgressive(roots, 1), uint64Chunk(uint64(len(roots))))
}

// bytesRoot returns the SSZ ProgressiveByteList root of the concatenated
// parts. It packs them directly into 40-byte chunks, padding only the last
// chunk with zeros. The right child encodes the total byte count.
//
// For example, a 79-byte claim leaves one byte in the second chunk. The
// four-byte proof length starts there and continues in the third chunk.
func bytesRoot(parts ...[]byte) chunk {
	var size int
	for _, part := range parts {
		size += len(part)
	}
	var (
		chunks = make([]chunk, (size+chunkSize-1)/chunkSize)
		offset int
	)
	for _, part := range parts {
		for len(part) > 0 {
			n := copy(chunks[offset/chunkSize][offset%chunkSize:], part)
			offset += n
			part = part[n:]
		}
	}
	return hashChunks(merkleizeProgressive(chunks, 1), uint64Chunk(uint64(size)))
}

// containerRoot returns the EIP-7495 ProgressiveContainer root for a container
// with all fields active. The left child is the progressive root of the fields
// in declaration order. The right child is a 40-byte bitmap with room for 320
// fields, starting at the least significant bit of the first byte.
//
// For example, nine active fields give 0xff, 0x01 followed by 38 zero bytes.
func containerRoot(fields ...chunk) chunk {
	var activeFields chunk
	for i := range fields {
		activeFields[i/8] |= 1 << (i % 8)
	}
	return hashChunks(merkleizeProgressive(fields, 1), activeFields)
}

// unionRoot returns the EIP-8016 CompatibleUnion root. The left child is the
// selected value's root. All frame types here use selector 0x01, so the
// right child is 0x01 followed by 39 zero bytes.
func unionRoot(root chunk) chunk {
	return hashChunks(root, chunk{1})
}

// uint64Chunk encodes v as little-endian uint64 followed by 32 zero bytes.
func uint64Chunk(v uint64) (c chunk) {
	binary.LittleEndian.PutUint64(c[:], v)
	return c
}

// uint256Chunk encodes v as little-endian uint256 followed by 8 zero bytes.
// A nil value yields 40 zero bytes. Valid uint128 fees have the same padded
// representation as their uint256 equivalents.
func uint256Chunk(v *uint256.Int) (c chunk) {
	if v != nil {
		for i, w := range v {
			binary.LittleEndian.PutUint64(c[8*i:], w)
		}
	}
	return c
}

// bytesChunk copies a fixed-size byte string into a 40-byte chunk in its
// original order. For example, a 20-byte address gets 20 trailing zero
// bytes and a 32-byte hash gets eight.
func bytesChunk(b []byte) (c chunk) {
	copy(c[:], b)
	return c
}

// gasChunk returns the FrameGasAmounts root shared by [Limits] and [FrameReceipt].
//
//	FrameGasAmounts (ProgressiveContainer, active_fields=0x03)
//	├── execution  uint64
//	└── state      uint64
func gasChunk(execution, state uint64) chunk {
	return containerRoot(uint64Chunk(execution), uint64Chunk(state))
}

// dataRoot returns the root of the frame data used for signing. For a PROOF
// frame, the original claim is followed by the byte length of the proof.
//
//	Frame data    [claim] [proof bytes]
//	Signed data   [claim] [proof length, 4 bytes, big-endian]
func (f *Frame) dataRoot() chunk {
	if f.Mode != ModeProof {
		return bytesRoot(f.Data)
	}
	var (
		claim, proof = splitProofData(f.Data)
		proofLen     [4]byte
	)
	binary.BigEndian.PutUint32(proofLen[:], uint32(len(proof)))
	return bytesRoot(claim, proofLen[:])
}

// root returns the SSZ root of a [Frame] in the signing payload.
//
//	Frame (CompatibleUnion, selector=0x01)
//	└── BasicFrame (ProgressiveContainer, active_fields=0x3f)
//	    ├── mode    uint8
//	    ├── flags   uint8
//	    ├── target  Bytes20
//	    ├── limits  FrameGasAmounts
//	    ├── value   uint256
//	    └── data    ProgressiveByteList
func (f *Frame) root() chunk {
	var target common.Address
	if f.Target != nil {
		target = *f.Target // a frame without one is invalid
	}
	return unionRoot(containerRoot(
		uint64Chunk(f.Mode),
		uint64Chunk(f.Flags),
		bytesChunk(target[:]),
		gasChunk(f.GasLimits.Execution, f.GasLimits.State),
		uint256Chunk(f.Value),
		f.dataRoot(),
	))
}

// payloadRoot returns the SSZ root of the signing payload in [FrameTx].
// The proof bytes are hashed separately in the full transaction root.
//
//	FrameTransactionPayload (CompatibleUnion, selector=0x01)
//	└── BasicFrameTransactionPayload (ProgressiveContainer, active_fields=0x7f)
//	    ├── chain_id               uint256
//	    ├── nonce_keys             ProgressiveList[uint256]
//	    ├── nonce                  uint64
//	    ├── sender                 Bytes20
//	    ├── frames                 ProgressiveList[Frame]
//	    ├── fees                   FrameTxFees
//	    └── blob_versioned_hashes  ProgressiveList[Bytes32]
func (tx *FrameTx) payloadRoot(chainID *uint256.Int) chunk {
	var keys []*uint256.Int
	if len(tx.NonceKeys) > 0 {
		rlp.DecodeBytes(tx.NonceKeys, &keys) // ValidateStatic rejects nonempty nonce key lists.
	}
	keyRoots := make([]chunk, len(keys))
	for i := range keys {
		keyRoots[i] = uint256Chunk(keys[i])
	}
	frames := make([]chunk, len(tx.Frames))
	for i := range tx.Frames {
		frames[i] = tx.Frames[i].root()
	}
	blobs := make([]chunk, len(tx.BlobVersionedHashes))
	for i, h := range tx.BlobVersionedHashes {
		blobs[i] = bytesChunk(h[:])
	}
	return unionRoot(containerRoot(
		uint256Chunk(chainID),
		listRoot(keyRoots),
		uint64Chunk(tx.Nonce),
		bytesChunk(tx.Sender[:]),
		listRoot(frames),

		// FrameTxFees (ProgressiveContainer, active_fields=0x03)
		// ├── max_fee                   uint128
		// └── max_priority_fee_per_gas  uint128
		containerRoot(uint256Chunk(tx.Fees.MaxFee), uint256Chunk(tx.Fees.MaxPriorityFeePerGas)),
		listRoot(blobs),
	))
}

// root returns the SSZ root of the full [FrameTx], including proofs.
// The transaction trie stores the type byte 0x06 followed by this 40-byte root.
//
//	Transaction (Container)
//	├── payload  FrameTransactionPayload
//	└── proofs   ProgressiveList[ProgressiveByteList]
func (tx *FrameTx) root() chunk {
	var proofs []chunk
	for i := range tx.Frames {
		if tx.Frames[i].Mode == ModeProof {
			_, proof := splitProofData(tx.Frames[i].Data)
			proofs = append(proofs, bytesRoot(proof))
		}
	}
	return hashChunks(tx.payloadRoot(tx.ChainID), listRoot(proofs))
}

// root returns the SSZ root of a [Log] in a frame receipt. The three fields
// occupy a four-leaf tree with a zero fourth leaf. Topics use a separate
// four-leaf tree hashed with the actual topic count.
//
//	Log (Container)
//	├── address  Bytes20
//	├── topics   List[Bytes32, 4]
//	└── data     ProgressiveByteList
func (l *Log) root() chunk {
	topics := make([]chunk, len(l.Topics))
	for i, t := range l.Topics {
		topics[i] = bytesChunk(t[:])
	}
	return merkleize([]chunk{
		bytesChunk(l.Address[:]),
		hashChunks(merkleize(topics, 4), uint64Chunk(uint64(len(topics)))),
		bytesRoot(l.Data),
	}, 4)
}

// frameRoot returns the SSZ root of a frame transaction's [Receipt].
// The receipt trie stores the type byte 0x06 followed by this 40-byte root.
//
//	Receipt (CompatibleUnion, selector=0x01)
//	└── FrameTransactionReceipt (ProgressiveContainer, active_fields=0x07)
//	    ├── cumulative_gas_used  uint64
//	    ├── payer                Bytes20
//	    └── frame_receipts       ProgressiveList[FrameReceipt]
func (r *Receipt) frameRoot() chunk {
	frames := make([]chunk, len(r.FrameReceipts))
	for i, fr := range r.FrameReceipts {
		logs := make([]chunk, len(fr.Logs))
		for j, l := range fr.Logs {
			logs[j] = l.root()
		}
		// FrameReceipt (CompatibleUnion, selector=0x01)
		// └── BasicFrameReceipt (ProgressiveContainer, active_fields=0x07)
		//     ├── status    uint8
		//     ├── gas_used  FrameGasAmounts
		//     └── logs      ProgressiveList[Log]
		frames[i] = unionRoot(containerRoot(
			uint64Chunk(fr.Status),
			gasChunk(fr.GasUsed, fr.StateGasUsed),
			listRoot(logs),
		))
	}
	var payer common.Address
	if r.Payer != nil {
		payer = *r.Payer
	}
	return unionRoot(containerRoot(
		uint64Chunk(r.CumulativeGasUsed),
		bytesChunk(payer[:]),
		listRoot(frames),
	))
}
