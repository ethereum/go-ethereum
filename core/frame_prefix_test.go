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

package core

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

func TestFramePrefixExecution(t *testing.T) {
	target := common.HexToAddress("0xcafe")
	alloc := senderAlloc(types.GenesisAlloc{
		target:                       {Code: program.New().Sstore(42, 42).Bytes(), Balance: big.NewInt(100)},
		params.FrameTxExpiryVerifier: {Code: params.FrameTxExpiryVerifierCode},
	})
	// A tip above the affordable price is capped. The expiry is inclusive.
	tx := frameTestTx(t, []types.Frame{
		{Mode: types.ModeVerify, Target: &params.FrameTxExpiryVerifier, GasLimits: types.Limits{Execution: 10_000}, Value: new(uint256.Int), Data: binary.BigEndian.AppendUint64(nil, 100)},
		frameTestVerify(),
		{Mode: types.ModeSender, Target: &target, GasLimits: types.Limits{Execution: 100_000, State: 200_000}, Value: uint256.NewInt(7)},
	}, 10, 20)
	slot := common.BigToHash(big.NewInt(42))
	sdb := mkState(alloc)
	evm := frameTestEVM(sdb, 5, 100)
	msg := frameTestMessage(t, evm, tx)
	if err := ApplyFramePrefix(evm, msg, 2); err != nil {
		t.Fatal(err)
	}
	if sdb.GetState(target, slot) != (common.Hash{}) || sdb.GetBalance(target).Uint64() != 100 {
		t.Fatal("prefix executed user operation")
	}
	want := new(uint256.Int).Sub(uint256.NewInt(1e18), msg.FrameMaxFee)
	if !sdb.GetBalance(senderAddr).Eq(want) || !sdb.GetBalance(evm.Context.Coinbase).IsZero() {
		t.Fatal("prefix did not escrow the entire budget without settlement")
	}
	sdb = mkState(alloc)
	evm = frameTestEVM(sdb, 5, 100)
	result, err := ApplyMessage(evm, frameTestMessage(t, evm, tx), nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.FrameReceipts[2].Status != frameStatusSuccess || sdb.GetState(target, slot) != slot || sdb.GetBalance(target).Uint64() != 107 {
		t.Fatal("full execution did not apply user operation")
	}
	if sdb.GetBalance(evm.Context.Coinbase).IsZero() {
		t.Fatal("full execution did not pay coinbase")
	}
}

// Exercise the two/three-slot boundary, including a transaction that installs
// a key, authenticates with it in the next frame, and then shortens it.
func TestFrameDefaultSetKey(t *testing.T) {
	verifier := common.HexToAddress("0xc0ffee")
	proof := func(k int, b byte) types.Frame {
		data := append([]byte{byte(k), 40}, bytes.Repeat([]byte{b}, k)...)
		return types.Frame{Mode: types.ModeProof, Target: &verifier, Value: new(uint256.Int),
			GasLimits: types.Limits{Execution: params.ColdAccountAccessAmsterdam}, Data: append(data, make([]byte, 40)...)}
	}
	setKey := func(k int, b byte) types.Frame {
		data := append([]byte{params.FrameTxSetKeySelector}, verifier[:]...)
		return types.Frame{Mode: types.ModeSender, Value: new(uint256.Int), GasLimits: types.Limits{Execution: 100_000, State: 400_000},
			Data: append(data, bytes.Repeat([]byte{b}, k)...)}
	}
	for _, rollback := range []bool{false, true} {
		install, rotate := setKey(44, 0xaa), setKey(43, 0xbb)
		if rollback {
			install.Flags = types.AtomicBatchFlag
			rotate.Data[21] ^= 1 // New key was not proved.
		}
		frames := []types.Frame{proof(44, 0xaa), proof(43, 0xbb), frameTestVerify(), install, rotate}
		sdb := mkState(senderAlloc(types.GenesisAlloc{verifier: {Code: []byte{byte(vm.STOP)}}}))
		evm := frameTestEVM(sdb, 0, 0)
		tx := frameTestTx(t, frames, 1, 0)
		result, err := ApplyMessage(evm, frameTestMessage(t, evm, tx), nil)
		if err != nil {
			t.Fatal(err)
		}
		a, b := result.FrameReceipts[4], result.FrameReceipts[5]
		if a.Status != frameStatusSuccess {
			t.Fatalf("set-key install failed: %+v", a)
		}
		slot := params.DefaultAccountKeySlot
		if rollback {
			if b.Status != frameStatusFailed || a.StateGasUsed != 0 || len(sdb.GetCode(senderAddr)) != 0 || sdb.GetState(senderAddr, slot) != (common.Hash{}) {
				t.Fatalf("failed key rotation did not unroll installation: %+v %+v", a, b)
			}
			continue
		}
		if b.Status != frameStatusSuccess || a.StateGasUsed != (params.AuthorizationCreationSize+3*params.StorageCreationSize)*params.CostPerStateByte || b.StateGasUsed != 0 || !bytes.Equal(sdb.GetCode(senderAddr), types.AddressToEIP7851Delegation(params.DefaultAccountAddress)) {
			t.Fatalf("key rotation receipts: %+v %+v, code %x", a, b, sdb.GetCode(senderAddr))
		}
		// The 44th byte of the old key occupied the third slot. A 43-byte
		// replacement must leave that slot untouched, including its state charge.
		encoded := append(bytes.Clone(verifier[:]), byte(43))
		encoded = append(encoded, bytes.Repeat([]byte{0xbb}, 43)...)
		for i, want := range []common.Hash{common.Hash(encoded[:32]), common.Hash(encoded[32:]), {0xaa}} {
			slot[31] = byte(i)
			if got := sdb.GetState(senderAddr, slot); got != want {
				t.Errorf("key word %d: %x, want %x", i, got, want)
			}
		}
		// Every slot was warm after installation. Reads include all three
		// old words; the two dirty updates have only their warm access cost.
		if want := params.WarmAccountAccessAmsterdam + 5*params.WarmStorageAccessAmsterdam; b.GasUsed != want {
			t.Errorf("rotate gas %d, want %d", b.GasUsed, want)
		}
	}
}

func TestFrameDefaultVouchCharges(t *testing.T) {
	data := make([]byte, params.FrameTxVouchDataLength)
	data[0] = params.FrameTxVouchSelector
	for _, tc := range []struct {
		data           []byte
		limit, wantGas uint64
	}{
		// Invalid length reverts without a VOUCH charge. A valid operation
		// one gas short halts exceptionally before accessing vouch storage.
		{data[:len(data)-1], 1_000, params.WarmAccountAccessAmsterdam},
		{data, params.WarmAccountAccessAmsterdam + params.VouchGas - 1, params.WarmAccountAccessAmsterdam + params.VouchGas - 1},
	} {
		frame := types.Frame{Mode: types.ModeSender, Data: tc.data, GasLimits: types.Limits{Execution: tc.limit}}
		tx := frameTestTx(t, []types.Frame{frameTestVerify(), frame}, 1, 0)
		evm := frameTestEVM(mkState(senderAlloc(nil)), 0, 0)
		result, err := ApplyMessage(evm, frameTestMessage(t, evm, tx), nil)
		if err != nil {
			t.Fatal(err)
		}
		r := result.FrameReceipts[2]
		if r.Status != frameStatusFailed || r.StateGasUsed != 0 || r.GasUsed != tc.wantGas {
			t.Fatalf("vouch len=%d, limit=%d: receipt %+v", len(tc.data), tc.limit, r)
		}
	}
}

func TestFrameDefaultKeyIndicator(t *testing.T) {
	// Identical storage authenticates only the ECDSA-disabled indicator.
	// A 7702 indicator follows its delegate and executes empty code.
	key := common.BytesToHash(senderAddr[:])
	var words [64]byte
	copy(words[:], params.Secp256k1VerifierAddress[:])
	words[20] = 32
	copy(words[21:], key[:])
	storage := map[common.Hash]common.Hash{
		defaultKeySlot(0): common.Hash(words[:32]), defaultKeySlot(1): common.Hash(words[32:]),
	}
	const verifyGas = params.WarmAccountAccessAmsterdam + 2*params.ColdStorageAccessAmsterdam
	for _, tc := range []struct {
		code []byte
		gas  uint64
		ok   bool
	}{
		{types.AddressToEIP7851Delegation(params.DefaultAccountAddress), verifyGas, true},
		{types.AddressToEIP7851Delegation(params.DefaultAccountAddress), verifyGas - 1, false},
		{types.AddressToEIP7702Delegation(params.DefaultAccountAddress), verifyGas, false},
	} {
		sdb := mkState(types.GenesisAlloc{senderAddr: {Code: tc.code, Storage: storage, Balance: big.NewInt(1e18)}})
		evm := frameTestEVM(sdb, 0, 0)
		verify := frameTestVerify()
		verify.GasLimits.Execution = tc.gas
		tx := frameTestTx(t, []types.Frame{verify}, 1, 0)
		result, err := ApplyMessage(evm, frameTestMessage(t, evm, tx), nil)
		if !tc.ok {
			if !errors.Is(err, ErrFrameTxInvalidExecution) {
				t.Fatalf("code %x, gas %d: %v", tc.code, tc.gas, err)
			}
		} else if err != nil || result.FrameReceipts[1].GasUsed != verifyGas {
			t.Fatalf("code %x, gas %d: %v, %v", tc.code, tc.gas, result, err)
		}
	}
}

func TestFramePrefixFeeChecks(t *testing.T) {
	// Simulation accepts a transaction below the current base fee.
	tx := frameTestTx(t, []types.Frame{frameTestVerify()}, 4, 2)
	evm := frameTestEVM(mkState(senderAlloc(nil)), 5, 0)
	if err := ApplyFramePrefix(evm, frameTestMessage(t, evm, tx), 1); err != nil {
		t.Fatal(err)
	}
	evm = frameTestEVM(mkState(senderAlloc(nil)), 5, 0)
	if _, err := ApplyMessage(evm, frameTestMessage(t, evm, tx), nil); !errors.Is(err, ErrFeeCapTooLow) {
		t.Fatalf("full execution: %v, want fee cap too low", err)
	}
}

func TestFramePrefixFailure(t *testing.T) {
	// The nested call approves both scopes but the enclosing VERIFY reverts.
	code := program.New().Op(vm.CALLDATASIZE).Push(byte(0)).Op(vm.JUMPI)
	code.StaticCall(uint256.NewInt(20_000), senderAddr.Bytes(), 0, 1, 0, 0).
		Op(vm.POP).Push(0).Push(0).Op(vm.REVERT)
	code.Bytes()[2] = byte(len(code.Bytes()))
	code.Op(vm.JUMPDEST).Push(3).Push(0).Push(0).Op(vm.APPROVE)
	tx := frameTestTx(t, []types.Frame{frameTestVerify()}, 10, 2)
	for _, tc := range []struct {
		name    string
		code    []byte
		balance uint64
	}{
		{"reverted approval", code.Bytes(), 1e18},
		{"no payment approval", program.New().Op(vm.STOP).Bytes(), 1e18},
		{"execution approval only", program.New().Push(types.ApproveExecution).Push(0).Push(0).Op(vm.APPROVE).Bytes(), 1e18},
		{"payer below the fee budget", nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sdb := mkState(types.GenesisAlloc{senderAddr: {Balance: new(big.Int).SetUint64(tc.balance), Code: tc.code}})
			evm := frameTestEVM(sdb, 5, 0)
			if err := ApplyFramePrefix(evm, frameTestMessage(t, evm, tx), 1); !errors.Is(err, ErrFrameTxInvalidExecution) {
				t.Fatalf("got %v, want invalid execution", err)
			}
			if sdb.GetNonce(senderAddr) != 0 || sdb.GetBalance(senderAddr).Uint64() != tc.balance {
				t.Fatal("payment approval survived in state")
			}
		})
	}
}

func TestFramePrefixFailedDeploy(t *testing.T) {
	factory := common.HexToAddress("0xfac7")
	for _, tc := range []struct {
		name string
		code []byte
	}{
		{"revert", program.New().Push(0).Push(0).Op(vm.REVERT).Bytes()},
		{"exceptional halt", program.New().Op(vm.INVALID).Bytes()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alloc := senderAlloc(types.GenesisAlloc{factory: {Code: tc.code}})
			tx := frameTestTx(t, []types.Frame{
				{Mode: types.ModeDefault, Target: &factory, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int)},
				frameTestVerify(),
			}, 10, 2)
			evm := frameTestEVM(mkState(alloc), 5, 0)
			if err := ApplyFramePrefix(evm, frameTestMessage(t, evm, tx), 2); !errors.Is(err, ErrFrameTxInvalidExecution) {
				t.Fatalf("deploy prefix: got %v, want invalid execution", err)
			}
			// Block execution retains its non-fatal DEFAULT-frame semantics.
			evm = frameTestEVM(mkState(alloc), 5, 0)
			full, err := ApplyMessage(evm, frameTestMessage(t, evm, tx), nil)
			if err != nil {
				t.Fatal(err)
			}
			if full.FrameReceipts[1].Status != frameStatusFailed || full.FrameReceipts[2].Status != frameStatusSuccess || full.FramePayer == nil || *full.FramePayer != senderAddr {
				t.Fatalf("unexpected full execution: %+v", full)
			}
		})
	}
}

func TestFramePrefixBound(t *testing.T) {
	payer := common.HexToAddress("0x9876")
	// VERIFY approves execution only, a legal subset of flags 0x3. The later
	// SENDER would write storage and approve payment if the bound were ignored.
	verifyCode := program.New().Push(types.ApproveExecution).Push(0).Push(0).Op(vm.APPROVE).Bytes()
	payerCode := program.New().Sstore(42, 42).Push(types.ApprovePayment).Push(0).Push(0).Op(vm.APPROVE).Bytes()
	alloc := senderAlloc(types.GenesisAlloc{
		senderAddr: {Balance: big.NewInt(1e18), Code: verifyCode},
		payer:      {Balance: big.NewInt(1e18), Code: payerCode},
	})
	tx := frameTestTx(t, []types.Frame{frameTestVerify(), {Mode: types.ModeSender, Flags: types.ApprovePayment, Target: &payer, GasLimits: types.Limits{Execution: 100_000, State: 200_000}, Value: new(uint256.Int)}}, 10, 2)
	sdb := mkState(alloc)
	evm := frameTestEVM(sdb, 5, 0)
	if err := ApplyFramePrefix(evm, frameTestMessage(t, evm, tx), 1); !errors.Is(err, ErrFrameTxInvalidExecution) {
		t.Fatalf("got %v, want invalid execution", err)
	}
	slot := common.BigToHash(big.NewInt(42))
	if sdb.GetState(payer, slot) != (common.Hash{}) || sdb.GetBalance(payer).Uint64() != 1e18 {
		t.Fatal("prefix executed later payer frame")
	}
	// Prove the skipped frame really would have chosen a payer.
	sdb = mkState(alloc)
	evm = frameTestEVM(sdb, 5, 0)
	result, err := ApplyMessage(evm, frameTestMessage(t, evm, tx), nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.FramePayer == nil || *result.FramePayer != payer || sdb.GetState(payer, slot) != slot {
		t.Fatal("full execution did not execute later payer frame")
	}
}

func TestFramePrefixIntrospection(t *testing.T) {
	later := types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int)}
	tx := frameTestTx(t, []types.Frame{frameTestVerify(), later}, 10, 2)
	sdb := mkState(senderAlloc(nil))
	evm := frameTestEVM(sdb, 5, 0)
	msg := frameTestMessage(t, evm, tx)
	checks := []struct {
		selector uint64
		want     *uint256.Int
	}{
		{3, msg.GasTipCap}, {4, msg.FrameMaxFee},
		{9, uint256.NewInt(3)}, {11, new(uint256.Int)},
	}
	// Approve only if all transaction introspections observe the complete
	// original transaction, not a truncated or fee-rewritten simulation,
	// and the sender's claim is proved.
	code := program.New().Push(1)
	for _, check := range checks {
		code.Push(check.selector).Op(vm.TXPARAM).Push(check.want).Op(vm.EQ, vm.AND)
	}
	claim := types.Secp256k1Claim(senderAddr, common.Hash{}) // the signature hash
	code.Mstore(claim, 0).Push(len(claim)).Push(0).Push(params.Secp256k1VerifierAddress.Bytes()).Op(vm.HASCLAIM, vm.AND)
	code.Push(3).Op(vm.MUL).Push(0).Push(0).Op(vm.APPROVE)
	sdb.SetCode(senderAddr, code.Bytes(), tracing.CodeChangeUnspecified)
	if err := ApplyFramePrefix(evm, msg, 1); err != nil {
		t.Fatalf("introspection approval: %v", err)
	}
}
