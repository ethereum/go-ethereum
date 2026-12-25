// Copyright 2019 The go-ethereum Authors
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
	"math"
	"math/big"
	"reflect"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
)

var (
	legacyReceipt = &Receipt{
		Status:            ReceiptStatusFailed,
		CumulativeGasUsed: 1,
		Logs: []*Log{
			{
				Address: common.BytesToAddress([]byte{0x11}),
				Topics:  []common.Hash{common.HexToHash("dead"), common.HexToHash("beef")},
				Data:    []byte{0x01, 0x00, 0xff},
			},
			{
				Address: common.BytesToAddress([]byte{0x01, 0x11}),
				Topics:  []common.Hash{common.HexToHash("dead"), common.HexToHash("beef")},
				Data:    []byte{0x01, 0x00, 0xff},
			},
		},
	}
	accessListReceipt = &Receipt{
		Status:            ReceiptStatusFailed,
		CumulativeGasUsed: 1,
		Logs: []*Log{
			{
				Address: common.BytesToAddress([]byte{0x11}),
				Topics:  []common.Hash{common.HexToHash("dead"), common.HexToHash("beef")},
				Data:    []byte{0x01, 0x00, 0xff},
			},
			{
				Address: common.BytesToAddress([]byte{0x01, 0x11}),
				Topics:  []common.Hash{common.HexToHash("dead"), common.HexToHash("beef")},
				Data:    []byte{0x01, 0x00, 0xff},
			},
		},
		Type: AccessListTxType,
	}
	eip1559Receipt = &Receipt{
		Status:            ReceiptStatusFailed,
		CumulativeGasUsed: 1,
		Logs: []*Log{
			{
				Address: common.BytesToAddress([]byte{0x11}),
				Topics:  []common.Hash{common.HexToHash("dead"), common.HexToHash("beef")},
				Data:    []byte{0x01, 0x00, 0xff},
			},
			{
				Address: common.BytesToAddress([]byte{0x01, 0x11}),
				Topics:  []common.Hash{common.HexToHash("dead"), common.HexToHash("beef")},
				Data:    []byte{0x01, 0x00, 0xff},
			},
		},
		Type: DynamicFeeTxType,
	}

	// Create a few transactions to have receipts for
	to2 = common.HexToAddress("0x2")
	to3 = common.HexToAddress("0x3")
	to4 = common.HexToAddress("0x4")
	to5 = common.HexToAddress("0x5")
	to6 = common.HexToAddress("0x6")
	to7 = common.HexToAddress("0x7")
	txs = Transactions{
		NewTx(&LegacyTx{
			Nonce:    1,
			Value:    big.NewInt(1),
			Gas:      1,
			GasPrice: big.NewInt(11),
		}),
		NewTx(&LegacyTx{
			To:       &to2,
			Nonce:    2,
			Value:    big.NewInt(2),
			Gas:      2,
			GasPrice: big.NewInt(22),
		}),
		NewTx(&AccessListTx{
			To:       &to3,
			Nonce:    3,
			Value:    big.NewInt(3),
			Gas:      3,
			GasPrice: big.NewInt(33),
		}),
		// EIP-1559 transactions.
		NewTx(&DynamicFeeTx{
			To:        &to4,
			Nonce:     4,
			Value:     big.NewInt(4),
			Gas:       4,
			GasTipCap: big.NewInt(44),
			GasFeeCap: big.NewInt(1044),
		}),
		NewTx(&DynamicFeeTx{
			To:        &to5,
			Nonce:     5,
			Value:     big.NewInt(5),
			Gas:       5,
			GasTipCap: big.NewInt(55),
			GasFeeCap: big.NewInt(1055),
		}),
		// EIP-4844 transactions.
		NewTx(&BlobTx{
			To:         to6,
			Nonce:      6,
			Value:      uint256.NewInt(6),
			Gas:        6,
			GasTipCap:  uint256.NewInt(66),
			GasFeeCap:  uint256.NewInt(1066),
			BlobFeeCap: uint256.NewInt(100066),
			BlobHashes: []common.Hash{{}},
		}),
		NewTx(&BlobTx{
			To:         to7,
			Nonce:      7,
			Value:      uint256.NewInt(7),
			Gas:        7,
			GasTipCap:  uint256.NewInt(77),
			GasFeeCap:  uint256.NewInt(1077),
			BlobFeeCap: uint256.NewInt(100077),
			BlobHashes: []common.Hash{{}, {}, {}},
		}),
	}

	blockNumber = big.NewInt(1)
	blockTime   = uint64(2)
	blockHash   = common.BytesToHash([]byte{0x03, 0x14})
)

var receiptsOnce sync.Once
var testReceipts Receipts

func getTestReceipts() Receipts {
	// Compute the blooms only once
	receiptsOnce.Do(func() {
		// Create the corresponding receipts
		r := Receipts{
			&Receipt{
				Status:            ReceiptStatusFailed,
				CumulativeGasUsed: 1,
				Logs: []*Log{
					{
						Address: common.BytesToAddress([]byte{0x11}),
						Topics:  []common.Hash{common.HexToHash("dead"), common.HexToHash("beef")},
						// derived fields:
						BlockNumber:    blockNumber.Uint64(),
						TxHash:         txs[0].Hash(),
						TxIndex:        0,
						BlockHash:      blockHash,
						BlockTimestamp: blockTime,
						Index:          0,
					},
					{
						Address: common.BytesToAddress([]byte{0x01, 0x11}),
						Topics:  []common.Hash{common.HexToHash("dead"), common.HexToHash("beef")},
						// derived fields:
						BlockNumber:    blockNumber.Uint64(),
						TxHash:         txs[0].Hash(),
						TxIndex:        0,
						BlockHash:      blockHash,
						BlockTimestamp: blockTime,
						Index:          1,
					},
				},
				// derived fields:
				TxHash:            txs[0].Hash(),
				ContractAddress:   common.HexToAddress("0x5a443704dd4b594b382c22a083e2bd3090a6fef3"),
				GasUsed:           1,
				EffectiveGasPrice: big.NewInt(11),
				BlockHash:         blockHash,
				BlockNumber:       blockNumber,
				TransactionIndex:  0,
			},
			&Receipt{
				PostState:         common.Hash{2}.Bytes(),
				CumulativeGasUsed: 3,
				Logs: []*Log{
					{
						Address: common.BytesToAddress([]byte{0x22}),
						Topics:  []common.Hash{common.HexToHash("dead"), common.HexToHash("beef")},
						// derived fields:
						BlockNumber:    blockNumber.Uint64(),
						TxHash:         txs[1].Hash(),
						TxIndex:        1,
						BlockHash:      blockHash,
						BlockTimestamp: blockTime,
						Index:          2,
					},
					{
						Address: common.BytesToAddress([]byte{0x02, 0x22}),
						Topics:  []common.Hash{common.HexToHash("dead"), common.HexToHash("beef")},
						// derived fields:
						BlockNumber:    blockNumber.Uint64(),
						TxHash:         txs[1].Hash(),
						TxIndex:        1,
						BlockHash:      blockHash,
						BlockTimestamp: blockTime,
						Index:          3,
					},
				},
				// derived fields:
				TxHash:            txs[1].Hash(),
				GasUsed:           2,
				EffectiveGasPrice: big.NewInt(22),
				BlockHash:         blockHash,
				BlockNumber:       blockNumber,
				TransactionIndex:  1,
			},
			&Receipt{
				Type:              AccessListTxType,
				PostState:         common.Hash{3}.Bytes(),
				CumulativeGasUsed: 6,
				Logs:              []*Log{},
				// derived fields:
				TxHash:            txs[2].Hash(),
				GasUsed:           3,
				EffectiveGasPrice: big.NewInt(33),
				BlockHash:         blockHash,
				BlockNumber:       blockNumber,
				TransactionIndex:  2,
			},
			&Receipt{
				Type:              DynamicFeeTxType,
				PostState:         common.Hash{4}.Bytes(),
				CumulativeGasUsed: 10,
				Logs:              []*Log{},
				// derived fields:
				TxHash:            txs[3].Hash(),
				GasUsed:           4,
				EffectiveGasPrice: big.NewInt(1044),
				BlockHash:         blockHash,
				BlockNumber:       blockNumber,
				TransactionIndex:  3,
			},
			&Receipt{
				Type:              DynamicFeeTxType,
				PostState:         common.Hash{5}.Bytes(),
				CumulativeGasUsed: 15,
				Logs:              []*Log{},
				// derived fields:
				TxHash:            txs[4].Hash(),
				GasUsed:           5,
				EffectiveGasPrice: big.NewInt(1055),
				BlockHash:         blockHash,
				BlockNumber:       blockNumber,
				TransactionIndex:  4,
			},
			&Receipt{
				Type:              BlobTxType,
				PostState:         common.Hash{6}.Bytes(),
				CumulativeGasUsed: 21,
				Logs:              []*Log{},
				// derived fields:
				TxHash:            txs[5].Hash(),
				GasUsed:           6,
				EffectiveGasPrice: big.NewInt(1066),
				BlobGasUsed:       params.BlobTxBlobGasPerBlob,
				BlobGasPrice:      big.NewInt(920),
				BlockHash:         blockHash,
				BlockNumber:       blockNumber,
				TransactionIndex:  5,
			},
			&Receipt{
				Type:              BlobTxType,
				PostState:         common.Hash{7}.Bytes(),
				CumulativeGasUsed: 28,
				Logs:              []*Log{},
				// derived fields:
				TxHash:            txs[6].Hash(),
				GasUsed:           7,
				EffectiveGasPrice: big.NewInt(1077),
				BlobGasUsed:       3 * params.BlobTxBlobGasPerBlob,
				BlobGasPrice:      big.NewInt(920),
				BlockHash:         blockHash,
				BlockNumber:       blockNumber,
				TransactionIndex:  6,
			},
		}
		for _, receipt := range r {
			receipt.Bloom = CreateBloom(receipt)
		}
		testReceipts = r
	})
	return testReceipts
}

func TestDecodeEmptyTypedReceipt(t *testing.T) {
	input := []byte{0x80}
	var r Receipt
	err := rlp.DecodeBytes(input, &r)
	if err != errShortTypedReceipt {
		t.Fatal("wrong error:", err)
	}
}

// Tests that receipt data can be correctly derived from the contextual infos
func TestDeriveFields(t *testing.T) {
	// Re-derive receipts.
	basefee := big.NewInt(1000)
	blobGasPrice := big.NewInt(920)
	receipts := getTestReceipts()
	derivedReceipts := clearComputedFieldsOnReceipts(receipts)
	err := Receipts(derivedReceipts).DeriveFields(params.TestChainConfig, blockHash, blockNumber.Uint64(), blockTime, basefee, blobGasPrice, txs)
	if err != nil {
		t.Fatalf("DeriveFields(...) = %v, want <nil>", err)
	}

	// Check diff of receipts against derivedReceipts.
	r1, err := json.MarshalIndent(receipts, "", "  ")
	if err != nil {
		t.Fatal("error marshaling input receipts:", err)
	}

	r2, err := json.MarshalIndent(derivedReceipts, "", "  ")
	if err != nil {
		t.Fatal("error marshaling derived receipts:", err)
	}
	if !bytes.Equal(r2, r1) {
		t.Fatalf("receipts differ:\nhave: %s\nwant: %s", r2, r1)
	}
}

// Test that we can marshal/unmarshal receipts to/from json without errors.
// This also confirms that our test receipts contain all the required fields.
func TestReceiptJSON(t *testing.T) {
	receipts := getTestReceipts()
	for i := range receipts {
		b, err := receipts[i].MarshalJSON()
		if err != nil {
			t.Fatal("error marshaling receipt to json:", err)
		}
		r := Receipt{}
		err = r.UnmarshalJSON(b)
		if err != nil {
			t.Fatal("error unmarshalling receipt from json:", err)
		}
	}
}

// Test we can still parse receipt without EffectiveGasPrice for backwards compatibility, even
// though it is required per the spec.
func TestEffectiveGasPriceNotRequired(t *testing.T) {
	receipts := getTestReceipts()
	r := *receipts[0]
	r.EffectiveGasPrice = nil
	b, err := r.MarshalJSON()
	if err != nil {
		t.Fatal("error marshaling receipt to json:", err)
	}
	r2 := Receipt{}
	err = r2.UnmarshalJSON(b)
	if err != nil {
		t.Fatal("error unmarshalling receipt from json:", err)
	}
}

// TestTypedReceiptEncodingDecoding reproduces a flaw that existed in the receipt
// rlp decoder, which failed due to a shadowing error.
func TestTypedReceiptEncodingDecoding(t *testing.T) {
	var payload = common.FromHex("f9043eb9010c01f90108018262d4b9010000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000c0b9010c01f901080182cd14b9010000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000c0b9010d01f901090183013754b9010000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000c0b9010d01f90109018301a194b9010000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000c0")
	check := func(bundle []*Receipt) {
		t.Helper()
		for i, receipt := range bundle {
			if got, want := receipt.Type, uint8(1); got != want {
				t.Fatalf("bundle %d: got %x, want %x", i, got, want)
			}
		}
	}
	{
		var bundle []*Receipt
		rlp.DecodeBytes(payload, &bundle)
		check(bundle)
	}
	{
		var bundle []*Receipt
		r := bytes.NewReader(payload)
		s := rlp.NewStream(r, uint64(len(payload)))
		if err := s.Decode(&bundle); err != nil {
			t.Fatal(err)
		}
		check(bundle)
	}
}

func TestReceiptMarshalBinary(t *testing.T) {
	// Legacy Receipt
	legacyReceipt.Bloom = CreateBloom(legacyReceipt)
	have, err := legacyReceipt.MarshalBinary()
	if err != nil {
		t.Fatalf("marshal binary error: %v", err)
	}
	legacyReceipts := Receipts{legacyReceipt}
	buf := new(bytes.Buffer)
	legacyReceipts.EncodeIndex(0, buf)
	haveEncodeIndex := buf.Bytes()
	if !bytes.Equal(have, haveEncodeIndex) {
		t.Errorf("BinaryMarshal and EncodeIndex mismatch, got %x want %x", have, haveEncodeIndex)
	}
	buf.Reset()
	if err := legacyReceipt.EncodeRLP(buf); err != nil {
		t.Fatalf("encode rlp error: %v", err)
	}
	haveRLPEncode := buf.Bytes()
	if !bytes.Equal(have, haveRLPEncode) {
		t.Errorf("BinaryMarshal and EncodeRLP mismatch for legacy tx, got %x want %x", have, haveRLPEncode)
	}
	legacyWant := common.FromHex("f901c58001b9010000000000000010000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000500000000000000000000000000000000000014000000000000000000000000000000000000000000000000000000000000000000000000000010000080000000000000000000004000000000000000000000000000040000000000000000000000000000800000000000000000000000000000000000000000000000000000400000000000000000000000000000000000000000000000000000000000010000000000000000000000000000000000000000000000000000000000000f8bef85d940000000000000000000000000000000000000011f842a0000000000000000000000000000000000000000000000000000000000000deada0000000000000000000000000000000000000000000000000000000000000beef830100fff85d940000000000000000000000000000000000000111f842a0000000000000000000000000000000000000000000000000000000000000deada0000000000000000000000000000000000000000000000000000000000000beef830100ff")
	if !bytes.Equal(have, legacyWant) {
		t.Errorf("encoded RLP mismatch, got %x want %x", have, legacyWant)
	}

	// 2930 Receipt
	buf.Reset()
	accessListReceipt.Bloom = CreateBloom(accessListReceipt)
	have, err = accessListReceipt.MarshalBinary()
	if err != nil {
		t.Fatalf("marshal binary error: %v", err)
	}
	accessListReceipts := Receipts{accessListReceipt}
	accessListReceipts.EncodeIndex(0, buf)
	haveEncodeIndex = buf.Bytes()
	if !bytes.Equal(have, haveEncodeIndex) {
		t.Errorf("BinaryMarshal and EncodeIndex mismatch, got %x want %x", have, haveEncodeIndex)
	}
	accessListWant := common.FromHex("01f901c58001b9010000000000000010000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000500000000000000000000000000000000000014000000000000000000000000000000000000000000000000000000000000000000000000000010000080000000000000000000004000000000000000000000000000040000000000000000000000000000800000000000000000000000000000000000000000000000000000400000000000000000000000000000000000000000000000000000000000010000000000000000000000000000000000000000000000000000000000000f8bef85d940000000000000000000000000000000000000011f842a0000000000000000000000000000000000000000000000000000000000000deada0000000000000000000000000000000000000000000000000000000000000beef830100fff85d940000000000000000000000000000000000000111f842a0000000000000000000000000000000000000000000000000000000000000deada0000000000000000000000000000000000000000000000000000000000000beef830100ff")
	if !bytes.Equal(have, accessListWant) {
		t.Errorf("encoded RLP mismatch, got %x want %x", have, accessListWant)
	}

	// 1559 Receipt
	buf.Reset()
	eip1559Receipt.Bloom = CreateBloom(eip1559Receipt)
	have, err = eip1559Receipt.MarshalBinary()
	if err != nil {
		t.Fatalf("marshal binary error: %v", err)
	}
	eip1559Receipts := Receipts{eip1559Receipt}
	eip1559Receipts.EncodeIndex(0, buf)
	haveEncodeIndex = buf.Bytes()
	if !bytes.Equal(have, haveEncodeIndex) {
		t.Errorf("BinaryMarshal and EncodeIndex mismatch, got %x want %x", have, haveEncodeIndex)
	}
	eip1559Want := common.FromHex("02f901c58001b9010000000000000010000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000500000000000000000000000000000000000014000000000000000000000000000000000000000000000000000000000000000000000000000010000080000000000000000000004000000000000000000000000000040000000000000000000000000000800000000000000000000000000000000000000000000000000000400000000000000000000000000000000000000000000000000000000000010000000000000000000000000000000000000000000000000000000000000f8bef85d940000000000000000000000000000000000000011f842a0000000000000000000000000000000000000000000000000000000000000deada0000000000000000000000000000000000000000000000000000000000000beef830100fff85d940000000000000000000000000000000000000111f842a0000000000000000000000000000000000000000000000000000000000000deada0000000000000000000000000000000000000000000000000000000000000beef830100ff")
	if !bytes.Equal(have, eip1559Want) {
		t.Errorf("encoded RLP mismatch, got %x want %x", have, eip1559Want)
	}
}

func TestReceiptUnmarshalBinary(t *testing.T) {
	// Legacy Receipt
	legacyBinary := common.FromHex("f901c58001b9010000000000000010000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000500000000000000000000000000000000000014000000000000000000000000000000000000000000000000000000000000000000000000000010000080000000000000000000004000000000000000000000000000040000000000000000000000000000800000000000000000000000000000000000000000000000000000400000000000000000000000000000000000000000000000000000000000010000000000000000000000000000000000000000000000000000000000000f8bef85d940000000000000000000000000000000000000011f842a0000000000000000000000000000000000000000000000000000000000000deada0000000000000000000000000000000000000000000000000000000000000beef830100fff85d940000000000000000000000000000000000000111f842a0000000000000000000000000000000000000000000000000000000000000deada0000000000000000000000000000000000000000000000000000000000000beef830100ff")
	gotLegacyReceipt := new(Receipt)
	if err := gotLegacyReceipt.UnmarshalBinary(legacyBinary); err != nil {
		t.Fatalf("unmarshal binary error: %v", err)
	}
	legacyReceipt.Bloom = CreateBloom(legacyReceipt)
	if !reflect.DeepEqual(gotLegacyReceipt, legacyReceipt) {
		t.Errorf("receipt unmarshalled from binary mismatch, got %v want %v", gotLegacyReceipt, legacyReceipt)
	}

	// 2930 Receipt
	accessListBinary := common.FromHex("01f901c58001b9010000000000000010000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000500000000000000000000000000000000000014000000000000000000000000000000000000000000000000000000000000000000000000000010000080000000000000000000004000000000000000000000000000040000000000000000000000000000800000000000000000000000000000000000000000000000000000400000000000000000000000000000000000000000000000000000000000010000000000000000000000000000000000000000000000000000000000000f8bef85d940000000000000000000000000000000000000011f842a0000000000000000000000000000000000000000000000000000000000000deada0000000000000000000000000000000000000000000000000000000000000beef830100fff85d940000000000000000000000000000000000000111f842a0000000000000000000000000000000000000000000000000000000000000deada0000000000000000000000000000000000000000000000000000000000000beef830100ff")
	gotAccessListReceipt := new(Receipt)
	if err := gotAccessListReceipt.UnmarshalBinary(accessListBinary); err != nil {
		t.Fatalf("unmarshal binary error: %v", err)
	}
	accessListReceipt.Bloom = CreateBloom(accessListReceipt)
	if !reflect.DeepEqual(gotAccessListReceipt, accessListReceipt) {
		t.Errorf("receipt unmarshalled from binary mismatch, got %v want %v", gotAccessListReceipt, accessListReceipt)
	}

	// 1559 Receipt
	eip1559RctBinary := common.FromHex("02f901c58001b9010000000000000010000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000500000000000000000000000000000000000014000000000000000000000000000000000000000000000000000000000000000000000000000010000080000000000000000000004000000000000000000000000000040000000000000000000000000000800000000000000000000000000000000000000000000000000000400000000000000000000000000000000000000000000000000000000000010000000000000000000000000000000000000000000000000000000000000f8bef85d940000000000000000000000000000000000000011f842a0000000000000000000000000000000000000000000000000000000000000deada0000000000000000000000000000000000000000000000000000000000000beef830100fff85d940000000000000000000000000000000000000111f842a0000000000000000000000000000000000000000000000000000000000000deada0000000000000000000000000000000000000000000000000000000000000beef830100ff")
	got1559Receipt := new(Receipt)
	if err := got1559Receipt.UnmarshalBinary(eip1559RctBinary); err != nil {
		t.Fatalf("unmarshal binary error: %v", err)
	}
	eip1559Receipt.Bloom = CreateBloom(eip1559Receipt)
	if !reflect.DeepEqual(got1559Receipt, eip1559Receipt) {
		t.Errorf("receipt unmarshalled from binary mismatch, got %v want %v", got1559Receipt, eip1559Receipt)
	}
}

func TestSlimReceiptEncodingDecoding(t *testing.T) {
	tests := []*Receipt{
		legacyReceipt,
		accessListReceipt,
		eip1559Receipt,
		{
			Type:              BlobTxType,
			Status:            ReceiptStatusSuccessful,
			CumulativeGasUsed: 100,
			Logs:              []*Log{},
		},
	}
	for i, want := range tests {
		enc, err := rlp.EncodeToBytes((*SlimReceipt)(want))
		if err != nil {
			t.Fatalf("test %d: encode error: %v", i, err)
		}
		got := new(SlimReceipt)
		if err := rlp.DecodeBytes(enc, got); err != nil {
			t.Fatalf("test %d: decode error: %v", i, err)
		}
		if got.Type != want.Type {
			t.Errorf("test %d: Type mismatch: got %d, want %d", i, got.Type, want.Type)
		}
		if got.Status != want.Status {
			t.Errorf("test %d: Status mismatch: got %d, want %d", i, got.Status, want.Status)
		}
		if !bytes.Equal(got.PostState, want.PostState) {
			t.Errorf("test %d: PostState mismatch: got %x, want %x", i, got.PostState, want.PostState)
		}
		if got.CumulativeGasUsed != want.CumulativeGasUsed {
			t.Errorf("test %d: CumulativeGasUsed mismatch: got %d, want %d", i, got.CumulativeGasUsed, want.CumulativeGasUsed)
		}
		if len(got.Logs) != len(want.Logs) {
			t.Errorf("test %d: Logs length mismatch: got %d, want %d", i, len(got.Logs), len(want.Logs))
		}
	}
}

func clearComputedFieldsOnReceipts(receipts []*Receipt) []*Receipt {
	r := make([]*Receipt, len(receipts))
	for i, receipt := range receipts {
		r[i] = clearComputedFieldsOnReceipt(receipt)
	}
	return r
}

func clearComputedFieldsOnReceipt(receipt *Receipt) *Receipt {
	cpy := *receipt
	cpy.TxHash = common.Hash{0xff, 0xff, 0x11}
	cpy.BlockHash = common.Hash{0xff, 0xff, 0x22}
	cpy.BlockNumber = big.NewInt(math.MaxUint32)
	cpy.TransactionIndex = math.MaxUint32
	cpy.ContractAddress = common.Address{0xff, 0xff, 0x33}
	cpy.GasUsed = 0xffffffff
	cpy.Logs = clearComputedFieldsOnLogs(receipt.Logs)
	cpy.EffectiveGasPrice = big.NewInt(0)
	cpy.BlobGasUsed = 0
	cpy.BlobGasPrice = nil
	cpy.Bloom = CreateBloom(&cpy)
	return &cpy
}

func clearComputedFieldsOnLogs(logs []*Log) []*Log {
	l := make([]*Log, len(logs))
	for i, log := range logs {
		cpy := *log
		cpy.BlockNumber = math.MaxUint32
		cpy.BlockHash = common.Hash{}
		cpy.TxHash = common.Hash{}
		cpy.TxIndex = math.MaxUint32
		cpy.Index = math.MaxUint32
		l[i] = &cpy
	}
	return l
}

// TestReceiptForStorageDecode mixes frame receipts with regular receipts to
// exercise the format discriminator and detect overreads into the next item.
func TestReceiptForStorageDecode(t *testing.T) {
	payer := common.Address{0x3}
	logs := []*Log{{Address: common.Address{0x1}, Topics: []common.Hash{{0x2}}, Data: []byte{0x3}}}
	valid := []*ReceiptForStorage{{Status: ReceiptStatusSuccessful, CumulativeGasUsed: 21000, Logs: logs}}
	// Neither consensus nor storage carries the overall status.
	for _, test := range []struct {
		frames []uint64
		status uint64
	}{
		{[]uint64{1, 1}, ReceiptStatusSuccessful},
		{[]uint64{1, 0}, ReceiptStatusFailed},
		{[]uint64{1, 1, 0, 2}, ReceiptStatusFailed},
		{[]uint64{1, 2}, ReceiptStatusFailed},
	} {
		receipt := &Receipt{Type: FrameTxType, CumulativeGasUsed: 90000, Payer: &payer, Logs: logs, Status: test.status}
		for i, status := range test.frames {
			receipt.FrameReceipts = append(receipt.FrameReceipts, FrameReceipt{
				Status:       status,
				GasUsed:      uint64(i+1) * 10,
				StateGasUsed: uint64(i) * 5,
				Logs:         []*Log{},
			})
		}
		receipt.FrameReceipts[0].Logs = logs
		receipt.Bloom = CreateBloom(receipt)
		valid = append(valid, (*ReceiptForStorage)(receipt))

		encoded, err := receipt.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		var consensus, fromJSON Receipt
		if err := consensus.UnmarshalBinary(encoded); err != nil {
			t.Fatal(err)
		}
		encoded, err = json.Marshal(receipt)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(encoded, &fromJSON); err != nil {
			t.Fatal(err)
		}
		for _, got := range []*Receipt{&consensus, &fromJSON} {
			if got.Status != test.status || !reflect.DeepEqual(got.FrameReceipts, receipt.FrameReceipts) {
				t.Errorf("frames %v: got status %d, receipts %+v", test.frames, got.Status, got.FrameReceipts)
			}
		}
	}
	valid = append(valid,
		&ReceiptForStorage{Type: DynamicFeeTxType, Status: ReceiptStatusFailed, Logs: []*Log{}},
		&ReceiptForStorage{PostState: common.Hash{0x4}.Bytes(), CumulativeGasUsed: 1, Logs: []*Log{}},
	)
	enc, err := rlp.EncodeToBytes(valid)
	if err != nil {
		t.Fatal(err)
	}
	var decoded []*ReceiptForStorage
	if err := rlp.DecodeBytes(enc, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != len(valid) {
		t.Fatalf("decoded %d receipts, want %d", len(decoded), len(valid))
	}
	for i, receipt := range valid {
		want := *receipt
		if want.Type != FrameTxType {
			want.Type = LegacyTxType // Only frame transactions retain their type.
		}
		if !reflect.DeepEqual(decoded[i], &want) {
			t.Errorf("receipt %d: got %+v, want %+v", i, decoded[i], &want)
		}
	}

	malformed := []struct {
		name   string
		fields []any
	}{
		{"invalid status", []any{[]byte{2}, uint64(1), []any{}}},
		{"status is a list", []any{[]any{}, uint64(1), []any{}}},
		{"missing logs", []any{[]byte{1}, uint64(1)}},
		{"junk after logs", []any{[]byte{1}, uint64(1), []any{}, uint64(9)}},
		{"junk after frames", []any{uint64(1), payer, []any{}, uint64(9)}},
		{"non-canonical frame gas", []any{[]byte{0, 1}, payer, []any{}}},
		{"frame gas overflows", []any{[]byte{1, 0, 0, 0, 0, 0, 0, 0, 0}, payer, []any{}}},
	}
	regular := []any{[]byte{1}, uint64(1), []any{}}
	for _, tt := range malformed {
		enc, err := rlp.EncodeToBytes([]any{tt.fields, regular})
		if err != nil {
			t.Fatalf("%s: encode error: %v", tt.name, err)
		}
		var got []*ReceiptForStorage
		if err := rlp.DecodeBytes(enc, &got); err == nil {
			t.Errorf("%s: decode accepted malformed receipt", tt.name)
		}
	}
}

// TestFrameReceiptUnmarshalJSON checks that frame receipts decode from both
// the t8n encoding and the JSON-RPC one, where gasUsed spans both dimensions.
func TestFrameReceiptUnmarshalJSON(t *testing.T) {
	want := FrameReceipt{Status: 1, GasUsed: 100, StateGasUsed: 50, Logs: []*Log{}}
	for _, input := range []string{
		`{"status":1,"gasUsed":100,"stateGasUsed":50,"logs":[]}`,
		`{"status":"0x1","gasUsed":"0x96","executionGasUsed":"0x64","stateGasUsed":"0x32","logs":[]}`,
		`{"status":1,"executionGasUsed":"0x64","stateGasUsed":"0x32","logs":[]}`,
	} {
		var have FrameReceipt
		if err := json.Unmarshal([]byte(input), &have); err != nil {
			t.Errorf("%s: %v", input, err)
		} else if !reflect.DeepEqual(have, want) {
			t.Errorf("%s: want %+v, have %+v", input, want, have)
		}
	}
	for _, input := range []string{
		`{"status":"0x1","gasUsed":"0x64","executionGasUsed":"0x64","stateGasUsed":"0x32","logs":[]}`,
		`{"gasUsed":"0x64","logs":[]}`,
		`{"status":"0x1","logs":[]}`,
		`{"status":"0x1","gasUsed":"0x64"}`,
	} {
		var have FrameReceipt
		if err := json.Unmarshal([]byte(input), &have); err == nil {
			t.Errorf("%s: expected error, have %+v", input, have)
		}
	}
}

// TestFrameReceiptWithoutLogsJSON checks that a decoded frame transaction
// receipt without any logs survives a JSON round trip.
func TestFrameReceiptWithoutLogsJSON(t *testing.T) {
	receipt := &Receipt{
		Type:              FrameTxType,
		CumulativeGasUsed: 21000,
		Payer:             &common.Address{0x1},
		FrameReceipts:     []FrameReceipt{{Status: ReceiptStatusSuccessful, GasUsed: 21000}},
	}
	encoded, err := receipt.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	var decoded, have Receipt
	if err := decoded.UnmarshalBinary(encoded); err != nil {
		t.Fatal(err)
	}
	if encoded, err = json.Marshal(&decoded); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &have); err != nil {
		t.Fatalf("%s: %v", encoded, err)
	}
	if !reflect.DeepEqual(have.FrameReceipts, decoded.FrameReceipts) {
		t.Errorf("want %+v, have %+v", decoded.FrameReceipts, have.FrameReceipts)
	}
}

// TestFrameTxUnmarshalRPCNames checks that a frame transaction decodes from
// the JSON-RPC field names as well as the transaction's own.
func TestFrameTxUnmarshalRPCNames(t *testing.T) {
	target := common.Address{0xbb}
	inner := testFrameTx(nil)
	inner.Sender = common.Address{0xaa}
	inner.Frames[0].Target = &target
	inner.Frames[0].GasLimits = Limits{Execution: 30000, State: 100}
	inner.Frames[0].Data = []byte{0x1}
	inner.Fees = Fees{MaxFee: uint256.NewInt(100), MaxPriorityFeePerGas: uint256.NewInt(2)}
	tx := NewTx(inner)
	own, err := json.Marshal(tx)
	if err != nil {
		t.Fatal(err)
	}
	rpc := `{"type":"0x6","chainId":"0x1","nonce":"0x0","from":"0xaa00000000000000000000000000000000000000",` +
		`"frames":[{"mode":"0x2","flags":"0x0","target":"0xbb00000000000000000000000000000000000000","executionGas":"0x7530","stateGas":"0x64","value":"0x0","data":"0x01"}],` +
		`"nonceKeys":[],"maxPriorityFeePerGas":"0x2","maxFee":"0x64","blobVersionedHashes":[]}`
	for _, input := range []string{string(own), rpc} {
		var have Transaction
		if err := json.Unmarshal([]byte(input), &have); err != nil {
			t.Errorf("%s: %v", input, err)
		} else if have.Hash() != tx.Hash() {
			t.Errorf("%s: hash changed, want %x have %x", input, tx.Hash(), have.Hash())
		}
	}
}

// TestSlimReceiptFrameRoundTrip checks that SlimReceipt (used by era archives)
// preserves frame payer, per-frame receipts, logs, and consensus receipt root.
func TestSlimReceiptFrameRoundTrip(t *testing.T) {
	payer := common.HexToAddress("0xbeef")
	orig := &Receipt{
		Type:              FrameTxType,
		Status:            ReceiptStatusSuccessful,
		CumulativeGasUsed: 55000,
		Payer:             &payer,
		FrameReceipts: []FrameReceipt{
			{Status: 1, GasUsed: 30000, StateGasUsed: 1530},
			{Status: 1, GasUsed: 25000, Logs: []*Log{{Address: payer, Data: []byte{0x42}}}},
		},
		Logs: []*Log{{Address: payer, Data: []byte{0x42}}},
	}
	encoded, err := rlp.EncodeToBytes((*SlimReceipt)(orig))
	if err != nil {
		t.Fatal(err)
	}
	var decoded SlimReceipt
	if err := rlp.DecodeBytes(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	got := (*Receipt)(&decoded)
	if got.Type != FrameTxType || got.Payer == nil || *got.Payer != payer || len(got.FrameReceipts) != 2 || len(got.Logs) != 1 {
		t.Fatalf("slim frame receipt lost fields: %+v", got)
	}
	gotBin, err := got.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	origBin, err := orig.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBin, origBin) {
		t.Fatalf("consensus receipt encoding mismatch: got %x want %x", gotBin, origBin)
	}
}
