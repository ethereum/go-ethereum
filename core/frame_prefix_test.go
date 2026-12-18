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
	"encoding/binary"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

func prefixTestEVM(sdb *state.StateDB, baseFee int64, timestamp uint64) *vm.EVM {
	config := *cfg8037
	config.BogotaTime = new(uint64)
	ctx := amsterdamCoreEVM(sdb).Context
	ctx.BaseFee, ctx.Time = big.NewInt(baseFee), timestamp
	ctx.Coinbase = common.HexToAddress("0xc01b")
	return vm.NewEVM(ctx, sdb, &config, vm.Config{})
}

// prefixTestTx prepends the sender's signature proof. The signature hash
// commits to the proof length, so allocate the full frame before signing.
func prefixTestTx(t *testing.T, frames []types.Frame, feeCap, tip uint64) *types.Transaction {
	t.Helper()
	data := make([]byte, params.FrameTxClaimLength+65)
	copy(data[common.HashLength-common.AddressLength:], senderAddr[:])
	proof := types.Frame{
		Mode: types.ModeProof, Target: &params.Secp256k1VerifierAddress,
		GasLimits: types.Limits{Execution: params.WarmAccountAccessAmsterdam + params.Secp256k1VerifierGas},
		Value:     new(uint256.Int), Data: data,
	}
	ftx := &types.FrameTx{
		ChainID: uint256.MustFromBig(cfg8037.ChainID), Sender: senderAddr,
		Frames: append([]types.Frame{proof}, frames...),
	}
	maxGas, err := types.FrameTxMaxGas(ftx.Frames, ftx.Sender)
	if err != nil {
		t.Fatal(err)
	}
	ftx.Fees = types.Fees{MaxFee: new(uint256.Int).Mul(uint256.NewInt(feeCap), uint256.NewInt(maxGas)), MaxPriorityFeePerGas: uint256.NewInt(tip)}
	signer := types.NewBogotaSigner(cfg8037.ChainID)
	hash := signer.Hash(types.NewTx(ftx))
	sig, err := crypto.Sign(hash[:], senderKey)
	if err != nil {
		t.Fatal(err)
	}
	data[params.FrameTxClaimLength] = sig[64]
	copy(data[params.FrameTxClaimLength+1:], sig[:64])
	return types.NewTx(ftx)
}

func prefixTestMessage(t *testing.T, evm *vm.EVM, tx *types.Transaction) *Message {
	t.Helper()
	msg, err := TransactionToMessage(tx, types.NewBogotaSigner(cfg8037.ChainID), evm.Context.BaseFee)
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

func prefixVerifyFrame() types.Frame {
	return types.Frame{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)}
}

func TestFramePrefixExecution(t *testing.T) {
	target := common.HexToAddress("0xcafe")
	alloc := senderAlloc(types.GenesisAlloc{
		target:                       {Code: program.New().Sstore(42, 42).Bytes(), Balance: big.NewInt(100)},
		params.FrameTxExpiryVerifier: {Code: params.FrameTxExpiryVerifierCode},
	})
	// A tip above the affordable price is capped. The state budget is
	// not bounded by MaxTxTotalGas. The expiry is inclusive.
	tx := prefixTestTx(t, []types.Frame{
		{Mode: types.ModeVerify, Target: &params.FrameTxExpiryVerifier, GasLimits: types.Limits{Execution: 10_000}, Value: new(uint256.Int), Data: binary.BigEndian.AppendUint64(nil, 100)},
		prefixVerifyFrame(),
		{Mode: types.ModeSender, Target: &target, GasLimits: types.Limits{Execution: 100_000, State: params.MaxTxTotalGas + 1}, Value: uint256.NewInt(7)},
	}, 10, 20)
	slot := common.BigToHash(big.NewInt(42))
	sdb := mkState(alloc)
	evm := prefixTestEVM(sdb, 5, 100)
	msg := prefixTestMessage(t, evm, tx)
	prefix, err := ApplyFramePrefix(evm, msg, nil, 2)
	if err != nil || prefix.Payer != senderAddr || prefix.PayerFrame != 2 {
		t.Fatalf("wrong prefix: %+v, err %v", prefix, err)
	}
	if sdb.GetState(target, slot) != (common.Hash{}) || sdb.GetBalance(target).Uint64() != 100 {
		t.Fatal("prefix executed user operation")
	}
	want := new(uint256.Int).Sub(uint256.NewInt(1e18), msg.FrameMaxFee)
	if !sdb.GetBalance(senderAddr).Eq(want) || !sdb.GetBalance(evm.Context.Coinbase).IsZero() {
		t.Fatal("prefix did not escrow the entire budget without settlement")
	}
	sdb = mkState(alloc)
	evm = prefixTestEVM(sdb, 5, 100)
	result, err := ApplyMessage(evm, prefixTestMessage(t, evm, tx), nil)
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

func TestFramePrefixFeeChecks(t *testing.T) {
	// Simulation accepts a transaction below the current base fee.
	tx := prefixTestTx(t, []types.Frame{prefixVerifyFrame()}, 4, 2)
	evm := prefixTestEVM(mkState(senderAlloc(nil)), 5, 0)
	if _, err := ApplyFramePrefix(evm, prefixTestMessage(t, evm, tx), nil, 1); err != nil {
		t.Fatal(err)
	}
	evm = prefixTestEVM(mkState(senderAlloc(nil)), 5, 0)
	if _, err := ApplyMessage(evm, prefixTestMessage(t, evm, tx), nil); !errors.Is(err, ErrFeeCapTooLow) {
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
	tx := prefixTestTx(t, []types.Frame{prefixVerifyFrame()}, 10, 2)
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
			evm := prefixTestEVM(sdb, 5, 0)
			result, err := ApplyFramePrefix(evm, prefixTestMessage(t, evm, tx), nil, 1)
			if result != nil || !errors.Is(err, ErrFrameTxInvalidExecution) {
				t.Fatalf("result=%+v err=%v, want invalid execution", result, err)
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
			tx := prefixTestTx(t, []types.Frame{
				{Mode: types.ModeDefault, Target: &factory, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int)},
				prefixVerifyFrame(),
			}, 10, 2)
			evm := prefixTestEVM(mkState(alloc), 5, 0)
			result, err := ApplyFramePrefix(evm, prefixTestMessage(t, evm, tx), nil, 2)
			if result != nil || !errors.Is(err, ErrFrameTxInvalidExecution) {
				t.Fatalf("failed deploy prefix: result=%+v err=%v", result, err)
			}
			// Block execution retains its non-fatal DEFAULT-frame semantics.
			evm = prefixTestEVM(mkState(alloc), 5, 0)
			full, err := ApplyMessage(evm, prefixTestMessage(t, evm, tx), nil)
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
	tx := prefixTestTx(t, []types.Frame{prefixVerifyFrame(), {Mode: types.ModeSender, Flags: types.ApprovePayment, Target: &payer, GasLimits: types.Limits{Execution: 100_000, State: 200_000}, Value: new(uint256.Int)}}, 10, 2)
	sdb := mkState(alloc)
	evm := prefixTestEVM(sdb, 5, 0)
	if _, err := ApplyFramePrefix(evm, prefixTestMessage(t, evm, tx), nil, 1); !errors.Is(err, ErrFrameTxInvalidExecution) {
		t.Fatalf("got %v, want invalid execution", err)
	}
	slot := common.BigToHash(big.NewInt(42))
	if sdb.GetState(payer, slot) != (common.Hash{}) || sdb.GetBalance(payer).Uint64() != 1e18 {
		t.Fatal("prefix executed later payer frame")
	}
	// Prove the skipped frame really would have chosen a payer.
	sdb = mkState(alloc)
	evm = prefixTestEVM(sdb, 5, 0)
	result, err := ApplyMessage(evm, prefixTestMessage(t, evm, tx), nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.FramePayer == nil || *result.FramePayer != payer || sdb.GetState(payer, slot) != slot {
		t.Fatal("full execution did not execute later payer frame")
	}
}

func TestFramePrefixIntrospection(t *testing.T) {
	later := types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int)}
	tx := prefixTestTx(t, []types.Frame{prefixVerifyFrame(), later}, 10, 2)
	sdb := mkState(senderAlloc(nil))
	evm := prefixTestEVM(sdb, 5, 0)
	msg := prefixTestMessage(t, evm, tx)
	checks := []struct {
		selector uint64
		want     *uint256.Int
	}{
		{3, msg.GasTipCap}, {4, msg.FrameMaxFee},
		{8, new(uint256.Int).SetBytes(msg.FrameSigHash[:])},
		{9, uint256.NewInt(3)}, {11, new(uint256.Int)},
	}
	// Approve only if all transaction introspections observe the complete
	// original transaction, not a truncated or fee-rewritten simulation,
	// and the sender's claim is proved.
	code := program.New().Push(1)
	for _, check := range checks {
		code.Push(check.selector).Op(vm.TXPARAM).Push(check.want).Op(vm.EQ, vm.AND)
	}
	code.Push(8).Op(vm.TXPARAM).Push(senderAddr.Bytes()).Push(params.Secp256k1VerifierAddress.Bytes()).Op(vm.HASCLAIM, vm.AND)
	code.Push(3).Op(vm.MUL).Push(0).Push(0).Op(vm.APPROVE)
	sdb.SetCode(senderAddr, code.Bytes(), tracing.CodeChangeUnspecified)
	result, err := ApplyFramePrefix(evm, msg, nil, 1)
	if err != nil || result.Payer != senderAddr {
		t.Fatalf("introspection approval: result=%+v err=%v", result, err)
	}
}
