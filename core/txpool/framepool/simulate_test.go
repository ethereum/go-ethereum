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
	"crypto/ecdsa"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

var simulationSender = common.HexToAddress("0x1234")
var simulationHelper = common.HexToAddress("0x5678")

func approveCode(p *program.Program, scope uint64) []byte {
	return p.Push(scope).Push(0).Push(0).Op(vm.APPROVE).Bytes()
}

func verifyFrame(scope uint64) types.Frame {
	return types.Frame{Mode: types.ModeVerify, Flags: scope, GasLimits: types.Limits{Execution: 40_000}, Value: new(uint256.Int)}
}

// secp256k1ProofGas is the budget of a secp256k1 proof frame: the verifier's
// warm access and its cost.
const secp256k1ProofGas = params.WarmAccountAccessAmsterdam + params.Secp256k1VerifierGas

// secp256k1ProofFrame returns a proof frame claiming that signer signed the
// canonical signature hash, with a zero placeholder proof of the final length
// for signProofFrame to fill in.
func secp256k1ProofFrame(signer common.Address) types.Frame {
	verifier := params.Secp256k1VerifierAddress
	data := append(types.Secp256k1Claim(signer, common.Hash{}), make([]byte, 65)...)
	return types.Frame{Mode: types.ModeProof, Target: &verifier, GasLimits: types.Limits{Execution: secp256k1ProofGas}, Value: new(uint256.Int), Data: data}
}

// signProofFrame fills a secp256k1 proof frame with key's signature of hash,
// encoded v || r || s.
func signProofFrame(t testing.TB, frame *types.Frame, hash common.Hash, key *ecdsa.PrivateKey) {
	t.Helper()
	sig, err := crypto.Sign(hash[:], key)
	if err != nil {
		t.Fatal(err)
	}
	proof := frame.Data[len(frame.Data)-65:]
	proof[0] = sig[64]
	copy(proof[1:], sig[:64])
}

func runSimulation(t *testing.T, frames []types.Frame, code map[common.Address][]byte) error {
	t.Helper()
	config := *params.AllDevChainProtocolChanges
	config.AmsterdamTime = new(uint64)
	head := &types.Header{Number: big.NewInt(1), Time: 100, Difficulty: new(big.Int), BaseFee: big.NewInt(10), GasLimit: 30_000_000}
	sdb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatal(err)
	}
	sdb.SetBalance(simulationSender, uint256.NewInt(1e18), tracing.BalanceChangeUnspecified)
	for addr, runtime := range code {
		sdb.SetCode(addr, runtime, tracing.CodeChangeUnspecified)
	}
	if len(sdb.GetCode(simulationSender)) == 0 {
		// Prefix simulation takes protocol claims as already verified.
		frames = append([]types.Frame{secp256k1ProofFrame(simulationSender)}, frames...)
	}
	inner := &types.FrameTx{
		ChainID: uint256.MustFromBig(config.ChainID), Sender: simulationSender, Frames: frames,
		Fees: types.Fees{MaxFee: uint256.NewInt(1_000_000), MaxPriorityFeePerGas: new(uint256.Int)},
	}
	targetSender(inner)
	tx := types.NewTx(inner)
	prefix, err := ClassifyPrefix(frames, simulationSender)
	if err != nil {
		t.Fatal(err)
	}
	if err := simulate(&config, head, sdb, tx, prefix); err != nil {
		return err
	}
	want := new(uint256.Int).Sub(uint256.NewInt(1e18), tx.FrameMaxFee())
	if !sdb.GetBalance(simulationSender).Eq(want) || sdb.GetNonce(simulationSender) != 1 {
		t.Fatal("successful simulation did not escrow max_fee and consume the sender nonce")
	}
	return nil
}

func TestContractProofAdmission(t *testing.T) {
	pool, chain, _ := setupFramePool(t, 10, func(s *state.StateDB) {
		s.SetCode(simulationHelper, []byte{byte(vm.STOP)}, tracing.CodeChangeUnspecified)
		s.SetCode(poolAddress(t, 1), approveCode(program.New(), types.ApproveExecutionAndPayment), tracing.CodeChangeUnspecified)
	})
	chain.setHook(func(common.Hash) { t.Fatal("opened state for a contract proof") })
	tx := signedPoolTx(t, 1, 0, 20, 2, nil, func(tx *types.FrameTx) {
		tx.Frames[0].Target = &simulationHelper
		tx.Frames[0].GasLimits.Execution = 10_000
	})
	if err := pool.ValidateTxBasics(tx); !errors.Is(err, ErrInvalidPrefix) {
		t.Fatalf("contract proof: %v", err)
	}
	addPoolTx(t, pool, tx, ErrInvalidPrefix)
}

func TestSimulationBannedOpcodes(t *testing.T) {
	for _, op := range []vm.OpCode{vm.GASPRICE, vm.BLOCKHASH, vm.COINBASE, vm.TIMESTAMP, vm.NUMBER, vm.PREVRANDAO, vm.GASLIMIT, vm.BASEFEE, vm.BLOBBASEFEE, vm.SLOTNUM, vm.INVALID, vm.SELFDESTRUCT, vm.SETSELFDELEGATE, vm.BALANCE, vm.SELFBALANCE, vm.CREATE, vm.CREATE2, vm.SSTORE, vm.GAS} {
		t.Run(op.String(), func(t *testing.T) {
			p := program.New()
			for range 7 {
				p.Push(0)
			}
			code := approveCode(p.Op(op, vm.POP), types.ApproveExecutionAndPayment)
			err := runSimulation(t, []types.Frame{verifyFrame(types.ApproveExecutionAndPayment)}, map[common.Address][]byte{simulationSender: code})
			if !errors.Is(err, ErrTraceViolation) {
				t.Fatalf("got %v, want trace violation", err)
			}
		})
	}
}

func TestSimulationStorageAndTargets(t *testing.T) {
	gas := uint256.NewInt(10_000)
	identity := common.HexToAddress("0x04")
	for _, tc := range []struct {
		name string
		p    *program.Program
		want error
	}{
		{"sender storage", program.New().Push(42).Op(vm.SLOAD, vm.POP), nil},
		{"sender code", program.New().Op(vm.CODESIZE, vm.POP), nil},
		{"sender extcodesize", program.New().Op(vm.ADDRESS, vm.EXTCODESIZE, vm.POP), ErrTraceViolation},
		{"helper extcodehash", program.New().Push(simulationHelper).Op(vm.EXTCODEHASH, vm.POP), ErrTraceViolation},
		{"helper extcodecopy", program.New().Push(0).Push(0).Push(0).Push(simulationHelper).Op(vm.EXTCODECOPY), ErrTraceViolation},
		{"delegatecall", program.New().DelegateCall(gas, simulationHelper, 0, 0, 0, 0), ErrTraceViolation},
		{"callcode", program.New().CallCode(gas, simulationHelper, 0, 0, 0, 0, 0), ErrTraceViolation},
		{"call precompile", program.New().Call(gas, identity, 0, 0, 0, 0, 0), ErrTraceViolation},
		{"staticcall helper", program.New().StaticCall(nil, simulationHelper, 0, 0, 0, 0), ErrTraceViolation},
		{"staticcall ecrecover", program.New().StaticCall(gas, common.HexToAddress("0x01"), 0, 0, 0, 0), ErrTraceViolation},
		{"staticcall identity", continueIf(program.New().StaticCall(gas, identity, 0, 0, 0, 0)), nil},
		{"gas staticcall identity", continueIf(program.New().StaticCall(nil, identity, 0, 0, 0, 0)), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := map[common.Address][]byte{
				simulationSender: approveCode(tc.p, types.ApproveExecutionAndPayment),
				simulationHelper: program.New().Push(42).Op(vm.SLOAD, vm.POP, vm.STOP).Bytes(),
			}
			if err := runSimulation(t, []types.Frame{verifyFrame(types.ApproveExecutionAndPayment)}, code); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestSimulationDelegation(t *testing.T) {
	approve := approveCode(program.New(), types.ApproveExecutionAndPayment)
	for _, tc := range []struct {
		name     string
		sender   []byte
		delegate []byte
		want     error
	}{
		{"7702", types.AddressToEIP7702Delegation(simulationHelper), approve, nil},
		{"7851", types.AddressToEIP7851Delegation(simulationHelper), approve, nil},
		{"missing code", types.AddressToEIP7702Delegation(simulationHelper), nil, core.ErrFrameTxInvalidExecution},
		{"second delegation", types.AddressToEIP7702Delegation(simulationHelper), types.AddressToEIP7702Delegation(simulationSender), core.ErrFrameTxInvalidExecution},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := map[common.Address][]byte{simulationSender: tc.sender, simulationHelper: tc.delegate}
			if err := runSimulation(t, []types.Frame{verifyFrame(types.ApproveExecutionAndPayment)}, code); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

// continueIf pops a condition and reverts unless it is non-zero. Programs must
// stay below 250 bytes for the single-byte jump destination.
func continueIf(p *program.Program) *program.Program {
	return p.Push(p.Size()+6).Op(vm.JUMPI, vm.PUSH0, vm.PUSH0, vm.REVERT, vm.JUMPDEST)
}

// Inclusion warms the block author's account (EIP-3651), unknown during
// simulation, so a prefix observing gas may pass simulation and fail for some
// builders. Every accepted prefix must execute under any author.
func TestSimulationAuthorIndependence(t *testing.T) {
	config := *params.AllDevChainProtocolChanges
	config.AmsterdamTime = new(uint64)
	head := &types.Header{Number: big.NewInt(1), Time: 100, Difficulty: new(big.Int), BaseFee: big.NewInt(10), GasLimit: 30_000_000}
	rules := config.Rules(head.Number, true, head.Time)
	statedb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatal(err)
	}
	statedb.SetBalance(simulationSender, uint256.NewInt(1e18), tracing.BalanceChangeUnspecified)
	statedb.SetCode(simulationSender, types.AddressToEIP7702Delegation(simulationHelper), tracing.CodeChangeUnspecified)
	call := program.New().StaticCall(nil, common.HexToAddress("0x04"), 0, 0, 0, 0)
	statedb.SetCode(simulationHelper, approveCode(continueIf(call), types.ApproveExecutionAndPayment), tracing.CodeChangeUnspecified)
	statedb.SetCode(params.FrameTxExpiryVerifier, params.FrameTxExpiryVerifierCode, tracing.CodeChangeUnspecified)
	statedb.Finalise(rules)

	frames := []types.Frame{expiryFrame(head.Time), verifyFrame(types.ApproveExecutionAndPayment)}
	inner := &types.FrameTx{
		ChainID: uint256.MustFromBig(config.ChainID), Sender: simulationSender, Frames: frames,
		Fees: types.Fees{MaxFee: uint256.NewInt(10_000_000), MaxPriorityFeePerGas: uint256.NewInt(1)},
	}
	targetSender(inner)
	tx := types.NewTx(inner)
	prefix, err := ClassifyPrefix(frames, simulationSender)
	if err != nil {
		t.Fatal(err)
	}
	if err := simulate(&config, head, statedb.Copy(), tx, prefix); err != nil {
		t.Fatal(err)
	}
	signer := types.MakeSigner(&config, head.Number, head.Time)
	for _, author := range []common.Address{{}, simulationSender, simulationHelper, params.FrameTxExpiryVerifier} {
		msg, err := core.TransactionToMessage(tx, signer, head.BaseFee)
		if err != nil {
			t.Fatal(err)
		}
		evm := vm.NewEVM(core.NewEVMBlockContext(head, nil, &author), statedb.Copy(), &config, vm.Config{})
		result, err := core.ApplyMessage(evm, msg, nil)
		if err != nil || result.FramePayer == nil || *result.FramePayer != simulationSender {
			t.Fatalf("execution by %v disagrees with simulated sender payment: %+v, %v", author, result, err)
		}
	}
	// Even a canonical expiry frame's gas usage can depend on its warmth.
	readGas := program.New().Push(frameParamGasUsed).Push(0).Op(vm.FRAMEPARAM, vm.POP)
	statedb.SetCode(simulationHelper, approveCode(readGas, types.ApproveExecutionAndPayment), tracing.CodeChangeUnspecified)
	if err := simulate(&config, head, statedb, tx, prefix); !errors.Is(err, ErrTraceViolation) {
		t.Fatalf("expiry gas read: %v", err)
	}
}

func TestSimulationExpiry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		code     []byte
		deadline uint64
		want     error
	}{
		{"equal", params.FrameTxExpiryVerifierCode, 100, nil},
		{"past", params.FrameTxExpiryVerifierCode, 99, core.ErrFrameTxInvalidExecution},
		{"noncanonical", []byte{byte(vm.STOP)}, 100, ErrTraceViolation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := []types.Frame{expiryFrame(tc.deadline), verifyFrame(types.ApproveExecutionAndPayment)}
			if err := runSimulation(t, frames, map[common.Address][]byte{params.FrameTxExpiryVerifier: tc.code}); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestSimulationRequiredApproval(t *testing.T) {
	for _, code := range [][]byte{{byte(vm.STOP)}, program.New().Push(0).Push(0).Op(vm.REVERT).Bytes(), approveCode(program.New(), types.ApproveExecution), approveCode(program.New(), types.ApprovePayment)} {
		err := runSimulation(t, []types.Frame{verifyFrame(types.ApproveExecutionAndPayment)}, map[common.Address][]byte{simulationSender: code})
		if !errors.Is(err, core.ErrFrameTxInvalidExecution) {
			t.Fatalf("got %v, want invalid execution", err)
		}
	}
}
