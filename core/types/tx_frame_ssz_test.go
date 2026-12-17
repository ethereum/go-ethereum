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
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

// frameTxVector is a transaction hash vector of EIP-8141, shared with the
// frametx package.
type frameTxVector struct {
	Name           string        `json:"name"`
	RawTransaction hexutil.Bytes `json:"rawTransaction"`
	SigHash        common.Hash   `json:"sigHash"`
	TxRoot         common.Hash   `json:"txRoot"`
	TxHash         common.Hash   `json:"txHash"`
}

func frameTxVectors(t *testing.T) []frameTxVector {
	data, err := os.ReadFile("frametx/testdata/transaction-hash-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []frameTxVector
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	return vectors
}

func TestFrameTxSSZVectors(t *testing.T) {
	for _, v := range frameTxVectors(t) {
		var tx Transaction
		if err := tx.UnmarshalBinary(v.RawTransaction); err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		enc, err := tx.MarshalBinary()
		if err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		if !bytes.Equal(enc, v.RawTransaction) {
			t.Errorf("%s: encoding differs", v.Name)
		}
		if got := tx.Hash(); got != v.TxHash {
			t.Errorf("%s: hash %x, want %x", v.Name, got, v.TxHash)
		}
		if got := LatestSignerForChainID(tx.ChainId()).Hash(&tx); got != v.SigHash {
			t.Errorf("%s: sig hash %x, want %x", v.Name, got, v.SigHash)
		}
		var trieValue bytes.Buffer
		Transactions{&tx}.EncodeIndex(0, &trieValue)
		if want := append([]byte{FrameTxType}, v.TxRoot[:]...); !bytes.Equal(trieValue.Bytes(), want) {
			t.Errorf("%s: trie value %x, want %x", v.Name, trieValue.Bytes(), want)
		}
		// A transaction built in memory sizes and encodes as the decoded one.
		built := NewTx(tx.inner.copy())
		if built.Size() != uint64(len(enc)) {
			t.Errorf("%s: size %d, want %d", v.Name, built.Size(), len(enc))
		}
		if built.Hash() != v.TxHash {
			t.Errorf("%s: rebuilt hash %x, want %x", v.Name, built.Hash(), v.TxHash)
		}
		// JSON carries the frames in their SSZ form and the proofs beside them.
		js, err := json.Marshal(&tx)
		if err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		var fromJSON Transaction
		if err := json.Unmarshal(js, &fromJSON); err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		if fromJSON.Hash() != v.TxHash {
			t.Errorf("%s: JSON round trip changed the hash", v.Name)
		}
	}
}

// TestFrameTxProofReplacement checks that the identifying hash covers the
// proofs while the signature hash only commits to their length.
func TestFrameTxProofReplacement(t *testing.T) {
	for _, v := range frameTxVectors(t) {
		var tx Transaction
		if err := tx.UnmarshalBinary(v.RawTransaction); err != nil {
			t.Fatal(err)
		}
		inner := tx.inner.(*FrameTx)
		if len(inner.Frames) == 0 || inner.Frames[0].Mode != ModeProof || len(inner.Frames[0].Data) == 64 {
			continue
		}
		cpy := inner.copy().(*FrameTx)
		cpy.Frames[0].Data[len(cpy.Frames[0].Data)-1] ^= 1
		replaced := NewTx(cpy)
		if replaced.Hash() == tx.Hash() {
			t.Errorf("%s: replacing a proof kept the hash", v.Name)
		}
		signer := LatestSignerForChainID(tx.ChainId())
		if signer.Hash(replaced) != signer.Hash(&tx) {
			t.Errorf("%s: replacing a proof changed the sig hash", v.Name)
		}
	}
}

// TestFrameTxSSZNotRepresentable checks that a frame transaction the SSZ form
// cannot hold fails to encode instead of being truncated.
func TestFrameTxSSZNotRepresentable(t *testing.T) {
	zero := common.Address{}
	for name, mutate := range map[string]func(*FrameTx){
		"mode above 255":      func(tx *FrameTx) { tx.Frames[0].Mode = 256 + ModeSender },
		"flags above 255":     func(tx *FrameTx) { tx.Frames[0].Flags = 256 },
		"zero address target": func(tx *FrameTx) { tx.Frames[0].Target = &zero },
	} {
		tx := testFrameTx(nil)
		mutate(tx)
		if _, err := NewTx(tx).MarshalBinary(); err == nil {
			t.Errorf("%s: encoded", name)
		}
		if err := tx.ValidateStatic(); err == nil {
			t.Errorf("%s: statically valid", name)
		}
	}
}

// TestFrameReceiptSSZ checks the receipt of test_receipts in EIP-8141's
// assets/eip-8141/tests.py: its trie value is its type byte and SSZ root, and
// its encoding round-trips.
func TestFrameReceiptSSZ(t *testing.T) {
	log := &Log{
		Address: common.HexToAddress("0x2222222222222222222222222222222222222222"),
		Topics:  []common.Hash{common.BigToHash(common.Big1), common.BigToHash(common.Big2)},
		Data:    []byte{0x00, 0x80, 0xff},
	}
	payer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	receipt := &Receipt{
		Type:              FrameTxType,
		CumulativeGasUsed: 121_000,
		Payer:             &payer,
		FrameReceipts: []FrameReceipt{
			{Status: 1, GasUsed: 8_000},
			{Status: 1, GasUsed: 41_000, StateGasUsed: 32_000, Logs: []*Log{log, log}},
			{Status: 0, GasUsed: 30_000},
			{Status: 2},
		},
	}
	var trieValue bytes.Buffer
	Receipts{receipt}.EncodeIndex(0, &trieValue)
	want := append([]byte{FrameTxType}, common.FromHex("0x3f3e7983830488e65ac01775115047df92b1d644a089de428c2235f4124ea779")...)
	if !bytes.Equal(trieValue.Bytes(), want) {
		t.Fatalf("trie value %x, want %x", trieValue.Bytes(), want)
	}
	enc, err := receipt.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	var dec Receipt
	if err := dec.UnmarshalBinary(enc); err != nil {
		t.Fatal(err)
	}
	var decTrieValue bytes.Buffer
	Receipts{&dec}.EncodeIndex(0, &decTrieValue)
	if !bytes.Equal(decTrieValue.Bytes(), want) || len(dec.Logs) != 2 || dec.Status != ReceiptStatusFailed {
		t.Fatalf("receipt does not round-trip: %+v", dec)
	}
}

// TestJoinFrameProofs checks that the SSZ form of frames joins back with its
// proofs only if they match the proof frames.
func TestJoinFrameProofs(t *testing.T) {
	target := common.Address{0x81, 0xa1}
	frames := []Frame{
		{Mode: ModeProof, Target: &target, Data: append(common.Hash{1}.Bytes(), make([]byte, 32+3)...)},
		{Mode: ModeSender, Data: []byte{1}},
	}
	split, proofs := SplitFrameProofs(frames)
	joined, err := JoinFrameProofs(split, proofs)
	if err != nil || !bytes.Equal(joined[0].Data, frames[0].Data) || !bytes.Equal(joined[1].Data, frames[1].Data) {
		t.Fatalf("round trip failed: %v", err)
	}
	for name, proofs := range map[string][][]byte{
		"missing proof": nil,
		"extra proof":   {proofs[0], {}},
		"longer proof":  {append(bytes.Clone(proofs[0]), 0)},
	} {
		if _, err := JoinFrameProofs(split, proofs); err == nil {
			t.Errorf("%s: joined", name)
		}
	}
	short := slices.Clone(split)
	short[0].Data = short[0].Data[:64]
	if _, err := JoinFrameProofs(short, proofs); err == nil {
		t.Error("proof frame without a length: joined")
	}
}
