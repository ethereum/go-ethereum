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

// Package frametx implements the SSZ encoding and hashing of EIP-8141 frame
// transactions and their receipts.
package frametx

import (
	"encoding/binary"
	"math"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

const (
	txType    = 0x06
	modeProof = 3 // the frame mode of proof frames

	// Frame union selectors.
	selectorBasic        = 0x01
	selectorImplicit     = 0x02
	selectorProof        = 0x03
	selectorBasicPayload = 0x01

	gasAmountsSize    = 16
	basicFrameSize    = 74  // mode, flags, target, limits, value, data offset
	implicitFrameSize = 54  // mode, flags, limits, value, data offset
	proofFrameSize    = 106 // mode, flags, target, limits, claim, proof_length
	payloadSize       = 136 // chain_id, nonce_keys, nonce, sender, frames, fees, blob_versioned_hashes
)

// signingDomain is the EIP-6493 domain of frame transaction signature hashes.
var signingDomain = [32]byte{txType, 0, 0, 0x08}

// GasAmounts is the FrameGasAmounts container.
type GasAmounts struct {
	Execution uint64
	State     uint64
}

// ProofClaim is the claim a proof frame proves.
type ProofClaim struct {
	Key common.Hash
	Msg common.Hash
}

// Frame is one option of the Frame union: a proof frame if Mode is the proof
// mode, otherwise a frame with or without a target.
type Frame struct {
	Mode   uint8
	Flags  uint8
	Target *common.Address // nil for a frame that targets the sender; proof frames always have one
	Limits GasAmounts

	Value uint256.Int // not in proof frames
	Data  []byte      // not in proof frames

	Claim       ProofClaim // proof frames only
	ProofLength uint32     // proof frames only
}

// Fees is the FrameTxFees container.
type Fees struct {
	MaxFee               uint256.Int
	MaxPriorityFeePerGas uint256.Int
}

// Transaction is a frame transaction: its payload and the proofs of its proof
// frames.
type Transaction struct {
	ChainID             uint256.Int
	NonceKeys           []uint256.Int
	Nonce               uint64
	Sender              common.Address
	Frames              []Frame
	Fees                Fees
	BlobVersionedHashes []common.Hash
	Proofs              [][]byte
}

func (f *Frame) selector() byte {
	switch {
	case f.Mode == modeProof:
		return selectorProof
	case f.Target == nil:
		return selectorImplicit
	default:
		return selectorBasic
	}
}

func (g *GasAmounts) appendSSZ(b []byte) []byte {
	return appendUint64(appendUint64(b, g.Execution), g.State)
}

func (g *GasAmounts) decode(buf []byte) {
	g.Execution = binary.LittleEndian.Uint64(buf)
	g.State = binary.LittleEndian.Uint64(buf[8:])
}

func (g *GasAmounts) root() [32]byte {
	return containerRoot(0b11, uint64Chunk(g.Execution), uint64Chunk(g.State))
}

func (f *Frame) appendSSZ(b []byte) []byte {
	sel := f.selector()
	b = append(b, sel)
	start := len(b)
	b = append(b, f.Mode, f.Flags)
	if sel != selectorImplicit {
		b = append(b, f.Target[:]...)
	}
	b = f.Limits.appendSSZ(b)
	if sel == selectorProof {
		b = append(b, f.Claim.Key[:]...)
		b = append(b, f.Claim.Msg[:]...)
		return binary.LittleEndian.AppendUint32(b, f.ProofLength)
	}
	b = appendUint256(b, &f.Value)
	pos := len(b)
	b = append(b, 0, 0, 0, 0)
	putOffset(b, pos, start)
	return append(b, f.Data...)
}

func (f *Frame) decode(buf []byte) error {
	if len(buf) == 0 {
		return errSelector
	}
	sel, body := buf[0], buf[1:]
	switch sel {
	case selectorProof:
		if len(body) != proofFrameSize {
			return errSize
		}
		f.Target = new(common.Address)
		copy(f.Target[:], body[2:22])
		f.Limits.decode(body[22:])
		copy(f.Claim.Key[:], body[38:70])
		copy(f.Claim.Msg[:], body[70:102])
		f.ProofLength = binary.LittleEndian.Uint32(body[102:])
	case selectorBasic, selectorImplicit:
		fixed, at := basicFrameSize, 22
		if sel == selectorImplicit {
			fixed, at = implicitFrameSize, 2
		}
		parts, err := variableParts(body, fixed, fixed-4)
		if err != nil {
			return err
		}
		if sel == selectorBasic {
			f.Target = new(common.Address)
			copy(f.Target[:], body[2:22])
		}
		f.Limits.decode(body[at:])
		f.Value.UnmarshalSSZ(body[at+gasAmountsSize : at+gasAmountsSize+32])
		f.Data = common.CopyBytes(parts[0])
	default:
		return errSelector
	}
	f.Mode, f.Flags = body[0], body[1]
	if (sel == selectorProof) != (f.Mode == modeProof) {
		return errProofs
	}
	return nil
}

func (f *Frame) root() [32]byte {
	mode, flags := [32]byte{f.Mode}, [32]byte{f.Flags}
	switch f.selector() {
	case selectorProof:
		claim := hashPair(f.Claim.Key, f.Claim.Msg)
		return unionRoot(selectorProof, containerRoot(0b11001111,
			mode, flags, addressChunk(*f.Target), f.Limits.root(), [32]byte{}, [32]byte{}, claim, uint64Chunk(uint64(f.ProofLength))))
	case selectorImplicit:
		return unionRoot(selectorImplicit, containerRoot(0b111011,
			mode, flags, [32]byte{}, f.Limits.root(), uint256Chunk(&f.Value), bytesRoot(f.Data)))
	default:
		return unionRoot(selectorBasic, containerRoot(0b111111,
			mode, flags, addressChunk(*f.Target), f.Limits.root(), uint256Chunk(&f.Value), bytesRoot(f.Data)))
	}
}

// DecodeTransaction decodes the SSZ encoding of a frame transaction, without
// its EIP-2718 type byte. Only canonical encodings are accepted.
func DecodeTransaction(b []byte) (*Transaction, error) {
	parts, err := variableParts(b, 8, 0, 4)
	if err != nil {
		return nil, err
	}
	payload := parts[0]
	if len(payload) == 0 || payload[0] != selectorBasicPayload {
		return nil, errSelector
	}
	tx := new(Transaction)
	if err := tx.decodePayload(payload[1:]); err != nil {
		return nil, err
	}
	proofs, err := listParts(parts[1], params.FrameTxMaxFrames)
	if err != nil {
		return nil, err
	}
	for _, p := range proofs {
		tx.Proofs = append(tx.Proofs, common.CopyBytes(p))
	}
	// Proof frames come first, and each has its proof at its own index.
	var n int
	for i := range tx.Frames {
		if tx.Frames[i].Mode == modeProof {
			if i != n {
				return nil, errProofs
			}
			n++
		}
	}
	if len(tx.Proofs) != n {
		return nil, errProofs
	}
	for i, p := range tx.Proofs {
		if uint64(len(p)) != uint64(tx.Frames[i].ProofLength) {
			return nil, errProofs
		}
	}
	return tx, nil
}

func (tx *Transaction) decodePayload(buf []byte) error {
	parts, err := variableParts(buf, payloadSize, 32, 64, 132)
	if err != nil {
		return err
	}
	tx.ChainID.UnmarshalSSZ(buf[:32])
	keys, err := fixedParts(parts[0], 32, math.MaxInt)
	if err != nil {
		return err
	}
	tx.NonceKeys = make([]uint256.Int, len(keys))
	for i, k := range keys {
		tx.NonceKeys[i].UnmarshalSSZ(k)
	}
	tx.Nonce = binary.LittleEndian.Uint64(buf[36:])
	copy(tx.Sender[:], buf[44:64])
	frames, err := listParts(parts[1], params.FrameTxMaxFrames)
	if err != nil {
		return err
	}
	tx.Frames = make([]Frame, len(frames))
	for i, f := range frames {
		if err := tx.Frames[i].decode(f); err != nil {
			return err
		}
	}
	tx.Fees.MaxFee.UnmarshalSSZ(buf[68:100])
	tx.Fees.MaxPriorityFeePerGas.UnmarshalSSZ(buf[100:132])
	hashes, err := fixedParts(parts[2], 32, math.MaxInt)
	if err != nil {
		return err
	}
	tx.BlobVersionedHashes = make([]common.Hash, len(hashes))
	for i, h := range hashes {
		copy(tx.BlobVersionedHashes[i][:], h)
	}
	return nil
}

// Encode returns the SSZ encoding of the transaction, without its EIP-2718 type
// byte.
func (tx *Transaction) Encode() []byte {
	b := make([]byte, 8)
	putOffset(b, 0, 0)
	b = append(b, selectorBasicPayload)
	b = tx.appendPayload(b)
	putOffset(b, 4, 0)
	return appendList(b, len(tx.Proofs), func(b []byte, i int) []byte {
		return append(b, tx.Proofs[i]...)
	})
}

func (tx *Transaction) appendPayload(b []byte) []byte {
	start := len(b)
	b = appendUint256(b, &tx.ChainID)
	b = append(b, 0, 0, 0, 0) // nonce_keys offset
	b = appendUint64(b, tx.Nonce)
	b = append(b, tx.Sender[:]...)
	b = append(b, 0, 0, 0, 0) // frames offset
	b = appendUint256(b, &tx.Fees.MaxFee)
	b = appendUint256(b, &tx.Fees.MaxPriorityFeePerGas)
	b = append(b, 0, 0, 0, 0) // blob_versioned_hashes offset

	putOffset(b, start+32, start)
	for i := range tx.NonceKeys {
		b = appendUint256(b, &tx.NonceKeys[i])
	}
	putOffset(b, start+64, start)
	b = appendList(b, len(tx.Frames), func(b []byte, i int) []byte {
		return tx.Frames[i].appendSSZ(b)
	})
	putOffset(b, start+132, start)
	for _, h := range tx.BlobVersionedHashes {
		b = append(b, h[:]...)
	}
	return b
}

func (tx *Transaction) payloadRoot() [32]byte {
	keys := make([][32]byte, len(tx.NonceKeys))
	for i := range tx.NonceKeys {
		keys[i] = uint256Chunk(&tx.NonceKeys[i])
	}
	frames := make([][32]byte, len(tx.Frames))
	for i := range tx.Frames {
		frames[i] = tx.Frames[i].root()
	}
	hashes := make([][32]byte, len(tx.BlobVersionedHashes))
	for i, h := range tx.BlobVersionedHashes {
		hashes[i] = h
	}
	fees := containerRoot(0b11, uint256Chunk(&tx.Fees.MaxFee), uint256Chunk(&tx.Fees.MaxPriorityFeePerGas))
	return unionRoot(selectorBasicPayload, containerRoot(0b1111111,
		uint256Chunk(&tx.ChainID), progressiveRoot(keys), uint64Chunk(tx.Nonce), addressChunk(tx.Sender),
		progressiveRoot(frames), fees, progressiveRoot(hashes)))
}

func (tx *Transaction) proofsRoot() [32]byte {
	roots := make([][32]byte, len(tx.Proofs))
	for i, p := range tx.Proofs {
		roots[i] = bytesRoot(p)
	}
	return progressiveRoot(roots)
}

// SigHash returns the signature hash of the transaction, which commits to the
// claim and the length of each proof but not to the proofs.
func (tx *Transaction) SigHash() common.Hash {
	return hashPair(tx.payloadRoot(), signingDomain)
}

// HashTreeRoot returns the SSZ hash tree root of the transaction. Its
// transactions trie value is the type byte followed by this root.
func (tx *Transaction) HashTreeRoot() common.Hash {
	return hashPair(tx.payloadRoot(), tx.proofsRoot())
}

// Hash returns the identifying hash of the transaction.
func (tx *Transaction) Hash() common.Hash {
	root := tx.HashTreeRoot()
	return crypto.Keccak256Hash([]byte{txType}, root[:])
}
