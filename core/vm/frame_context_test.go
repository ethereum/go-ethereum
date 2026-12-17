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

package vm

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
)

func frameChargeKey(i int) FrameChargeKey {
	return FrameChargeKey{Address: common.BytesToAddress([]byte("owned")), Slot: common.BigToHash(big.NewInt(int64(i)))}
}

// TestFrameContextRestore checks approval rollback, charge owners recorded
// and cleared, and the receipt edits of cross-frame refills.
func TestFrameContextRestore(t *testing.T) {
	payer := common.BytesToAddress([]byte("payer"))
	fc := &FrameContext{
		CurrentFrame: 2,
		Receipts:     []types.FrameReceipt{{StateGasUsed: 1000}, {StateGasUsed: 2000}},
		ChargeOwners: map[FrameChargeKey]int{frameChargeKey(0): 0, frameChargeKey(1): 1},
	}
	beforeApproval := fc.Snapshot()
	// Changes before the inner snapshot stay.
	fc.SenderApproved = true
	if got := fc.CreditStateRefund(frameChargeKey(0), 300); got != 0 {
		t.Fatalf("refund of another frame's charge refilled %d, want 0", got)
	}
	snapshot := fc.Snapshot()

	fc.Payer = &payer
	fc.SetChargeOwner(frameChargeKey(2))
	fc.SetChargeOwner(frameChargeKey(0)) // the slot's charge is outstanding again
	if got := fc.CreditStateRefund(frameChargeKey(1), 500); got != 0 {
		t.Fatalf("refund of another frame's charge refilled %d, want 0", got)
	}
	if got := fc.CreditStateRefund(frameChargeKey(2), 100); got != 100 {
		t.Fatalf("refund of the executing frame's charge refilled %d, want 100", got)
	}
	fc.Receipts = append(fc.Receipts, types.FrameReceipt{StateGasUsed: 3000})

	fc.RestoreSnapshot(snapshot)

	if !fc.SenderApproved || fc.Payer != nil {
		t.Errorf("approval (%v, %v), want (true, nil)", fc.SenderApproved, fc.Payer)
	}
	if len(fc.Receipts) != 2 || fc.Receipts[0].StateGasUsed != 700 || fc.Receipts[1].StateGasUsed != 2000 {
		t.Errorf("receipts %+v, want [700 2000]", fc.Receipts)
	}
	if len(fc.ChargeOwners) != 1 || fc.ChargeOwners[frameChargeKey(1)] != 1 {
		t.Errorf("charge owners %v, want slot 1 owned by frame 1 only", fc.ChargeOwners)
	}
	if len(fc.journal) != snapshot.journal {
		t.Errorf("journal has %d entries, want %d", len(fc.journal), snapshot.journal)
	}
	fc.RestoreSnapshot(beforeApproval)
	if fc.SenderApproved || fc.Payer != nil || fc.Receipts[0].StateGasUsed != 1000 {
		t.Fatal("approval or refund survived the outer rollback")
	}
}

// TestFrameContextSnapshotAllocs checks that taking and restoring a snapshot
// allocates nothing, however many charge owners the context records: every
// CALL takes one, so a frame looping thousands of calls after creating
// thousands of slots must not copy the ownership map each time.
func TestFrameContextSnapshotAllocs(t *testing.T) {
	fc := &FrameContext{ChargeOwners: make(map[FrameChargeKey]int), Receipts: make([]types.FrameReceipt, 8)}
	for i := range 4096 {
		fc.SetChargeOwner(frameChargeKey(i))
	}
	if allocs := testing.AllocsPerRun(1000, func() {
		fc.RestoreSnapshot(fc.Snapshot())
	}); allocs != 0 {
		t.Fatalf("snapshot and restore allocate %v times, want 0", allocs)
	}
}

// TestFrameContextCallAllocs checks that the allocations of a STATICCALL within
// a frame transaction do not grow with the charge owners the context records.
func TestFrameContextCallAllocs(t *testing.T) {
	var (
		caller = common.BytesToAddress([]byte("caller"))
		target = common.BytesToAddress([]byte("target"))
	)
	statedb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	statedb.CreateAccount(target)
	evm := amsterdam8037EVM(statedb)
	measure := func(owners int) float64 {
		fc := &FrameContext{Frames: []types.Frame{{Mode: types.ModeSender}}, ChargeOwners: make(map[FrameChargeKey]int)}
		for i := range owners {
			fc.SetChargeOwner(frameChargeKey(i))
		}
		evm.TxContext.FrameContext = fc
		return testing.AllocsPerRun(100, func() {
			if _, _, err := evm.StaticCall(caller, target, nil, NewFrameGasBudget(100_000, 0)); err != nil {
				t.Fatal(err)
			}
		})
	}
	if none, many := measure(0), measure(4096); many > none {
		t.Fatalf("a call allocates %v times with 4096 charge owners, %v with none", many, none)
	}
}
