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
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/common/math"
)

// The vectors are the transaction-hash-vectors.json files of assets/eip-8141
// and assets/eip-8250, and assets/eip-8141/mixed-signatures.json, of
// ethereum/EIPs#12845 at commit 0f9235260a.
func readFrameTxSSZVectors(t *testing.T) []frameTxSSZVector {
	data, err := os.ReadFile("testdata/frame-tx-ssz-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []frameTxSSZVector
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	return vectors
}

type frameTxSSZVector struct {
	Name           string          `json:"name"`
	RawTransaction hexutil.Bytes   `json:"rawTransaction"`
	SigningImage   hexutil.Bytes   `json:"signingPreimage"`
	SigHash        common.Hash     `json:"sigHash"`
	WideSigHash    hexutil.Bytes   `json:"wideSigHash"`
	TxHash         common.Hash     `json:"txHash"`
	PayloadHash    common.Hash     `json:"payloadHash"`
	ProofsRoot     hexutil.Bytes   `json:"proofsRoot"`
	TxRoot         hexutil.Bytes   `json:"txRoot"`
	ResolvedClaims []hexutil.Bytes `json:"resolvedClaims"`
}

func TestFrameTxRootVectors(t *testing.T) {
	for _, v := range readFrameTxSSZVectors(t) {
		var tx Transaction
		if err := tx.UnmarshalBinary(v.RawTransaction); err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		ftx := tx.inner.(*FrameTx)
		payload := ftx.payloadRoot(ftx.ChainID)
		if !bytes.Equal(v.SigningImage[1:41], payload[:]) {
			t.Errorf("%s: payload root %x, want %x", v.Name, payload, v.SigningImage[1:41])
		}
		if v.TxRoot == nil {
			continue
		}
		if root := ftx.root(); !bytes.Equal(root[:], v.TxRoot) {
			t.Errorf("%s: tx root %x, want %x", v.Name, root, v.TxRoot)
		}
	}
}

// The vector is assets/eip-8141/receipt-vectors.json of ethereum/EIPs#12845 at
// commit 0f9235260a.
func TestFrameReceiptRootVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/frame-receipt-ssz-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []struct {
		Name              string              `json:"name"`
		CumulativeGasUsed math.HexOrDecimal64 `json:"cumulativeGasUsed"`
		Payer             common.Address      `json:"payer"`
		FrameReceipts     []struct {
			Status  math.HexOrDecimal64 `json:"status"`
			GasUsed struct {
				Execution math.HexOrDecimal64 `json:"execution"`
				State     math.HexOrDecimal64 `json:"state"`
			} `json:"gasUsed"`
			Logs []struct {
				Address common.Address `json:"address"`
				Topics  []common.Hash  `json:"topics"`
				Data    hexutil.Bytes  `json:"data"`
			} `json:"logs"`
		} `json:"frameReceipts"`
		ReceiptRoot hexutil.Bytes `json:"receiptRoot"`
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, v := range vectors {
		r := &Receipt{Type: FrameTxType, CumulativeGasUsed: uint64(v.CumulativeGasUsed), Payer: &v.Payer}
		for _, fr := range v.FrameReceipts {
			var logs []*Log
			for _, l := range fr.Logs {
				logs = append(logs, &Log{Address: l.Address, Topics: l.Topics, Data: l.Data})
			}
			r.FrameReceipts = append(r.FrameReceipts, FrameReceipt{
				Status:       uint64(fr.Status),
				GasUsed:      uint64(fr.GasUsed.Execution),
				StateGasUsed: uint64(fr.GasUsed.State),
				Logs:         logs,
			})
		}
		if root := r.frameRoot(); !bytes.Equal(root[:], v.ReceiptRoot) {
			t.Errorf("%s: receipt root %x, want %x", v.Name, root, v.ReceiptRoot)
		}
	}
}
