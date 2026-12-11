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
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
)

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
