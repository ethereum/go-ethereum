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
	"errors"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"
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

// TestFrameTxNonceKeysDecode checks that the reserved nonce key list decodes
// but makes the transaction statically invalid while it must be empty.
func TestFrameTxNonceKeysDecode(t *testing.T) {
	keys := FrameNonceKeys{uint256.NewInt(1)}
	payload, err := NewTx(testFrameTx(keys)).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	var tx Transaction
	if err := tx.UnmarshalBinary(payload); err != nil {
		t.Fatal(err)
	}
	if err := tx.FrameTxValidateStatic(); !errors.Is(err, ErrFrameTxInvalidFormat) || !strings.Contains(err.Error(), errNonceKeysNotEmpty.Error()) {
		t.Fatalf("error %v, want %v: %v", err, ErrFrameTxInvalidFormat, errNonceKeysNotEmpty)
	}
}

// TestFrameTxFloorGas checks the calldata floor against the SSZ encoding: the
// base cost and every byte of the frame list and the proof list, at the floor
// cost per byte, with no per-frame or value cost.
func TestFrameTxFloorGas(t *testing.T) {
	target := common.BytesToAddress([]byte("target"))
	frames := []Frame{
		{Mode: ModeProof, Target: &target, Value: new(uint256.Int), GasLimits: Limits{Execution: 5000}, Data: make([]byte, 64+100)},
		{Mode: ModeVerify, Flags: 1, Value: new(uint256.Int), GasLimits: Limits{Execution: 21000, State: 1000}},
		{Mode: ModeSender, Target: &target, Value: new(uint256.Int).Lsh(uint256.NewInt(1), 70), GasLimits: Limits{Execution: 1 << 32}, Data: []byte{0xff, 0, 0xff}},
		{Mode: ModeDefault, Target: &target, Value: new(uint256.Int), Data: []byte{0x01}},
	}
	tx := testFrameTx(nil)
	tx.Frames = frames
	stx, err := tx.toSSZ()
	if err != nil {
		t.Fatal(err)
	}
	// Without nonce keys and blobs, the encoding is the two offsets of the
	// transaction, the payload's selector and fixed part, the frame list and
	// the proof list.
	contentBytes := uint64(len(stx.Encode()) - 8 - 1 - 136)
	want := params.FrameTxIntrinsicGas + params.FrameTxFloorGasPerByte*contentBytes
	have, err := FrameTxFloorGas(frames)
	if err != nil {
		t.Fatal(err)
	}
	if have != want {
		t.Fatalf("floor %d, want %d (%d content bytes)", have, want, contentBytes)
	}
	// Computing the floor materializes no encoding.
	if allocs := testing.AllocsPerRun(100, func() { FrameTxFloorGas(frames) }); allocs > 0 {
		t.Fatalf("floor computation allocates %v times, want none", allocs)
	}
}
