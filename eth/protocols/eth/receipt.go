// Copyright 2024 The go-ethereum Authors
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

package eth

import (
	"bytes"
	"fmt"
	"io"
	"iter"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
)

// Receipt is the representation of receipts for networking purposes.
//
// Most receipts use the network shape [txType, postStateOrStatus, gasUsed, logs].
// Frame transaction receipts (EIP-8141) use [txType, gasUsed, payer, frameReceipts],
// where frameReceipts is the list of [status, [executionGas, stateGas], logs].
type Receipt struct {
	TxType            byte
	PostStateOrStatus []byte
	GasUsed           uint64
	Logs              rlp.RawValue

	// Frame transaction receipt fields.
	Payer         []byte       `rlp:"-"`
	FrameReceipts rlp.RawValue `rlp:"-"`
}

func newReceipt(tr *types.Receipt) Receipt {
	r := Receipt{TxType: tr.Type, GasUsed: tr.CumulativeGasUsed}
	if tr.Type == types.FrameTxType {
		// The network shape of a frame receipt is its storage encoding:
		// [gasUsed, payer, frameReceipts].
		stored, _ := rlp.EncodeToBytes((*types.ReceiptForStorage)(tr))
		content, _, _ := rlp.SplitList(stored)
		_, content, _ = rlp.SplitUint64(content)
		r.Payer, r.FrameReceipts, _ = rlp.SplitString(content)
		return r
	}
	if tr.PostState != nil {
		r.PostStateOrStatus = tr.PostState
	} else {
		r.PostStateOrStatus = new(big.Int).SetUint64(tr.Status).Bytes()
	}
	r.Logs, _ = rlp.EncodeToBytes(tr.Logs)
	return r
}

// EncodeRLP implements rlp.Encoder, writing the network shape of the receipt.
func (r *Receipt) EncodeRLP(out io.Writer) error {
	w := rlp.NewEncoderBuffer(out)
	l := w.List()
	w.WriteUint64(uint64(r.TxType))
	if r.TxType == types.FrameTxType {
		w.WriteUint64(r.GasUsed)
		w.WriteBytes(r.Payer)
		w.Write(r.FrameReceipts)
	} else {
		w.WriteBytes(r.PostStateOrStatus)
		w.WriteUint64(r.GasUsed)
		w.Write(r.Logs)
	}
	w.ListEnd(l)
	return w.Flush()
}

// encodeForHash encodes a receipt for the block receiptsRoot derivation.
func (r *Receipt) encodeForHash(bloomBuf *[6]byte, out *bytes.Buffer) {
	// A frame receipt is held in the trie as its type byte and SSZ hash tree
	// root (EIP-8141), derived from its stored form [gasUsed, payer, frameReceipts].
	if r.TxType == types.FrameTxType {
		w := rlp.NewEncoderBuffer(nil)
		l := w.List()
		w.WriteUint64(r.GasUsed)
		w.WriteBytes(r.Payer)
		w.Write(r.FrameReceipts)
		w.ListEnd(l)
		var stored types.ReceiptForStorage
		if err := rlp.DecodeBytes(w.ToBytes(), &stored); err != nil {
			out.WriteByte(r.TxType) // malformed, the root will not match
			return
		}
		receipt := (*types.Receipt)(&stored)
		receipt.Type = types.FrameTxType
		types.Receipts{receipt}.EncodeIndex(0, out)
		return
	}
	// For typed receipts, add the tx type.
	if r.TxType != 0 {
		out.WriteByte(r.TxType)
	}
	// Encode list = [postStateOrStatus, gasUsed, bloom, logs].
	w := rlp.NewEncoderBuffer(out)
	l := w.List()
	w.WriteBytes(r.PostStateOrStatus)
	w.WriteUint64(r.GasUsed)
	bloom := r.bloom(bloomBuf)
	w.WriteBytes(bloom[:])
	w.Write(r.Logs)
	w.ListEnd(l)
	w.Flush()
}

// bloom computes the bloom filter of the receipt.
// Note this doesn't check the validity of encoding, and will produce an invalid filter
// for invalid input. This is acceptable for the purpose of this function, which is
// recomputing the receipt hash.
func (r *Receipt) bloom(buffer *[6]byte) types.Bloom {
	var b types.Bloom
	logsIter, err := rlp.NewListIterator(r.Logs)
	if err != nil {
		return b
	}
	for logsIter.Next() {
		log, _, _ := rlp.SplitList(logsIter.Value())
		address, log, _ := rlp.SplitString(log)
		b.AddWithBuffer(address, buffer)
		topicsIter, err := rlp.NewListIterator(log)
		if err != nil {
			return b
		}
		for topicsIter.Next() {
			topic, _, _ := rlp.SplitString(topicsIter.Value())
			b.AddWithBuffer(topic, buffer)
		}
	}
	return b
}

// decode assigns the fields of r by decoding the network format.
func (r *Receipt) decode(input []byte) error {
	input, _, err := rlp.SplitList(input)
	if err != nil {
		return fmt.Errorf("inner list: %v", err)
	}

	// txType
	var txType uint64
	txType, input, err = rlp.SplitUint64(input)
	if err != nil {
		return fmt.Errorf("invalid txType: %w", err)
	}
	if txType > 0x7f {
		return fmt.Errorf("invalid txType: too large")
	}
	r.TxType = byte(txType)

	if r.TxType == types.FrameTxType {
		return r.decodeFrame(input)
	}

	// status
	r.PostStateOrStatus, input, err = rlp.SplitString(input)
	if err != nil {
		return fmt.Errorf("invalid postStateOrStatus: %w", err)
	}
	if len(r.PostStateOrStatus) > 1 && len(r.PostStateOrStatus) != 32 {
		return fmt.Errorf("invalid postStateOrStatus length %d", len(r.PostStateOrStatus))
	}

	// gas
	r.GasUsed, input, err = rlp.SplitUint64(input)
	if err != nil {
		return fmt.Errorf("invalid gasUsed: %w", err)
	}

	// logs
	_, rest, err := rlp.SplitList(input)
	if err != nil {
		return fmt.Errorf("invalid logs: %w", err)
	}
	if len(rest) != 0 {
		return fmt.Errorf("junk at end of receipt")
	}
	r.Logs = input
	return nil
}

// decodeFrame assigns the frame receipt fields of r from the network format
// content following the txType.
func (r *Receipt) decodeFrame(input []byte) (err error) {
	r.GasUsed, input, err = rlp.SplitUint64(input)
	if err != nil {
		return fmt.Errorf("invalid gasUsed: %w", err)
	}
	r.Payer, input, err = rlp.SplitString(input)
	if err != nil {
		return fmt.Errorf("invalid payer: %w", err)
	}
	if len(r.Payer) != common.AddressLength {
		return fmt.Errorf("invalid payer length %d", len(r.Payer))
	}
	_, rest, err := rlp.SplitList(input)
	if err != nil {
		return fmt.Errorf("invalid frame receipts: %w", err)
	}
	if len(rest) != 0 {
		return fmt.Errorf("junk at end of receipt")
	}
	if _, err := frameReceiptsLogsSize(input); err != nil {
		return fmt.Errorf("invalid frame receipts: %w", err)
	}
	r.FrameReceipts = input
	return nil
}

// frameReceiptsLogsSize validates the structure of an encoded frame receipt list
// and returns the total size of log data across all frames.
func frameReceiptsLogsSize(frameReceipts []byte) (uint64, error) {
	it, err := rlp.NewListIterator(frameReceipts)
	if err != nil {
		return 0, err
	}
	var size uint64
	for i := 0; it.Next(); i++ {
		frame, _, err := rlp.SplitList(it.Value())
		if err != nil {
			return 0, fmt.Errorf("frame receipt %d: %v", i, err)
		}
		if _, frame, err = rlp.SplitUint64(frame); err != nil {
			return 0, fmt.Errorf("frame receipt %d: invalid status: %w", i, err)
		}
		gasUsed, frame, err := rlp.SplitList(frame)
		if err != nil {
			return 0, fmt.Errorf("frame receipt %d: invalid gasUsed: %w", i, err)
		}
		if _, gasUsed, err = rlp.SplitUint64(gasUsed); err != nil {
			return 0, fmt.Errorf("frame receipt %d: invalid execution gasUsed: %w", i, err)
		}
		if _, gasUsed, err = rlp.SplitUint64(gasUsed); err != nil {
			return 0, fmt.Errorf("frame receipt %d: invalid state gasUsed: %w", i, err)
		}
		if len(gasUsed) != 0 {
			return 0, fmt.Errorf("frame receipt %d: junk at end of gasUsed", i)
		}
		logs, rest, err := rlp.SplitList(frame)
		if err != nil {
			return 0, fmt.Errorf("frame receipt %d: invalid logs: %w", i, err)
		}
		if len(rest) != 0 {
			return 0, fmt.Errorf("frame receipt %d: junk at end of frame receipt", i)
		}
		size += uint64(len(logs))
	}
	return size, it.Err()
}

// ReceiptList is the block receipt list as downloaded by eth/69.
type ReceiptList struct {
	items rlp.RawList[Receipt]
}

// NewReceiptList creates a receipt list.
// This is slow, and exists for testing purposes.
func NewReceiptList(trs []*types.Receipt) *ReceiptList {
	rl := new(ReceiptList)
	for _, tr := range trs {
		r := newReceipt(tr)
		encoded, _ := rlp.EncodeToBytes(&r)
		rl.items.AppendRaw(encoded)
	}
	return rl
}

// DecodeRLP decodes a list receipts from the network format.
func (rl *ReceiptList) DecodeRLP(s *rlp.Stream) error {
	return rl.items.DecodeRLP(s)
}

// EncodeRLP encodes the list into the network format of eth/69.
func (rl *ReceiptList) EncodeRLP(w io.Writer) error {
	return rl.items.EncodeRLP(w)
}

// EncodeForStorage encodes a list of receipts for the database.
// It only strips the first element (TxType) from each receipt's
// raw RLP without the actual decoding and re-encoding.
func (rl *ReceiptList) EncodeForStorage() (rlp.RawValue, error) {
	var out bytes.Buffer
	w := rlp.NewEncoderBuffer(&out)
	outer := w.List()
	it := rl.items.ContentIterator()
	for it.Next() {
		content, _, err := rlp.SplitList(it.Value())
		if err != nil {
			return nil, fmt.Errorf("bad receipt: %v", err)
		}
		_, _, rest, err := rlp.Split(content)
		if err != nil {
			return nil, fmt.Errorf("bad receipt: %v", err)
		}
		inner := w.List()
		w.Write(rest)
		w.ListEnd(inner)
	}
	if it.Err() != nil {
		return nil, fmt.Errorf("bad list: %v", it.Err())
	}
	w.ListEnd(outer)
	w.Flush()
	return out.Bytes(), nil
}

// Derivable returns a DerivableList, which can be used to decode
func (rl *ReceiptList) Derivable() types.DerivableList {
	var bloomBuf [6]byte
	return newDerivableRawList(&rl.items, func(data []byte, outbuf *bytes.Buffer) {
		var r Receipt
		if r.decode(data) != nil {
			// Write invalid data to corrupt the receipt root
			outbuf.WriteByte(0x00)
			return
		}
		r.encodeForHash(&bloomBuf, outbuf)
	})
}

// Append appends all items from another ReceiptList to this list.
func (rl *ReceiptList) Append(other *ReceiptList) {
	rl.items.AppendList(&other.items)
}

// LogsSize returns the total size of log data across all receipts of the list.
func (rl *ReceiptList) LogsSize() (uint64, error) {
	var size uint64
	it := rl.items.ContentIterator()
	for it.Next() {
		// The encoded receipts are of the form:
		//
		//   [txType, status, cumulativeGasUsed, [logs...]]
		//   [txType, cumulativeGasUsed, payer, [[status, gasUsed, [logs...]]...]]  (frame tx)
		//
		// We want to count the size of logs.
		// So we strip the outer list first:
		content, _, err := rlp.SplitList(it.Value())
		if err != nil {
			return 0, fmt.Errorf("invalid receipt structure: %v", err)
		}
		// then read txType and skip over the next two fields:
		txType, rest, err := rlp.SplitUint64(content)
		if err != nil {
			return 0, fmt.Errorf("invalid receipt structure: %v", err)
		}
		for range 2 {
			_, _, rest, err = rlp.Split(rest)
			if err != nil {
				return 0, fmt.Errorf("invalid receipt structure: %v", err)
			}
		}
		if txType == types.FrameTxType {
			frameLogsSize, err := frameReceiptsLogsSize(rest)
			if err != nil {
				return 0, fmt.Errorf("invalid frame receipts: %v", err)
			}
			size += frameLogsSize
			continue
		}
		// and finally access the logs list to get its inner size:
		logsContent, _, err := rlp.SplitList(rest)
		if err != nil {
			return 0, fmt.Errorf("invalid receipt logs: %v", err)
		}
		size += uint64(len(logsContent))
	}
	return size, nil
}

type receiptQueryParams struct {
	firstIndex uint64
	sizeLimit  uint64
}

// blockReceiptsToNetwork takes a slice of rlp-encoded receipts (in the 'storage' encoding),
// and an encoded block body, and re-encodes the receipts for the network protocol.
func blockReceiptsToNetwork(blockReceipts, blockBody rlp.RawValue, q receiptQueryParams) (output []byte, incomplete bool, err error) {
	txTypesIter, err := txTypesInBody(blockBody)
	if err != nil {
		return nil, false, fmt.Errorf("invalid block body: %v", err)
	}
	nextTxType, stopTxTypes := iter.Pull(txTypesIter)
	defer stopTxTypes()

	var (
		out   bytes.Buffer
		enc   = rlp.NewEncoderBuffer(&out)
		it, _ = rlp.NewListIterator(blockReceipts)
	)
	outer := enc.List()
	for i := 0; it.Next(); i++ {
		txType, ok := nextTxType()
		if !ok {
			return nil, false, fmt.Errorf("block has less txs than receipts (%d)", i)
		}
		// Skip receipts before the requested index.
		if uint64(i) < q.firstIndex {
			continue
		}
		content, _, _ := rlp.SplitList(it.Value())
		// Stop appending receipts when they would go over the size limit.
		// Note we rely on the assumption that the txType is encoded as a single byte,
		// which is always true because EIP-2718 does not allow tx types > 0x7f.
		size := rlp.ListSize(1 + uint64(len(content)))
		if q.sizeLimit > 0 && (uint64(enc.Size())+size) > q.sizeLimit {
			if uint(i) == uint(q.firstIndex) {
				// The first receipt doesn't fit into the size limit.
				return nil, false, nil
			}
			incomplete = true
			break
		}

		receiptList := enc.List()
		enc.WriteUint64(uint64(txType))
		enc.Write(content)
		enc.ListEnd(receiptList)
	}
	enc.ListEnd(outer)
	enc.Flush()
	return out.Bytes(), incomplete, nil
}

// txTypesInBody parses the transactions list of an encoded block body, returning just the types.
func txTypesInBody(body rlp.RawValue) (iter.Seq[byte], error) {
	bodyFields, _, err := rlp.SplitList(body)
	if err != nil {
		return nil, err
	}
	txsIter, err := rlp.NewListIterator(bodyFields)
	if err != nil {
		return nil, err
	}
	return func(yield func(byte) bool) {
		for txsIter.Next() {
			var txType byte
			switch k, content, _, _ := rlp.Split(txsIter.Value()); k {
			case rlp.List:
				txType = 0
			case rlp.String:
				if len(content) > 0 {
					txType = content[0]
				}
			}
			if !yield(txType) {
				return
			}
		}
	}, nil
}
