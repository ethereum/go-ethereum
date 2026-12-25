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
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
)

// EIP-8141 hashes frame transactions and their receipts as SSZ trees of
// 40-byte chunks, with SHAKE256 as the node hash (EIP-6493). Only the roots
// are SSZ: the transactions are still encoded in RLP.

// chunk is a 40-byte tree node.
type chunk [40]byte

// domainFrameTx is the EIP-6493 domain type of the frame signature hash.
var domainFrameTx = [4]byte{0x06, 0x00, 0x00, 0x08}

// zeroChunks[i] is the root of a tree of 2^i zero chunks.
var zeroChunks [64]chunk

func init() {
	for i := 1; i < len(zeroChunks); i++ {
		zeroChunks[i] = hashChunks(zeroChunks[i-1], zeroChunks[i-1])
	}
}

func hashChunks(a, b chunk) (c chunk) {
	var buf [2 * len(chunk{})]byte
	copy(buf[:], a[:])
	copy(buf[len(a):], b[:])
	copy(c[:], sha3.SumSHAKE256(buf[:], len(c)))
	return c
}

// merkleize is the root of the chunks padded with zero chunks to limit, a
// power of two.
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

// merkleizeProgressive is merkleize_progressive of EIP-7916: a subtree of n
// chunks on the left, the remaining chunks in subtrees four times larger on
// the right.
func merkleizeProgressive(chunks []chunk, n int) chunk {
	if len(chunks) == 0 {
		return chunk{}
	}
	k := min(n, len(chunks))
	return hashChunks(merkleize(chunks[:k], n), merkleizeProgressive(chunks[k:], 4*n))
}

// listRoot is the root of a ProgressiveList of elements with the given roots.
func listRoot(roots []chunk) chunk {
	return hashChunks(merkleizeProgressive(roots, 1), uint64Chunk(uint64(len(roots))))
}

// bytesRoot is the root of a ProgressiveByteList.
func bytesRoot(b []byte) chunk {
	chunks := make([]chunk, (len(b)+len(chunk{})-1)/len(chunk{}))
	for i := range chunks {
		copy(chunks[i][:], b[len(chunk{})*i:])
	}
	return hashChunks(merkleizeProgressive(chunks, 1), uint64Chunk(uint64(len(b))))
}

// containerRoot is the root of an EIP-7495 ProgressiveContainer whose fields
// are all active.
func containerRoot(fields ...chunk) chunk {
	return hashChunks(merkleizeProgressive(fields, 1), chunk{byte(1)<<len(fields) - 1})
}

// unionRoot is the root of an EIP-8016 CompatibleUnion holding its first
// variant.
func unionRoot(root chunk) chunk {
	return hashChunks(root, chunk{1})
}

func uint64Chunk(v uint64) (c chunk) {
	binary.LittleEndian.PutUint64(c[:], v)
	return c
}

// uint256Chunk also serves the uint128 fees: a fee that fits is the same chunk,
// and one that doesn't makes the transaction invalid.
func uint256Chunk(v *uint256.Int) (c chunk) {
	if v != nil {
		for i, w := range v {
			binary.LittleEndian.PutUint64(c[8*i:], w)
		}
	}
	return c
}

func bytesChunk(b []byte) (c chunk) {
	copy(c[:], b)
	return c
}

func gasChunk(execution, state uint64) chunk {
	return containerRoot(uint64Chunk(execution), uint64Chunk(state))
}

// proofPayload returns the data a proof frame contributes to the payload, its
// claim followed by its proof length in four big-endian bytes.
func proofPayload(data []byte) []byte {
	claim, proof := splitProofData(data)
	return binary.BigEndian.AppendUint32(slices.Clip(claim), uint32(len(proof)))
}

func (f *Frame) root() chunk {
	data := f.Data
	if f.Mode == ModeProof {
		data = proofPayload(data)
	}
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
		bytesRoot(data),
	))
}

// payloadRoot is the root of the transaction without its proofs.
func (tx *FrameTx) payloadRoot(chainID *uint256.Int) chunk {
	var keys []*uint256.Int
	if len(tx.NonceKeys) > 0 {
		rlp.DecodeBytes(tx.NonceKeys, &keys) // keys are only valid empty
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
		containerRoot(uint256Chunk(tx.Fees.MaxFee), uint256Chunk(tx.Fees.MaxPriorityFeePerGas)),
		listRoot(blobs),
	))
}

// root is the root of the transaction, proofs included, which the
// transactions trie holds.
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

// frameRoot is the root of a frame transaction receipt, which the receipts
// trie holds.
func (r *Receipt) frameRoot() chunk {
	frames := make([]chunk, len(r.FrameReceipts))
	for i, fr := range r.FrameReceipts {
		logs := make([]chunk, len(fr.Logs))
		for j, l := range fr.Logs {
			logs[j] = l.root()
		}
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
