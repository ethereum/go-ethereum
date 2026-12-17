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
	"encoding/binary"
	"errors"
	gomath "math"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types/frametx"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// A PROOF frame keeps its proof inline, after the claim, in Frame.Data: that is
// its verifier input and what FRAMEPARAM reports the length of. The SSZ form
// of EIP-8141 instead holds the claim and the proof's big-endian length in the
// frame's data, and the proof in the transaction's proof list.

// sszFrameSize is the encoded size of a frame in the SSZ frame list, without
// its data: its offset, its union selector and its fixed part.
const sszFrameSize = 4 + 1 + 74

var (
	errFrameTxNotSSZ = errors.New("frame transaction has no SSZ form")
	errFrameProofs   = errors.New("frame transaction proofs do not match its proof frames")
)

// toSSZ returns the SSZ form of the frame transaction. The error reports a
// field the SSZ form cannot hold; the form is filled in regardless, so that
// the hashes of a statically invalid transaction remain defined.
func (tx *FrameTx) toSSZ() (*frametx.Transaction, error) {
	var err error
	stx := &frametx.Transaction{
		NonceKeys:           make([]uint256.Int, len(tx.NonceKeys)),
		Nonce:               tx.Nonce,
		Sender:              tx.Sender,
		Frames:              make([]frametx.Frame, len(tx.Frames)),
		BlobVersionedHashes: tx.BlobVersionedHashes,
	}
	setUint256(&stx.ChainID, tx.ChainID)
	for i, key := range tx.NonceKeys {
		setUint256(&stx.NonceKeys[i], key)
	}
	setUint256(&stx.Fees.MaxFee, tx.Fees.MaxFee)
	setUint256(&stx.Fees.MaxPriorityFeePerGas, tx.Fees.MaxPriorityFeePerGas)
	frames, proofs := SplitFrameProofs(tx.Frames)
	for _, proof := range proofs {
		if uint64(len(proof)) > gomath.MaxUint32 {
			err = errFrameTxNotSSZ
		}
	}
	stx.Proofs = proofs
	for i := range frames {
		frame, sf := &frames[i], &stx.Frames[i]
		if frame.Mode > gomath.MaxUint8 || frame.Flags > gomath.MaxUint8 {
			err = errFrameTxNotSSZ
		}
		sf.Mode, sf.Flags = uint8(frame.Mode), uint8(frame.Flags)
		if frame.Target != nil {
			if *frame.Target == (common.Address{}) {
				err = errFrameTxNotSSZ // the zero address means no target
			}
			sf.Target = *frame.Target
		}
		sf.Limits = frametx.GasAmounts{Execution: frame.GasLimits.Execution, State: frame.GasLimits.State}
		setUint256(&sf.Value, frame.Value)
		sf.Data = frame.Data
	}
	return stx, err
}

// frameTxFromSSZ returns the frame transaction of a decoded SSZ form, whose
// proof frames lead the frame list and each have their proof at their index.
func frameTxFromSSZ(stx *frametx.Transaction) *FrameTx {
	tx := &FrameTx{
		ChainID:             new(uint256.Int).Set(&stx.ChainID),
		NonceKeys:           make(FrameNonceKeys, len(stx.NonceKeys)),
		Nonce:               stx.Nonce,
		Sender:              stx.Sender,
		Frames:              make([]Frame, len(stx.Frames)),
		BlobVersionedHashes: stx.BlobVersionedHashes,
		Fees: Fees{
			MaxFee:               new(uint256.Int).Set(&stx.Fees.MaxFee),
			MaxPriorityFeePerGas: new(uint256.Int).Set(&stx.Fees.MaxPriorityFeePerGas),
		},
	}
	for i := range stx.NonceKeys {
		tx.NonceKeys[i] = new(uint256.Int).Set(&stx.NonceKeys[i])
	}
	for i := range stx.Frames {
		sf, frame := &stx.Frames[i], &tx.Frames[i]
		frame.Mode, frame.Flags = uint64(sf.Mode), uint64(sf.Flags)
		if sf.Target != (common.Address{}) {
			target := sf.Target
			frame.Target = &target
		}
		frame.GasLimits = Limits{Execution: sf.Limits.Execution, State: sf.Limits.State}
		frame.Value = new(uint256.Int).Set(&sf.Value)
		frame.Data = sf.Data
		if frame.Mode == ModeProof {
			frame.Data = append(sf.Data[:params.FrameTxClaimLength:params.FrameTxClaimLength], stx.Proofs[i]...)
		}
	}
	return tx
}

// frameTxContentBytes returns the number of bytes EIP-8141 prices at the
// calldata floor: the SSZ frame list of the transaction payload, and the proof
// list's offset and bytes for each PROOF frame.
func frameTxContentBytes(frames []Frame) uint64 {
	var size uint64
	for i := range frames {
		size += sszFrameSize + uint64(len(frames[i].Data))
		if frames[i].Mode == ModeProof {
			size += 4 // the proof's offset in the proof list
			if len(frames[i].Data) >= params.FrameTxClaimLength {
				size += 4 // the proof's length, in the frame's data
			}
		}
	}
	return size
}

// SplitFrameProofs returns the frames in their SSZ form, where the data of a
// PROOF frame holds its claim and the big-endian length of its proof, and the
// proofs of the PROOF frames in order. It is how JSON represents frames.
func SplitFrameProofs(frames []Frame) ([]Frame, [][]byte) {
	split := make([]Frame, len(frames))
	var proofs [][]byte
	for i, frame := range frames {
		if frame.Mode == ModeProof && len(frame.Data) >= params.FrameTxClaimLength {
			proof := frame.Data[params.FrameTxClaimLength:]
			frame.Data = binary.BigEndian.AppendUint32(slices.Clone(frame.Data[:params.FrameTxClaimLength]), uint32(len(proof)))
			proofs = append(proofs, proof)
		}
		split[i] = frame
	}
	return split, proofs
}

// joinFrameProofs returns the frames with their proofs inline, given the frames
// in their SSZ form, whose proof frames hold a claim and their proof's length,
// and the proofs of the proof frames in order.
func joinFrameProofs(frames []Frame, proofs []hexutil.Bytes) ([]Frame, error) {
	joined := make([]Frame, len(frames))
	var n int
	for i, frame := range frames {
		if frame.Mode == ModeProof {
			if len(frame.Data) != params.FrameTxClaimLength+4 || n >= len(proofs) ||
				uint64(len(proofs[n])) != uint64(binary.BigEndian.Uint32(frame.Data[params.FrameTxClaimLength:])) {
				return nil, errFrameProofs
			}
			frame.Data = append(frame.Data[:params.FrameTxClaimLength:params.FrameTxClaimLength], proofs[n]...)
			n++
		}
		joined[i] = frame
	}
	if n != len(proofs) {
		return nil, errFrameProofs
	}
	return joined, nil
}

// frameReceiptSSZ returns the SSZ form of a frame transaction receipt.
func (r *Receipt) frameReceiptSSZ() *frametx.Receipt {
	sr := &frametx.Receipt{
		CumulativeGasUsed: r.CumulativeGasUsed,
		FrameReceipts:     make([]frametx.FrameReceipt, len(r.FrameReceipts)),
	}
	if r.Payer != nil {
		sr.Payer = *r.Payer
	}
	for i, fr := range r.FrameReceipts {
		sfr := &sr.FrameReceipts[i]
		sfr.Status = uint8(fr.Status) // 0, 1 or 2
		sfr.GasUsed = frametx.GasAmounts{Execution: fr.GasUsed, State: fr.StateGasUsed}
		sfr.Logs = make([]frametx.Log, len(fr.Logs))
		for j, log := range fr.Logs {
			sfr.Logs[j] = frametx.Log{Address: log.Address, Topics: log.Topics, Data: log.Data}
		}
	}
	return sr
}

// setFromFrameReceiptSSZ sets the consensus fields of a frame transaction
// receipt from its SSZ form.
func (r *Receipt) setFromFrameReceiptSSZ(sr *frametx.Receipt) {
	r.PostState = nil
	r.CumulativeGasUsed = sr.CumulativeGasUsed
	payer := sr.Payer
	r.Payer = &payer
	r.FrameReceipts = make([]FrameReceipt, len(sr.FrameReceipts))
	r.Logs = nil
	for i, sfr := range sr.FrameReceipts {
		fr := FrameReceipt{
			Status:       uint64(sfr.Status),
			GasUsed:      sfr.GasUsed.Execution,
			StateGasUsed: sfr.GasUsed.State,
			Logs:         make([]*Log, len(sfr.Logs)),
		}
		for j, log := range sfr.Logs {
			fr.Logs[j] = &Log{Address: log.Address, Topics: log.Topics, Data: log.Data}
		}
		r.FrameReceipts[i] = fr
		r.Logs = append(r.Logs, fr.Logs...)
	}
	r.Status = FrameTxStatus(r.FrameReceipts)
	r.Bloom = CreateBloom(r)
}

func setUint256(dst, src *uint256.Int) {
	if src != nil {
		dst.Set(src)
	}
}
