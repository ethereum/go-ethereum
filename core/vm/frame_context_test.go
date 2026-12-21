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
	"bytes"
	"math"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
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

func TestFrameSelfdestruct(t *testing.T) {
	caller, parent, child := common.Address{1}, common.Address{2}, common.Address{3}
	for _, table := range []bool{false, true} {
		sdb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		evm := amsterdam8037EVM(sdb)
		evm.forceTableLoop = table
		evm.FrameContext = &FrameContext{Frames: []types.Frame{{Mode: types.ModeSender}}}
		sdb.SetCode(child, []byte{byte(SELFDESTRUCT)}, tracing.CodeChangeUnspecified)
		// No beneficiary on the stack and no gas to pay even the static charge.
		for _, gas := range []uint64{0, 5000} {
			ret, left, err := evm.Call(caller, child, nil, NewFrameGasBudget(gas, 0), new(uint256.Int))
			if err != ErrExecutionReverted || len(ret) != 0 || left.ExecutionGas != gas {
				t.Fatalf("table=%t, gas=%d: got %x, %v, %v", table, gas, ret, left, err)
			}
		}

		// The child reverts (CALL pushes zero) and refunds its entire
		// allowance, so the caller spends exactly as much as for a STOP.
		code := []byte{byte(PUSH0), byte(PUSH0), byte(PUSH0), byte(PUSH0), byte(PUSH0), byte(PUSH20)}
		code = append(code, child[:]...)
		code = append(code, byte(PUSH2), 0x10, 0, byte(CALL), byte(PUSH0), byte(MSTORE), byte(PUSH1), 32, byte(PUSH0), byte(RETURN))
		sdb.SetCode(parent, code, tracing.CodeChangeUnspecified)
		sdb.AddAddressToAccessList(child)
		var wantLeft uint64
		for i, op := range []OpCode{STOP, SELFDESTRUCT} {
			sdb.SetCode(child, []byte{byte(op)}, tracing.CodeChangeUnspecified)
			ret, left, err := evm.Call(caller, parent, nil, NewFrameGasBudget(50_000, 0), new(uint256.Int))
			if err != nil || len(ret) != 32 || new(uint256.Int).SetBytes(ret).Uint64() != uint64(1-i) {
				t.Fatalf("table=%t nested %v: got %x, %v", table, op, ret, err)
			}
			if i == 0 {
				wantLeft = left.ExecutionGas
			} else if left.ExecutionGas != wantLeft {
				t.Fatalf("nested SELFDESTRUCT left %d gas, STOP left %d", left.ExecutionGas, wantLeft)
			}
		}
		// Reusing the EVM outside a frame transaction restores ordinary stack checks.
		evm.FrameContext = nil
		if _, _, err := evm.Call(caller, child, nil, NewGasBudget(5000, 0), new(uint256.Int)); err == ErrExecutionReverted || err == nil {
			t.Fatalf("ordinary SELFDESTRUCT with empty stack: %v", err)
		}
	}
}

func TestFrameApproveStaticAndNonce(t *testing.T) {
	addr := common.Address{1}
	for _, mode := range []uint64{types.ModeVerify, types.ModeSender, types.ModeDefault} {
		sdb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		cfg := amsterdam8037Config()
		cfg.BogotaTime = new(uint64)
		evm := NewEVM(amsterdam8037EVM(sdb).Context, sdb, cfg, Config{})
		evm.FrameContext = &FrameContext{Sender: addr, Frames: []types.Frame{{Mode: mode, Flags: 3}}, MaxCost: new(uint256.Int)}
		sdb.SetCode(addr, []byte{byte(PUSH1), 3, byte(PUSH0), byte(PUSH0), byte(APPROVE)}, tracing.CodeChangeUnspecified)
		_, _, err := evm.StaticCall(addr, addr, nil, NewFrameGasBudget(5000, 0))
		if mode == types.ModeVerify {
			if err != nil || sdb.GetNonce(addr) != 1 || evm.FrameContext.Payer == nil {
				t.Fatalf("static VERIFY: %v", err)
			}
		} else if err != ErrWriteProtection || sdb.GetNonce(addr) != 0 || evm.FrameContext.SenderApproved {
			t.Fatalf("static mode %d: %v", mode, err)
		}
	}
	for _, scope := range []uint64{types.ApprovePayment, types.ApproveExecutionAndPayment} {
		sdb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		evm := amsterdam8037EVM(sdb)
		approved := scope == types.ApprovePayment
		evm.FrameContext = &FrameContext{Sender: addr, Frames: []types.Frame{{Flags: scope}}, SenderApproved: approved, MaxCost: uint256.NewInt(1)}
		sdb.SetNonce(addr, math.MaxUint64, tracing.NonceChangeUnspecified)
		sdb.AddBalance(addr, uint256.NewInt(3), tracing.BalanceChangeUnspecified)
		budget := NewFrameGasBudget(5000, 0)
		if err := evm.FrameApprove(&budget, scope); err != ErrNonceUintOverflow || evm.FrameContext.SenderApproved != approved || evm.FrameContext.Payer != nil || sdb.GetNonce(addr) != math.MaxUint64 || sdb.GetBalance(addr).Uint64() != 3 {
			t.Fatalf("max nonce scope %d: %v, approval effects must be atomic", scope, err)
		}
	}
}

// TestHasClaim checks that HASCLAIM compares the claim in memory, resolved as
// in a proof frame, with the transaction's resolved claims, and expands memory
// only for a length a claim can have.
func TestHasClaim(t *testing.T) {
	var (
		caller   = common.BytesToAddress([]byte("caller"))
		contract = common.BytesToAddress([]byte("contract"))
		signer   = common.BytesToAddress([]byte("signer"))
		sigHash  = [40]byte{1, 2, 3}
		claim    = types.Secp256k1Claim(signer, common.Hash(sigHash[:32]))
		verifier = common.LeftPadBytes(params.Secp256k1VerifierAddress[:], 32)
	)
	// Copy the input to memory, run HASCLAIM(verifier, offset, length) and
	// return its result and the memory size it leaves.
	code := func(verifier []byte, offset, length uint64) []byte {
		code := []byte{byte(CALLDATASIZE), byte(PUSH0), byte(PUSH0), byte(CALLDATACOPY)}
		code = append(code, byte(PUSH32))
		code = append(code, new(uint256.Int).SetUint64(length).PaddedBytes(32)...)
		code = append(code, byte(PUSH8))
		code = append(code, new(uint256.Int).SetUint64(offset).PaddedBytes(8)...)
		code = append(code, byte(PUSH32))
		code = append(code, verifier...)
		return append(code, byte(HASCLAIM), byte(MSIZE), byte(PUSH1), 32, byte(MSTORE), byte(PUSH0), byte(MSTORE), byte(PUSH1), 64, byte(PUSH0), byte(RETURN))
	}
	otherVerifier := common.LeftPadBytes([]byte{0x81, 0xa3}, 32)
	dirtyVerifier := append([]byte{1}, verifier[1:]...)
	changed := append(bytes.Clone(claim[:65]), claim[65]^1)
	for _, test := range []struct {
		name     string
		input    []byte
		code     []byte
		found    bool
		memBytes uint64
	}{
		{"match", claim, code(verifier, 0, 66), true, 96},
		{"zero msg", types.Secp256k1Claim(signer, common.Hash{}), code(verifier, 0, 66), true, 96},
		{"claim lengths disagree", append([]byte{32, 33}, claim[2:]...), code(verifier, 0, 66), false, 96},
		{"other verifier", claim, code(otherVerifier, 0, 66), false, 96},
		{"verifier upper bytes set", claim, code(dirtyVerifier, 0, 66), false, 96},
		{"other msg", changed, code(verifier, 0, 66), false, 96},
		{"length 65", nil, code(verifier, 0, 65), false, 0},
		{"length 131", nil, code(verifier, 0, 131), false, 0},
		{"miss expands memory", nil, code(verifier, 100, 66), false, 192},
	} {
		statedb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		statedb.SetCode(contract, test.code, tracing.CodeChangeUnspecified)
		cfg := amsterdam8037Config()
		cfg.BogotaTime = new(uint64)
		evm := NewEVM(amsterdam8037EVM(statedb).Context, statedb, cfg, Config{})
		evm.TxContext.FrameContext = &FrameContext{
			SigHash: sigHash,
			Frames:  []types.Frame{{Mode: types.ModeVerify}},
			Claims:  map[types.Claim]struct{}{{Verifier: params.Secp256k1VerifierAddress, Claim: string(claim)}: {}},
		}
		ret, _, err := evm.Call(caller, contract, test.input, NewGasBudget(100_000, 0), new(uint256.Int))
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		found := new(uint256.Int).SetBytes(ret[:32]).Uint64() == 1
		if memBytes := new(uint256.Int).SetBytes(ret[32:]).Uint64(); found != test.found || memBytes != test.memBytes {
			t.Errorf("%s: found %v with %d bytes of memory, want %v with %d", test.name, found, memBytes, test.found, test.memBytes)
		}
	}
}
