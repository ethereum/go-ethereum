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

package frametx

import (
	"encoding/binary"
	"math"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"
)

const (
	selectorBasicReceipt = 0x01

	logSize          = 28 // address, topics offset, data offset
	frameReceiptSize = 21 // status, gas_used, logs offset
	receiptSize      = 32 // cumulative_gas_used, payer, frame_receipts offset
	maxTopics        = 4
)

// Log is a log emitted by a frame.
type Log struct {
	Address common.Address
	Topics  []common.Hash
	Data    []byte
}

// FrameReceipt is the receipt of one frame.
type FrameReceipt struct {
	Status  uint8
	GasUsed GasAmounts
	Logs    []Log
}

// Receipt is the receipt of a frame transaction.
type Receipt struct {
	CumulativeGasUsed uint64
	Payer             common.Address
	FrameReceipts     []FrameReceipt
}

func (l *Log) appendSSZ(b []byte) []byte {
	start := len(b)
	b = append(b, l.Address[:]...)
	b = append(b, make([]byte, 8)...)
	putOffset(b, start+20, start)
	for _, t := range l.Topics {
		b = append(b, t[:]...)
	}
	putOffset(b, start+24, start)
	return append(b, l.Data...)
}

func (l *Log) decode(buf []byte) error {
	parts, err := variableParts(buf, logSize, 20, 24)
	if err != nil {
		return err
	}
	copy(l.Address[:], buf[:20])
	topics, err := fixedParts(parts[0], 32, maxTopics)
	if err != nil {
		return err
	}
	l.Topics = make([]common.Hash, len(topics))
	for i, t := range topics {
		copy(l.Topics[i][:], t)
	}
	l.Data = common.CopyBytes(parts[1])
	return nil
}

func (l *Log) root() [32]byte {
	topics := make([][32]byte, len(l.Topics))
	for i, t := range l.Topics {
		topics[i] = t
	}
	topicsRoot := mixInLength(merkleize(topics, maxTopics), len(topics))
	return merkleize([][32]byte{addressChunk(l.Address), topicsRoot, bytesRoot(l.Data)}, 4)
}

func (r *FrameReceipt) appendSSZ(b []byte) []byte {
	b = append(b, selectorBasicReceipt)
	start := len(b)
	b = append(b, r.Status)
	b = r.GasUsed.appendSSZ(b)
	b = append(b, 0, 0, 0, 0)
	putOffset(b, start+17, start)
	return appendList(b, len(r.Logs), func(b []byte, i int) []byte {
		return r.Logs[i].appendSSZ(b)
	})
}

func (r *FrameReceipt) decode(buf []byte) error {
	if len(buf) == 0 || buf[0] != selectorBasicReceipt {
		return errSelector
	}
	body := buf[1:]
	parts, err := variableParts(body, frameReceiptSize, 17)
	if err != nil {
		return err
	}
	r.Status = body[0]
	r.GasUsed.decode(body[1:])
	logs, err := listParts(parts[0], math.MaxInt)
	if err != nil {
		return err
	}
	r.Logs = make([]Log, len(logs))
	for i, l := range logs {
		if err := r.Logs[i].decode(l); err != nil {
			return err
		}
	}
	return nil
}

func (r *FrameReceipt) root() [32]byte {
	logs := make([][32]byte, len(r.Logs))
	for i := range r.Logs {
		logs[i] = r.Logs[i].root()
	}
	return unionRoot(selectorBasicReceipt, containerRoot(0b111, [32]byte{r.Status}, r.GasUsed.root(), progressiveRoot(logs)))
}

// DecodeReceipt decodes the SSZ encoding of a frame transaction receipt.
func DecodeReceipt(b []byte) (*Receipt, error) {
	if len(b) == 0 || b[0] != selectorBasicReceipt {
		return nil, errSelector
	}
	body := b[1:]
	parts, err := variableParts(body, receiptSize, 28)
	if err != nil {
		return nil, err
	}
	r := &Receipt{CumulativeGasUsed: binary.LittleEndian.Uint64(body)}
	copy(r.Payer[:], body[8:28])
	frames, err := listParts(parts[0], params.FrameTxMaxFrames)
	if err != nil {
		return nil, err
	}
	r.FrameReceipts = make([]FrameReceipt, len(frames))
	for i, f := range frames {
		if err := r.FrameReceipts[i].decode(f); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// Encode returns the SSZ encoding of the receipt.
func (r *Receipt) Encode() []byte {
	b := []byte{selectorBasicReceipt}
	b = appendUint64(b, r.CumulativeGasUsed)
	b = append(b, r.Payer[:]...)
	b = append(b, 0, 0, 0, 0)
	putOffset(b, 1+28, 1)
	return appendList(b, len(r.FrameReceipts), func(b []byte, i int) []byte {
		return r.FrameReceipts[i].appendSSZ(b)
	})
}

// HashTreeRoot returns the SSZ hash tree root of the receipt. Its receipts trie
// value is the transaction type byte followed by this root.
func (r *Receipt) HashTreeRoot() common.Hash {
	frames := make([][32]byte, len(r.FrameReceipts))
	for i := range r.FrameReceipts {
		frames[i] = r.FrameReceipts[i].root()
	}
	return unionRoot(selectorBasicReceipt, containerRoot(0b111,
		uint64Chunk(r.CumulativeGasUsed), addressChunk(r.Payer), progressiveRoot(frames)))
}
