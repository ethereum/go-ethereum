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

package framepool

import (
	"math/big"
	"reflect"
	"slices"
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

// FuzzSimulation checks the assumptions behind selective reset and compares
// accepted prefixes with full execution under different block authors.
func FuzzSimulation(f *testing.F) {
	config := *params.AllDevChainProtocolChanges
	config.AmsterdamTime = new(uint64)
	head := &types.Header{Number: big.NewInt(1), Time: 100, Difficulty: new(big.Int), BaseFee: big.NewInt(10), GasLimit: 30_000_000}
	rules := config.Rules(head.Number, true, head.Time)
	signer := types.MakeSigner(&config, head.Number, head.Time)
	for shape := range byte(16) {
		f.Add(shape, []byte{})
		f.Add(shape, []byte{0, 1, 2, 3, 4, 8})
	}
	f.Add(byte(2), []byte{5}) // Nested OOG unless the author warms the expiry verifier.
	f.Fuzz(func(t *testing.T, shape byte, ops []byte) {
		statedb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		if err != nil {
			t.Fatal(err)
		}
		tx, accounts := fuzzTransaction(t, statedb, head, shape, ops)
		sender := *tx.FrameSender()
		statedb.Finalise(rules)
		if err := tx.FrameTxValidateStatic(); err != nil {
			t.Fatal(err)
		}
		prefix, err := ClassifyPrefix(tx.Frames(), sender)
		if err != nil {
			t.Fatal(err)
		}
		if err := verifyProtocolClaims(tx.Frames()[:prefix.ProofFrames], sender, signer.Hash(tx), rules); err != nil {
			t.Fatal(err)
		}
		base, err := simulate(&config, head, statedb.Copy(), tx, prefix)
		if err != nil {
			if len(ops) == 0 {
				t.Fatalf("unconditional approval failed: %v", err)
			}
			return
		}
		if base.payer != prefix.Payer || !base.payerBalance.Eq(statedb.GetBalance(prefix.Payer)) {
			t.Fatalf("wrong simulated payer or balance: %+v", base)
		}
		// Perturb every field outside the recorded dependencies. Separately
		// change balances, preserving EIP-161 emptiness and payer solvency.
		changed, balances := statedb.Copy(), statedb.Copy()
		for _, addr := range accounts {
			fields := base.dependencies.accounts[addr]
			if fields&dependencyCode == 0 {
				changed.SetCode(addr, []byte{byte(vm.INVALID)}, tracing.CodeChangeUnspecified)
			}
			if fields&dependencyNonce == 0 {
				changed.SetNonce(addr, 1, tracing.NonceChangeUnspecified)
			}
			if fields&dependencyBalance == 0 {
				changed.SetBalance(addr, uint256.NewInt(1), tracing.BalanceChangeUnspecified)
			}
			if !statedb.Empty(addr) {
				balances.SetBalance(addr, uint256.NewInt(1e12), tracing.BalanceChangeUnspecified)
			}
		}
		if prefix.DeployFrame < 0 && len(statedb.GetCode(sender)) > 0 {
			for slot := range byte(4) {
				key := common.Hash{31: slot}
				if _, tracked := base.dependencies.slots[key]; !tracked {
					changed.SetState(sender, key, common.Hash{31: 1})
				}
			}
		}
		if got, err := simulate(&config, head, changed, tx, prefix); err != nil || !reflect.DeepEqual(got, base) {
			t.Fatalf("untracked state changed approval: got %+v (%v), want %+v", got, err, base)
		}
		want := *base
		want.payerBalance = uint256.NewInt(1e12)
		if got, err := simulate(&config, head, balances, tx, prefix); err != nil || !reflect.DeepEqual(got, &want) {
			t.Fatalf("balance-only change affected validation: got %+v (%v), want %+v", got, err, &want)
		}
		checkSimulationExecution(t, &config, head, statedb, tx, prefix, base.payer, common.Address{}, params.FrameTxExpiryVerifier, simulationHelper)
	})
}

// fuzzTransaction varies the sender, sponsor and expiry independently, with
// two shapes reserved for deploying a fresh sender by CREATE or CREATE2.
func fuzzTransaction(t *testing.T, statedb *state.StateDB, head *types.Header, shape byte, ops []byte) (*types.Transaction, []common.Address) {
	t.Helper()
	sender, sponsor := poolAddress(t, 1), poolAddress(t, 2)
	delegate := common.HexToAddress("0xde1e")
	factory := common.HexToAddress("0xfac7")
	precompile := common.HexToAddress("0x0b")
	helper := program.New().Push(params.FrameTxExpiryVerifier).Op(vm.EXTCODESIZE, vm.POP, vm.STOP)
	statedb.SetCode(simulationHelper, helper.Bytes(), tracing.CodeChangeUnspecified)
	statedb.SetCode(params.FrameTxExpiryVerifier, params.FrameTxExpiryVerifierCode, tracing.CodeChangeUnspecified)

	code := fuzzValidationCode(ops, precompile)
	var tx *types.Transaction
	if shape&7 == 7 {
		runtime := approveCode(code, types.ApproveExecutionAndPayment)
		initcode := program.New().Sstore(7, 8).ReturnViaCodeCopy(runtime).Bytes()
		if shape&8 == 0 {
			sender = crypto.CreateAddress(factory, 0)
			code = program.New().Mstore(initcode, 0).Push(len(initcode)).Push(0).Push(0).Op(vm.CREATE)
		} else {
			sender = crypto.CreateAddress2(factory, common.Hash{}, crypto.Keccak256(initcode))
			code = program.New().Create2(initcode, common.Hash{})
		}
		statedb.SetCode(factory, code.Bytes(), tracing.CodeChangeUnspecified)
		deploy := types.Frame{Mode: types.ModeDefault, Target: &factory, GasLimits: types.Limits{Execution: 60_000, State: 500_000}, Value: new(uint256.Int)}
		tx = types.NewTx(&types.FrameTx{
			ChainID: uint256.MustFromBig(params.AllDevChainProtocolChanges.ChainID), Sender: sender,
			Frames: []types.Frame{deploy, verifyFrame(types.ApproveExecutionAndPayment)},
			Fees:   types.Fees{MaxFee: uint256.NewInt(100_000_000), MaxPriorityFeePerGas: uint256.NewInt(2)},
		})
	} else {
		var deadline *uint64
		if shape&8 != 0 {
			deadline = &head.Time
		}
		payerID, scope := 0, uint64(types.ApproveExecutionAndPayment)
		if shape&4 != 0 {
			payerID, scope = 2, types.ApproveExecution
			if shape&1 != 0 {
				statedb.SetCode(sponsor, approveCode(program.New(), types.ApprovePayment), tracing.CodeChangeUnspecified)
			}
		}
		tx = signedPoolTx(t, 1, payerID, 0, 20, 2, deadline, func(inner *types.FrameTx) {
			if shape&3 == 3 {
				// Unlike VERIFY, a pure contract proof may observe gas.
				statedb.SetCode(delegate, program.New().Op(vm.GAS, vm.POP, vm.STOP).Bytes(), tracing.CodeChangeUnspecified)
				proof := secp256k1ProofFrame(sender)
				proof.Target = &delegate
				proof.GasLimits.Execution = 10_000
				inner.Frames = slices.Insert(inner.Frames, 1, proof)
			}
		})
		switch shape & 3 {
		case 0: // Default code verifies the signed proof.
		case 1:
			statedb.SetCode(sender, types.AddressToEIP7702Delegation(delegate), tracing.CodeChangeUnspecified)
			statedb.SetCode(delegate, approveCode(code, scope), tracing.CodeChangeUnspecified)
		default:
			statedb.SetCode(sender, approveCode(code, scope), tracing.CodeChangeUnspecified)
		}
	}
	statedb.SetBalance(sender, uint256.NewInt(1e18), tracing.BalanceChangeUnspecified)
	statedb.SetBalance(sponsor, uint256.NewInt(1e18), tracing.BalanceChangeUnspecified)
	return tx, []common.Address{sender, sponsor, delegate, factory, precompile, simulationHelper, params.FrameTxExpiryVerifier}
}

// fuzzValidationCode branches on observed values so missing dependencies
// can turn an approval into a revert. Bound jump offsets for continueIf.
func fuzzValidationCode(ops []byte, precompile common.Address) *program.Program {
	code := program.New()
	for _, op := range ops {
		if code.Size() >= 200 {
			break
		}
		switch op % 10 {
		case 0:
			continueIf(code.Push(op>>6).Op(vm.SLOAD, vm.ISZERO))
		case 1:
			continueIf(code.Push(precompile).Op(vm.EXTCODEHASH, vm.ISZERO))
		case 2:
			continueIf(code.Push(simulationHelper).Op(vm.EXTCODESIZE))
		case 3:
			continueIf(code.StaticCall(nil, simulationHelper, 0, 0, 0, 0))
		case 4:
			continueIf(code.DelegateCall(nil, simulationHelper, 0, 0, 0, 0))
		case 5:
			continueIf(code.StaticCall(uint256.NewInt(2000), simulationHelper, 0, 0, 0, 0).Op(vm.ISZERO))
		case 6:
			code.Push(frameParamGasUsed).Push(0).Op(vm.FRAMEPARAM, vm.POP)
		case 7:
			code.Push(op>>4).Op(vm.TXPARAM, vm.POP)
		case 8:
			code.Op(vm.ADDRESS, vm.EXTCODESIZE, vm.POP)
		case 9:
			code.CallCode(nil, simulationHelper, op>>7, 0, 0, 0, 0).Op(vm.POP)
		}
	}
	return code
}
