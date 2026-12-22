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
	"errors"
	"math"
	"math/big"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
)

func testFrameTx(nonceKeys FrameNonceKeys) *FrameTx {
	return &FrameTx{
		ChainID:   uint256.NewInt(1),
		NonceKeys: nonceKeys,
		Frames:    []Frame{{Mode: ModeSender, Value: new(uint256.Int), GasLimits: Limits{Execution: 21000}}},
		Fees:      Fees{MaxFee: uint256.NewInt(1), MaxPriorityFeePerGas: uint256.NewInt(1)},
	}
}

// TestFrameTxNonceKeysDecode checks that a frame transaction with nonce keys is
// rejected by static validation and not while decoding: a body carrying it must
// decode, and encode to the same bytes, for a syncing node to find the block
// invalid.
func TestFrameTxNonceKeysDecode(t *testing.T) {
	for name, keys := range map[string]any{
		"zero key":     []uint64{0},
		"two keys":     []uint64{1, 2},
		"overwide key": []*big.Int{new(big.Int).Lsh(big.NewInt(1), 256)},
	} {
		enc, err := rlp.EncodeToBytes(keys)
		if err != nil {
			t.Fatal(err)
		}
		tx := NewTx(testFrameTx(enc))
		body, err := rlp.EncodeToBytes(&Body{Transactions: []*Transaction{tx}})
		if err != nil {
			t.Fatal(err)
		}
		var dec Body
		if err := rlp.DecodeBytes(body, &dec); err != nil {
			t.Fatalf("%s: body doesn't decode: %v", name, err)
		}
		if have, err := rlp.EncodeToBytes(&dec); err != nil || !bytes.Equal(have, body) {
			t.Fatalf("%s: body encodes to %x (err %v), want %x", name, have, err, body)
		}
		err = dec.Transactions[0].FrameTxValidateStatic()
		if !errors.Is(err, ErrFrameTxInvalidFormat) || !strings.Contains(err.Error(), "nonce keys must be empty") {
			t.Fatalf("%s: static validation returned %v", name, err)
		}
	}
	// The empty list is valid, and a value that is not a list doesn't decode.
	payload, _ := NewTx(testFrameTx(nil)).MarshalBinary()
	tx := new(Transaction)
	if err := tx.UnmarshalBinary(payload); err != nil {
		t.Fatalf("empty nonce keys: %v", err)
	}
	if err := tx.FrameTxValidateStatic(); err != nil {
		t.Fatalf("empty nonce keys: %v", err)
	}
	if err := rlp.DecodeBytes([]byte{0x01}, new(FrameNonceKeys)); err == nil {
		t.Fatal("non-list nonce keys decoded")
	}
}

// TestFrameTxNonceKeysAlloc checks that decoding a payload of nothing but nonce
// keys costs no more than a copy of it, however many keys it holds.
func TestFrameTxNonceKeysAlloc(t *testing.T) {
	keys, err := rlp.EncodeToBytes([]any{rlp.RawValue(bytes.Repeat([]byte{0x01}, 10<<20))}) // 1 byte per key
	if err != nil {
		t.Fatal(err)
	}
	payload, err := NewTx(testFrameTx(keys)).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err = new(Transaction).UnmarshalBinary(payload)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > uint64(len(payload))+64<<10 {
		t.Fatalf("decoding allocated %d bytes for a %d byte payload", allocated, len(payload))
	}
}

// TestFrameTxNonceKeysJSON checks that nonce keys survive the JSON encoding of a
// transaction, which holds them as numbers.
func TestFrameTxNonceKeysJSON(t *testing.T) {
	keys, err := rlp.EncodeToBytes([]uint64{0, 1, 0x1234})
	if err != nil {
		t.Fatal(err)
	}
	tx := NewTx(testFrameTx(keys))
	enc, err := tx.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if want := `"nonceKeys":["0x0","0x1","0x1234"]`; !strings.Contains(string(enc), want) {
		t.Fatalf("%s doesn't contain %s", enc, want)
	}
	var dec Transaction
	if err := dec.UnmarshalJSON(enc); err != nil {
		t.Fatal(err)
	}
	if dec.Hash() != tx.Hash() {
		t.Fatalf("transaction hash %x after a JSON round trip, want %x", dec.Hash(), tx.Hash())
	}
}

// TestFrameTxFloorGas checks the calldata floor against frames encoded
// independently: the base cost and every encoded frame byte, discounting
// only the proof bytes of explicitly targeted protocol verifiers.
func TestFrameTxFloorGas(t *testing.T) {
	target := common.BytesToAddress([]byte("target"))
	frames := []Frame{
		{Mode: ModeProof, Value: new(uint256.Int), GasLimits: Limits{Execution: 5000}, Data: append(Secp256k1Claim(target, common.Hash{}), make([]byte, 100)...)},
		{Mode: ModeProof, Target: &params.Secp256k1VerifierAddress, Value: new(uint256.Int), Data: append(Secp256k1Claim(target, common.Hash{}), make([]byte, 65)...)},
		{Mode: ModeProof, Target: &params.LeanSphincsVerifierAddress, Value: new(uint256.Int), Data: append(Secp256k1Claim(target, common.Hash{}), make([]byte, 6772)...)},
		{Mode: ModeVerify, Flags: 1, Value: new(uint256.Int), GasLimits: Limits{Execution: 21000, State: 1000}},
		{Mode: ModeSender, Target: &target, Value: new(uint256.Int).Lsh(uint256.NewInt(1), 70), GasLimits: Limits{Execution: 1 << 32}, Data: []byte{0xff, 0, 0xff}},
		{Mode: ModeDefault, Target: &target, Value: new(uint256.Int), Data: []byte{0x01}},
	}
	var contentBytes uint64
	for i := range frames {
		enc, err := rlp.EncodeToBytes(&frames[i])
		if err != nil {
			t.Fatal(err)
		}
		contentBytes += uint64(len(enc))
	}
	const proofBytes = 65 + 6772
	want := params.FrameTxIntrinsicGas + params.FrameTxFloorGasPerByte*(contentBytes-proofBytes) + params.ProofFloorGasPerByte*proofBytes
	have, err := FrameTxFloorGas(frames)
	if err != nil {
		t.Fatal(err)
	}
	if have != want {
		t.Fatalf("floor %d, want %d (%d content bytes)", have, want, contentBytes)
	}
	if allocs := testing.AllocsPerRun(100, func() { FrameTxFloorGas(frames) }); allocs != 0 {
		t.Fatalf("floor computation allocates %v times, want zero", allocs)
	}
}

func TestFrameTxStaticBounds(t *testing.T) {
	tx := testFrameTx(nil)
	tx.ChainID.SetAllOne() // The 128-bit fee bounds do not apply to chain ID.
	for _, fee := range []*uint256.Int{tx.Fees.MaxFee, tx.Fees.MaxPriorityFeePerGas} {
		fee.Lsh(uint256.NewInt(1), 128)
		if err := tx.ValidateStatic(); err == nil {
			t.Fatal("accepted a fee of 2**128")
		}
		fee.SubUint64(fee, 1)
		if err := tx.ValidateStatic(); err != nil {
			t.Fatal(err)
		}
	}
	// Let the calldata floor, rather than intrinsic + declared execution,
	// determine how much room remains for state gas.
	f := &tx.Frames[0]
	f.GasLimits = Limits{State: params.MaxTxTotalGas}
	f.Data = make([]byte, 1_000)
	floor, err := FrameTxFloorGas(tx.Frames)
	if err != nil {
		t.Fatal(err)
	}
	f.GasLimits.State -= floor
	if gas, err := FrameTxMaxGas(tx.Frames, tx.Sender); err != nil || gas != params.MaxTxTotalGas {
		t.Fatalf("max gas %d (%v), want %d", gas, err, params.MaxTxTotalGas)
	}
	if err := tx.ValidateStatic(); err != nil {
		t.Fatal(err)
	}
	f.GasLimits.State++
	if err := tx.ValidateStatic(); err == nil {
		t.Fatal("total gas cap did not include the binding floor")
	}
	// Adding the intrinsic gas to this budget overflows 64 bits.
	f.GasLimits = Limits{Execution: math.MaxUint64}
	if err := tx.ValidateStatic(); err == nil || !strings.Contains(err.Error(), "transaction gas limit too high") {
		t.Fatalf("overflowing gas limit: %v", err)
	}
}

// TestFrameMarshalJSONNilValue checks that a missing value encodes as zero in
// JSON, as it does in RLP.
func TestFrameMarshalJSONNilValue(t *testing.T) {
	want, err := json.Marshal(Frame{Value: new(uint256.Int)})
	if err != nil {
		t.Fatal(err)
	}
	have, err := json.Marshal(Frame{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(have, want) {
		t.Errorf("want %s, have %s", want, have)
	}
}

// TestFrameTxEffectiveGasPrice checks that the effective gas price of a frame
// transaction and its derived receipt is the EIP-8141 GASPRICE, which deducts
// the blob fees from the max_fee budget before spreading the tip over max_gas.
func TestFrameTxEffectiveGasPrice(t *testing.T) {
	const (
		gwei   = params.GWei
		maxGas = 100_000
	)
	frames := []Frame{{Mode: ModeSender, Value: new(uint256.Int)}}
	intrinsic, err := FrameTxIntrinsicGas(frames, common.Address{})
	if err != nil {
		t.Fatal(err)
	}
	frames[0].GasLimits.Execution = maxGas - intrinsic

	tests := []struct {
		name   string
		maxFee uint64
		blobs  int
		want   uint64
	}{
		// required = 100,000*10 gwei + 131,072*1 gwei, so 68,928 gwei of
		// the 1,200,000 gwei budget is left for the 200,000 gwei tip.
		{name: "blob, budget binds", maxFee: 12 * gwei * maxGas, blobs: 1, want: 10*gwei + 68_928*gwei/maxGas},
		{name: "blob, tip binds", maxFee: 20 * gwei * maxGas, blobs: 1, want: 12 * gwei},
		{name: "no blob, budget binds", maxFee: 11 * gwei * maxGas, want: 11 * gwei},
		{name: "no blob, tip binds", maxFee: 12 * gwei * maxGas, want: 12 * gwei},
	}
	for _, tt := range tests {
		tx := NewTx(&FrameTx{
			ChainID:             uint256.NewInt(1),
			Frames:              frames,
			Fees:                Fees{MaxFee: uint256.NewInt(tt.maxFee), MaxPriorityFeePerGas: uint256.NewInt(2 * gwei)},
			BlobVersionedHashes: make([]common.Hash, tt.blobs),
		})
		if tx.Gas() != maxGas {
			t.Fatalf("%s: max_gas %d, want %d", tt.name, tx.Gas(), maxGas)
		}
		var receipt Receipt
		receipt.DeriveFields(LatestSignerForChainID(big.NewInt(1)), DeriveReceiptContext{
			BaseFee:      big.NewInt(10 * gwei),
			BlobGasPrice: big.NewInt(gwei),
			Tx:           tx,
		})
		if have := receipt.EffectiveGasPrice.Uint64(); have != tt.want {
			t.Errorf("%s: receipt effective gas price %d, want %d", tt.name, have, tt.want)
		}
	}
}

// TestFrameTxHashVectors checks the signature and transaction hashes against
// assets/eip-8141/transaction-hash-vectors.json of ethereum/EIPs at commit
// 9d3f9505, including the already-elided projection (not a valid transaction).
func TestFrameTxHashVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/frame-tx-hash-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []struct {
		Name             string          `json:"name"`
		RawTransaction   hexutil.Bytes   `json:"rawTransaction"`
		SigHash          common.Hash     `json:"sigHash"`
		WideSigHash      hexutil.Bytes   `json:"wideSigHash"`
		TxHash           common.Hash     `json:"txHash"`
		PayloadHash      *common.Hash    `json:"payloadHash"`
		ValidTransaction *bool           `json:"validTransaction"`
		ResolvedClaims   []hexutil.Bytes `json:"resolvedClaims"`
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, v := range vectors {
		var tx Transaction
		if err := tx.UnmarshalBinary(v.RawTransaction); err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		valid := v.ValidTransaction == nil || *v.ValidTransaction
		if err := tx.FrameTxValidateStatic(); (err == nil) != valid {
			t.Errorf("%s: static validation %v, want valid %v", v.Name, err, valid)
		}
		if v.PayloadHash != nil && tx.PayloadHash() != *v.PayloadHash {
			t.Errorf("%s: payload hash %x, want %x", v.Name, tx.PayloadHash(), *v.PayloadHash)
		}
		if v.WideSigHash == nil {
			continue // This invalid payload defines no signing preimage.
		}
		for i, want := range v.ResolvedClaims {
			got, err := ResolveClaim(tx.Frames()[i].Data, tx.FrameSigHash40())
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s: resolved claim %d = %x (%v), want %x", v.Name, i, got, err, want)
			}
		}
		if got := tx.FrameSigHash40(); !bytes.Equal(got[:], v.WideSigHash) {
			t.Errorf("%s: 40-byte sig hash %x, want %x", v.Name, got, v.WideSigHash)
		}
		if got := LatestSignerForChainID(tx.ChainId()).Hash(&tx); got != v.SigHash {
			t.Errorf("%s: sig hash %x, want %x", v.Name, got, v.SigHash)
		}
		if got := tx.Hash(); got != v.TxHash {
			t.Errorf("%s: tx hash %x, want %x", v.Name, got, v.TxHash)
		}
	}
}

// TestFrameTxProofClaims checks the static validity of proof frame claims and
// which messages resolve to the signature hash.
func TestFrameTxProofClaims(t *testing.T) {
	claim := func(k, m int, key, msg byte) []byte {
		return append(append([]byte{byte(k), byte(m)}, bytes.Repeat([]byte{key}, k)...), bytes.Repeat([]byte{msg}, m)...)
	}
	verifier := common.Address{0x81, 0xa1}
	for _, test := range []struct {
		name  string
		data  []byte
		valid bool
	}{
		{"32/32", claim(32, 32, 1, 0), true},
		{"36/32 with proof", append(claim(36, 32, 1, 0), 1, 2, 3), true},
		{"64/64", claim(64, 64, 1, 1), true},
		{"empty", nil, false},
		{"lengths only", []byte{32, 32}, false},
		{"key of 31 bytes", claim(31, 32, 1, 0), false},
		{"key of 65 bytes", claim(65, 32, 1, 0), false},
		{"msg of 31 bytes", claim(32, 31, 1, 0), false},
		{"msg of 65 bytes", claim(32, 65, 1, 0), false},
		{"truncated msg", claim(32, 32, 1, 0)[:65], false},
		{"zero key", claim(32, 32, 0, 1), false},
	} {
		tx := testFrameTx(nil)
		tx.Frames = append([]Frame{{Mode: ModeProof, Target: &verifier, Value: new(uint256.Int), Data: test.data}}, tx.Frames...)
		if err := tx.ValidateStatic(); (err == nil) != test.valid {
			t.Errorf("%s: static validity error %v, want valid %v", test.name, err, test.valid)
		}
	}

	var sigHash [40]byte
	for i := range sigHash {
		sigHash[i] = byte(i + 1)
	}
	for _, test := range []struct {
		name string
		data []byte
		want []byte
	}{
		{"zero 32-byte msg", claim(32, 32, 1, 0), append(claim(32, 32, 1, 0)[:34], sigHash[:32]...)},
		{"zero 40-byte msg", append(claim(32, 40, 1, 0), 9), append(claim(32, 40, 1, 0)[:34], sigHash[:]...)},
		{"zero 33-byte msg", claim(32, 33, 1, 0), claim(32, 33, 1, 0)},
		{"zero 41-byte msg", claim(32, 41, 1, 0), claim(32, 41, 1, 0)},
		{"literal msg", append(claim(32, 32, 1, 2), 9), claim(32, 32, 1, 2)},
	} {
		got, err := ResolveClaim(test.data, sigHash)
		if err != nil || !bytes.Equal(got, test.want) {
			t.Errorf("%s: resolved %x (%v), want %x", test.name, got, err, test.want)
		}
	}
}

// TestFrameTxSetDecodedClearsHashCache checks that decoding a second frame
// transaction into a reused Transaction clears cached Hash/FrameSigHash40/PayloadHash.
func TestFrameTxSetDecodedClearsHashCache(t *testing.T) {
	txA := NewTx(testFrameTx(nil))
	ftxB := testFrameTx(nil)
	ftxB.Nonce = 99
	txB := NewTx(ftxB)

	rawA, err := txA.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	rawB, err := txB.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}

	var reused Transaction
	if err := reused.UnmarshalBinary(rawA); err != nil {
		t.Fatal(err)
	}
	if reused.Hash() != txA.Hash() || reused.PayloadHash() != txA.PayloadHash() || reused.FrameSigHash40() != txA.FrameSigHash40() {
		t.Fatal("initial decode hashes mismatch")
	}
	if err := reused.UnmarshalBinary(rawB); err != nil {
		t.Fatal(err)
	}
	if reused.Hash() != txB.Hash() || reused.PayloadHash() != txB.PayloadHash() || reused.FrameSigHash40() != txB.FrameSigHash40() {
		t.Fatalf("reused Transaction retained stale hash cache: got %x want %x", reused.Hash(), txB.Hash())
	}
}
