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
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

// testdata/transaction-hash-vectors.json is assets/eip-8141/transaction-hash-vectors.json
// of ethereum/EIPs at 03f379c364f705432c408e9352f80084d3802e33.
type vector struct {
	Name           string        `json:"name"`
	RawTransaction hexutil.Bytes `json:"rawTransaction"`
	PayloadRoot    common.Hash   `json:"payloadRoot"`
	SigHash        common.Hash   `json:"sigHash"`
	ProofRoots     []common.Hash `json:"proofRoots"`
	ProofsRoot     common.Hash   `json:"proofsRoot"`
	TxRoot         common.Hash   `json:"txRoot"`
	TxHash         common.Hash   `json:"txHash"`
}

func loadVectors(t testing.TB) []vector {
	data, err := os.ReadFile("testdata/transaction-hash-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []vector
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	return vectors
}

func TestTransactionVectors(t *testing.T) {
	for _, v := range loadVectors(t) {
		if v.RawTransaction[0] != txType {
			t.Fatalf("%s: type byte %#x", v.Name, v.RawTransaction[0])
		}
		enc := v.RawTransaction[1:]
		tx, err := DecodeTransaction(enc)
		if err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		if !bytes.Equal(tx.Encode(), enc) {
			t.Errorf("%s: encoding differs", v.Name)
		}
		if got := common.Hash(tx.payloadRoot()); got != v.PayloadRoot {
			t.Errorf("%s: payload root %x, want %x", v.Name, got, v.PayloadRoot)
		}
		if got := tx.SigHash(); got != v.SigHash {
			t.Errorf("%s: sig hash %x, want %x", v.Name, got, v.SigHash)
		}
		for i, p := range tx.Proofs {
			if got := common.Hash(bytesRoot(p)); got != v.ProofRoots[i] {
				t.Errorf("%s: proof %d root %x, want %x", v.Name, i, got, v.ProofRoots[i])
			}
		}
		if got := common.Hash(tx.proofsRoot()); got != v.ProofsRoot {
			t.Errorf("%s: proofs root %x, want %x", v.Name, got, v.ProofsRoot)
		}
		if got := tx.HashTreeRoot(); got != v.TxRoot {
			t.Errorf("%s: tx root %x, want %x", v.Name, got, v.TxRoot)
		}
		if got := tx.Hash(); got != v.TxHash {
			t.Errorf("%s: tx hash %x, want %x", v.Name, got, v.TxHash)
		}
	}
}

// exampleReceipt is the receipt of test_receipts in assets/eip-8141/tests.py.
func exampleReceipt() *Receipt {
	log := Log{
		Address: common.HexToAddress("0x2222222222222222222222222222222222222222"),
		Topics:  []common.Hash{common.BigToHash(common.Big1), common.BigToHash(common.Big2)},
		Data:    []byte{0x00, 0x80, 0xff},
	}
	return &Receipt{
		CumulativeGasUsed: 121_000,
		Payer:             common.HexToAddress("0x1111111111111111111111111111111111111111"),
		FrameReceipts: []FrameReceipt{
			{Status: 1, GasUsed: GasAmounts{8_000, 0}},
			{Status: 1, GasUsed: GasAmounts{41_000, 32_000}, Logs: []Log{log, log}},
			{Status: 0, GasUsed: GasAmounts{30_000, 0}},
			{Status: 2},
		},
	}
}

func TestReceiptRoot(t *testing.T) {
	r := exampleReceipt()
	want := common.HexToHash("0x3f3e7983830488e65ac01775115047df92b1d644a089de428c2235f4124ea779")
	if got := r.HashTreeRoot(); got != want {
		t.Fatalf("receipt root %x, want %x", got, want)
	}
	enc := r.Encode()
	dec, err := DecodeReceipt(enc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(dec.Encode(), enc) || dec.HashTreeRoot() != want {
		t.Fatal("receipt does not round-trip")
	}
}

func TestDecodeInvalid(t *testing.T) {
	var mixed []byte
	for _, v := range loadVectors(t) {
		if v.Name == "mixed" {
			mixed = v.RawTransaction[1:]
		}
	}
	tx, err := DecodeTransaction(mixed)
	if err != nil {
		t.Fatal(err)
	}
	mutate := func(f func(b []byte) []byte) []byte { return f(bytes.Clone(mixed)) }
	reencode := func(f func(tx *Transaction)) []byte {
		cpy, _ := DecodeTransaction(mixed)
		f(cpy)
		return cpy.Encode()
	}
	frameStart := func(b []byte, i int) int { // position of the i-th frame's selector in b
		frames := 9 + int(binary.LittleEndian.Uint32(b[9+64:]))
		return frames + int(binary.LittleEndian.Uint32(b[frames+4*i:]))
	}
	if tx.Frames[0].Mode != modeProof || tx.Frames[len(tx.Frames)-1].Mode == modeProof {
		t.Fatal("mixed vector no longer starts with a proof frame")
	}
	for _, test := range []struct {
		name string
		enc  []byte
		want error
	}{
		{"trailing byte", append(bytes.Clone(mixed), 0), errProofs},
		{"offset gap", mutate(func(b []byte) []byte {
			b[0] = 9
			return append(b[:9], append([]byte{0}, b[8:]...)...)
		}), errOffset},
		{"truncated", mixed[:len(mixed)-1], errProofs},
		{"payload selector", mutate(func(b []byte) []byte { b[8] = 0x02; return b }), errSelector},
		{"frame selector 0", mutate(func(b []byte) []byte { b[frameStart(b, 0)] = 0; return b }), errSelector},
		{"frame selector 2", mutate(func(b []byte) []byte { b[frameStart(b, 0)] = 2; return b }), errSelector},
		{"frame selector 3", mutate(func(b []byte) []byte { b[frameStart(b, 0)] = 3; return b }), errSelector},
		{"proof frame mode", mutate(func(b []byte) []byte { b[frameStart(b, 0)+1] = 1; return b }), errProofs},
		{"proof frame value", reencode(func(tx *Transaction) { tx.Frames[0].Value.SetUint64(1) }), errProofs},
		{"proof frame without target", reencode(func(tx *Transaction) { tx.Frames[0].Target = common.Address{} }), errProofs},
		{"proof frame claim only", reencode(func(tx *Transaction) { tx.Frames[0].Data = tx.Frames[0].Data[:claimSize] }), errProofs},
		{"proof frame data byte after length", reencode(func(tx *Transaction) { tx.Frames[0].Data = append(tx.Frames[0].Data, 0) }), errProofs},
		{"proof frame short length", reencode(func(tx *Transaction) { tx.Frames[0].Data = tx.Frames[0].Data[:proofDataSize-1] }), errProofs},
		{"proof frame length byte order", reencode(func(tx *Transaction) {
			d := tx.Frames[0].Data
			d[claimSize], d[claimSize+3] = d[claimSize+3], d[claimSize]
		}), errProofs},
		{"missing proof", reencode(func(tx *Transaction) { tx.Proofs = tx.Proofs[:len(tx.Proofs)-1] }), errProofs},
		{"extra proof", reencode(func(tx *Transaction) { tx.Proofs = append(tx.Proofs, nil) }), errProofs},
		{"proof length", reencode(func(tx *Transaction) { tx.Proofs[0] = append(tx.Proofs[0], 0) }), errProofs},
		{"proof frame after another frame", reencode(func(tx *Transaction) {
			tx.Frames[0], tx.Frames[len(tx.Frames)-1] = tx.Frames[len(tx.Frames)-1], tx.Frames[0]
		}), errProofs},
		{"too many frames", reencode(func(tx *Transaction) {
			for len(tx.Frames) <= 64 {
				tx.Frames = append(tx.Frames, tx.Frames[len(tx.Frames)-1])
			}
		}), errTooLong},
	} {
		if _, err := DecodeTransaction(test.enc); !errors.Is(err, test.want) {
			t.Errorf("%s: got %v, want %v", test.name, err, test.want)
		}
	}
}

func FuzzDecodeTransaction(f *testing.F) {
	for _, v := range loadVectors(f) {
		f.Add([]byte(v.RawTransaction[1:]))
	}
	f.Fuzz(func(t *testing.T, enc []byte) {
		if tx, err := DecodeTransaction(enc); err == nil && !bytes.Equal(tx.Encode(), enc) {
			t.Fatalf("decoded %x but encodes to %x", enc, tx.Encode())
		}
	})
}

func FuzzDecodeReceipt(f *testing.F) {
	f.Add(exampleReceipt().Encode())
	f.Fuzz(func(t *testing.T, enc []byte) {
		if r, err := DecodeReceipt(enc); err == nil && !bytes.Equal(r.Encode(), enc) {
			t.Fatalf("decoded %x but encodes to %x", enc, r.Encode())
		}
	})
}
