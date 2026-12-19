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
	"errors"
	"math/big"
	"runtime"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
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
// rejected while decoding, before the list is decoded: a 10 MiB payload that
// is nothing but nonce keys must not allocate in proportion to it.
func TestFrameTxNonceKeysDecode(t *testing.T) {
	// 33 bytes per key, 320k keys: a payload past 10 MiB.
	keys := make(FrameNonceKeys, 320_000)
	for i := range keys {
		keys[i] = new(uint256.Int).Lsh(uint256.NewInt(1), 255)
	}
	payload, err := NewTx(testFrameTx(keys)).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) < 10<<20 {
		t.Fatalf("payload is %d bytes, want over 10 MiB", len(payload))
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err = new(Transaction).UnmarshalBinary(payload)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrFrameTxInvalidFormat) || !strings.Contains(err.Error(), errNonceKeysNotEmpty.Error()) {
		t.Fatalf("error %v, want %v: %v", err, ErrFrameTxInvalidFormat, errNonceKeysNotEmpty)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 64<<10 {
		t.Fatalf("decoding allocated %d bytes, want well under the %d byte payload", allocated, len(payload))
	}
	// The empty list still decodes.
	payload, _ = NewTx(testFrameTx(nil)).MarshalBinary()
	if err := new(Transaction).UnmarshalBinary(payload); err != nil {
		t.Fatalf("empty nonce keys: %v", err)
	}
	// A list that is not a list is a format error of its own.
	if err := rlp.DecodeBytes([]byte{0x01}, new(FrameNonceKeys)); err == nil {
		t.Fatal("non-list nonce keys decoded")
	}
}

// TestFrameTxFloorGas checks the calldata floor against frames encoded
// independently: the base cost and every byte of every frame as encoded in
// the payload, at the floor cost per byte, with no per-frame or value cost.
func TestFrameTxFloorGas(t *testing.T) {
	target := common.BytesToAddress([]byte("target"))
	frames := []Frame{
		{Mode: ModeProof, Value: new(uint256.Int), GasLimits: Limits{Execution: 5000}, Data: make([]byte, 64+100)},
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
	want := params.FrameTxIntrinsicGas + params.FrameTxFloorGasPerByte*contentBytes
	have, err := FrameTxFloorGas(frames)
	if err != nil {
		t.Fatal(err)
	}
	if have != want {
		t.Fatalf("floor %d, want %d (%d content bytes)", have, want, contentBytes)
	}
	// Computing the floor materializes no encoding: the one allocation is
	// the handle of the pooled encoder buffer.
	if allocs := testing.AllocsPerRun(100, func() { FrameTxFloorGas(frames) }); allocs > 1 {
		t.Fatalf("floor computation allocates %v times, want at most 1", allocs)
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

func shakeTestTx() *FrameTx {
	verifier, target := common.Address{0x81, 0xa1}, common.Address{0xbb}
	return &FrameTx{
		ChainID: uint256.NewInt(1),
		Nonce:   7,
		Sender:  common.Address{0xaa},
		Frames: []Frame{
			{Mode: ModeProof, Target: &verifier, GasLimits: Limits{Execution: 3100}, Value: new(uint256.Int), Data: append(bytes.Repeat([]byte{0x11}, 64), 1, 2, 3)},
			{Mode: ModeSender, Target: &target, GasLimits: Limits{Execution: 21000}, Value: uint256.NewInt(5), Data: []byte{0xff}},
		},
		Fees: Fees{MaxFee: uint256.NewInt(1e9), MaxPriorityFeePerGas: uint256.NewInt(2)},
	}
}

// TestFrameTxSigHashShake checks the signature hash against SHAKE256 of its
// preimage computed independently, with Python's hashlib.shake_256: the
// 32-byte hash is the first 32 bytes of the 40-byte one.
func TestFrameTxSigHashShake(t *testing.T) {
	tx := shakeTestTx()
	want := common.FromHex("0x51164073791fd02cf9faa532acf1817249dab033cd0e456df046466b641fed45e6215ce77989b6ec")
	got := tx.sigHash40(nil)
	if !bytes.Equal(got[:], want) {
		t.Fatalf("40-byte sig hash %x, want %x", got, want)
	}
	if h := tx.sigHash(nil); !bytes.Equal(h[:], want[:32]) {
		t.Fatalf("sig hash %x, want %x", h, want[:32])
	}
}
