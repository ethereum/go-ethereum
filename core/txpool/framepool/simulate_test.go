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
	"encoding/binary"
	"errors"
	"math"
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
	data := make([]byte, params.FrameTxClaimLength+65)
	copy(data[common.HashLength-common.AddressLength:], signer[:])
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
	proof := frame.Data[params.FrameTxClaimLength:]
	proof[0] = sig[64]
	copy(proof[1:], sig[:64])
}

func runSimulation(t *testing.T, sender common.Address, frames []types.Frame, code map[common.Address][]byte) (*simResult, error) {
	t.Helper()
	result, _, _, err := runSimulationAlter(t, sender, frames, code, nil)
	return result, err
}

// runSimulationAlter lets alter adjust the head state before simulation.
func runSimulationAlter(t *testing.T, sender common.Address, frames []types.Frame, code map[common.Address][]byte, alter func(*state.StateDB)) (*simResult, *state.StateDB, *types.Transaction, error) {
	t.Helper()
	config := *params.AllDevChainProtocolChanges
	config.AmsterdamTime = new(uint64)
	sdb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatal(err)
	}
	sdb.SetBalance(sender, uint256.NewInt(1e18), tracing.BalanceChangeUnspecified)
	for addr, code := range code {
		sdb.SetCode(addr, code, tracing.CodeChangeUnspecified)
		sdb.SetBalance(addr, uint256.NewInt(1e18), tracing.BalanceChangeUnspecified)
	}
	if alter != nil {
		alter(sdb)
	}
	// Codeless accounts approve through the default code, which needs the
	// account's claim; the simulation takes protocol claims as verified, so
	// the proofs stay unsigned placeholders.
	var proofs []types.Frame
	if len(sdb.GetCode(sender)) == 0 {
		proofs = append(proofs, secp256k1ProofFrame(sender))
	}
	if len(frames) > 1 && frames[len(frames)-1].Flags == types.ApprovePayment {
		payer := frames[len(frames)-1].ResolvedTarget(sender)
		sdb.SetBalance(payer, uint256.NewInt(1e18), tracing.BalanceChangeUnspecified)
		if len(sdb.GetCode(payer)) == 0 {
			proofs = append(proofs, secp256k1ProofFrame(payer))
		}
	}
	frames = append(proofs, frames...)
	tx := types.NewTx(&types.FrameTx{ChainID: uint256.MustFromBig(config.ChainID), Sender: sender, Frames: frames, Fees: types.Fees{MaxFee: uint256.NewInt(1_000_000), MaxPriorityFeePerGas: new(uint256.Int)}})
	prefix, err := ClassifyPrefix(frames, sender)
	if err != nil {
		t.Fatal(err)
	}
	head := &types.Header{Number: big.NewInt(1), Time: 100, Difficulty: new(big.Int), BaseFee: big.NewInt(10), GasLimit: 30_000_000}
	result, err := simulate(&config, head, sdb, tx, prefix)
	return result, sdb, tx, err
}

func TestSimulationBannedOpcodes(t *testing.T) {
	for _, op := range []vm.OpCode{vm.GASPRICE, vm.BLOCKHASH, vm.COINBASE, vm.TIMESTAMP, vm.NUMBER, vm.PREVRANDAO, vm.GASLIMIT, vm.BASEFEE, vm.BLOBBASEFEE, vm.SLOTNUM, vm.INVALID, vm.SELFDESTRUCT, vm.SETSELFDELEGATE, vm.BALANCE, vm.SELFBALANCE, vm.CREATE, vm.CREATE2, vm.SSTORE, vm.GAS} {
		t.Run(op.String(), func(t *testing.T) {
			p := program.New()
			for range 7 {
				p.Push(0)
			}
			code := approveCode(p.Op(op, vm.POP), types.ApproveExecutionAndPayment)
			_, err := runSimulation(t, simulationSender, []types.Frame{verifyFrame(types.ApproveExecutionAndPayment)}, map[common.Address][]byte{simulationSender: code})
			if !errors.Is(err, ErrTraceViolation) {
				t.Fatalf("got %v, want trace violation", err)
			}
		})
	}
}

func TestSimulationStorageAndTargets(t *testing.T) {
	slot := common.HexToHash("0x42")
	load := program.New().Push(slot).Op(vm.SLOAD, vm.POP, vm.STOP).Bytes()
	for _, tc := range []struct {
		name   string
		p      *program.Program
		helper []byte
		want   error
		slot   bool
		target common.Address
	}{
		{"sender storage", program.New().Push(slot).Op(vm.SLOAD, vm.POP), nil, nil, true, simulationHelper},
		{"foreign storage", program.New().Call(nil, simulationHelper, 0, 0, 0, 0, 0).Op(vm.POP), load, ErrTraceViolation, false, simulationHelper},
		{"delegate storage", program.New().DelegateCall(nil, simulationHelper, 0, 0, 0, 0).Op(vm.POP), load, nil, true, simulationHelper},
		{"empty call", program.New().Call(nil, simulationHelper, 0, 0, 0, 0, 0).Op(vm.POP), nil, ErrTraceViolation, false, simulationHelper},
		{"precompile", program.New().Call(nil, common.HexToAddress("0x04"), 0, 0, 0, 0, 0).Op(vm.POP), nil, nil, false, common.HexToAddress("0x04")},
		{"delegated call", program.New().Call(nil, simulationHelper, 0, 0, 0, 0, 0).Op(vm.POP), types.AddressToEIP7702Delegation(simulationSender), ErrTraceViolation, false, simulationHelper},
		{"empty extcodesize", program.New().Push(simulationHelper).Op(vm.EXTCODESIZE, vm.POP), nil, ErrTraceViolation, false, simulationHelper},
		{"contract extcodehash", program.New().Push(simulationHelper).Op(vm.EXTCODEHASH, vm.POP), []byte{byte(vm.STOP)}, nil, false, simulationHelper},
		{"contract extcodecopy", program.New().Push(0).Push(0).Push(0).Push(simulationHelper).Op(vm.EXTCODECOPY), []byte{byte(vm.STOP)}, nil, false, simulationHelper},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := map[common.Address][]byte{simulationSender: approveCode(tc.p, types.ApproveExecutionAndPayment)}
			if tc.helper != nil {
				code[simulationHelper] = tc.helper
			}
			result, err := runSimulation(t, simulationSender, []types.Frame{verifyFrame(types.ApproveExecutionAndPayment)}, code)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if err != nil {
				return
			}
			if tc.slot {
				if _, ok := result.dependencies.slots[slot]; !ok {
					t.Fatal("missing sender slot")
				}
			}
			if tc.name != "sender storage" && result.dependencies.accounts[tc.target]&dependencyCode == 0 {
				t.Fatal("missing helper code dependency")
			}
		})
	}
}

// EXTCODEHASH of a codeless precompile is zero exactly when the account is
// EIP-161 empty, so its existence is recorded; a contract's hash depends only
// on its code.
func TestSimulationExtcodehashExistence(t *testing.T) {
	precompile := common.BytesToAddress([]byte{0x0b})
	p := continueIf(program.New().Push(precompile).Op(vm.EXTCODEHASH, vm.ISZERO))
	approveIfEmpty := approveCode(p, types.ApproveExecutionAndPayment)
	readContract := approveCode(program.New().Push(simulationHelper).Op(vm.EXTCODEHASH, vm.POP), types.ApproveExecutionAndPayment)
	for _, tc := range []struct {
		name   string
		code   []byte
		exists bool
		target common.Address
		want   error
		fields accountFields
	}{
		{"empty precompile", approveIfEmpty, false, precompile, nil, dependencyNonce | dependencyBalance | dependencyCode},
		{"existing precompile", approveIfEmpty, true, precompile, core.ErrFrameTxInvalidExecution, 0},
		{"contract", readContract, false, simulationHelper, nil, dependencyCode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := map[common.Address][]byte{simulationSender: tc.code, simulationHelper: {byte(vm.STOP)}}
			result, _, _, err := runSimulationAlter(t, simulationSender, []types.Frame{verifyFrame(types.ApproveExecutionAndPayment)}, code, func(sdb *state.StateDB) {
				if tc.exists {
					sdb.SetBalance(precompile, uint256.NewInt(1), tracing.BalanceChangeUnspecified)
				}
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if err == nil && result.dependencies.accounts[tc.target] != tc.fields {
				t.Fatalf("target fields %v, want %v", result.dependencies.accounts[tc.target], tc.fields)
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
	author := common.HexToAddress("0xb0b0")
	paymaster := common.HexToAddress("0x9a9a")
	// The helper reads the author's account: cold in simulation, warm when
	// the author includes the transaction.
	helper := program.New().Push(author).Op(vm.EXTCODESIZE, vm.POP, vm.STOP).Bytes()
	callHelper := func(gas uint64) *program.Program {
		return program.New().Push(0).Push(0).Push(0).Push(0).Push(simulationHelper).Push(gas).Op(vm.STATICCALL)
	}
	for _, tc := range []struct {
		name      string
		sender    []byte
		paymaster []byte // Nil for self relay.
		want      error
	}{
		{"nested out of gas", approveCode(continueIf(callHelper(2000).Op(vm.ISZERO)), types.ApproveExecutionAndPayment), nil, ErrTraceViolation},
		{"nested call with ample gas", approveCode(continueIf(callHelper(10_000)), types.ApproveExecutionAndPayment), nil, nil},
		{
			"earlier frame gas usage",
			approveCode(program.New().Push(author).Op(vm.EXTCODESIZE, vm.POP), types.ApproveExecution),
			approveCode(continueIf(program.New().Push(0x0a).Push(0).Op(vm.FRAMEPARAM).Push(2000).Op(vm.LT)), types.ApprovePayment),
			ErrTraceViolation,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			statedb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
			if err != nil {
				t.Fatal(err)
			}
			statedb.SetCode(simulationSender, tc.sender, tracing.CodeChangeUnspecified)
			statedb.SetBalance(simulationSender, uint256.NewInt(1e18), tracing.BalanceChangeUnspecified)
			statedb.SetCode(simulationHelper, helper, tracing.CodeChangeUnspecified)
			statedb.SetCode(author, []byte{byte(vm.STOP)}, tracing.CodeChangeUnspecified)
			frames := []types.Frame{verifyFrame(types.ApproveExecutionAndPayment)}
			if tc.paymaster != nil {
				statedb.SetCode(paymaster, tc.paymaster, tracing.CodeChangeUnspecified)
				statedb.SetBalance(paymaster, uint256.NewInt(1e18), tracing.BalanceChangeUnspecified)
				pay := verifyFrame(types.ApprovePayment)
				pay.Target = &paymaster
				frames = []types.Frame{verifyFrame(types.ApproveExecution), pay}
			}
			tx := types.NewTx(&types.FrameTx{ChainID: uint256.MustFromBig(config.ChainID), Sender: simulationSender, Frames: frames, Fees: types.Fees{MaxFee: uint256.NewInt(10_000_000), MaxPriorityFeePerGas: uint256.NewInt(1)}})
			prefix, err := ClassifyPrefix(frames, simulationSender)
			if err != nil {
				t.Fatal(err)
			}
			statedb.Finalise(rules)
			result, err := simulate(&config, head, statedb.Copy(), tx, prefix)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if err != nil {
				return
			}
			checkSimulationExecution(t, &config, head, statedb, tx, prefix, result.payer, common.Address{}, author)
		})
	}
}

// checkSimulationExecution checks an accepted prefix against full transaction
// execution with each of the given block authors.
func checkSimulationExecution(t *testing.T, config *params.ChainConfig, head *types.Header, statedb *state.StateDB, tx *types.Transaction, prefix Prefix, payer common.Address, authors ...common.Address) {
	t.Helper()
	signer := types.MakeSigner(config, head.Number, head.Time)
	for _, author := range authors {
		msg, err := core.TransactionToMessage(tx, signer, head.BaseFee)
		if err != nil {
			t.Fatal(err)
		}
		// The chain is only read for an absent author, a blob fee or ancestors
		// beyond the parent, none of which a head at block 1 here needs.
		evm := vm.NewEVM(core.NewEVMBlockContext(head, nil, &author), statedb.Copy(), config, vm.Config{})
		result, err := core.ApplyMessage(evm, msg, nil)
		if err != nil || result.FramePayer == nil || *result.FramePayer != payer {
			t.Fatalf("execution by %v disagrees with simulated payer %v: %+v, %v", author, payer, result, err)
		}
		for i, receipt := range result.FrameReceipts[:prefix.End+1] {
			if receipt.Status != types.ReceiptStatusSuccessful {
				t.Fatalf("execution by %v: prefix frame %d status %d", author, i, receipt.Status)
			}
		}
	}
}

func TestSimulationDelegatedSender(t *testing.T) {
	result, err := runSimulation(t, simulationSender, []types.Frame{verifyFrame(types.ApproveExecutionAndPayment)}, map[common.Address][]byte{
		simulationSender: types.AddressToEIP7702Delegation(simulationHelper), simulationHelper: approveCode(program.New(), types.ApproveExecutionAndPayment),
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.dependencies.accounts[simulationHelper] != dependencyCode {
		t.Fatal("missing delegate code")
	}
}

func TestSimulationDeploy(t *testing.T) {
	runtime := approveCode(program.New(), types.ApproveExecutionAndPayment)
	initcode := program.New().Sstore(7, 8).ReturnViaCodeCopy(runtime).Bytes()
	factory := simulationHelper
	salt := common.HexToHash("0xab")
	sender2 := crypto.CreateAddress2(factory, salt, crypto.Keccak256(initcode))
	sender1 := crypto.CreateAddress(factory, 0)
	create := program.New().Mstore(initcode, 0).Push(len(initcode)).Push(0).Push(0).Op(vm.CREATE, vm.POP).Bytes()
	create2 := program.New().Create2(initcode, salt).Op(vm.POP).Bytes()
	// Creations with a 1 wei endowment, before deploying the sender.
	valueCreate := program.New().Mstore(initcode, 0).Push(len(initcode)).Push(0).Push(1).Op(vm.CREATE, vm.POP).Append(create2).Bytes()
	valueCreate2 := program.New().Mstore(initcode, 0).Push(1).Push(len(initcode)).Push(0).Push(1).Op(vm.CREATE2, vm.POP).Append(create2).Bytes()
	delegate := common.HexToAddress("0xde1e")
	factoryNonce := func(nonce uint64) func(*state.StateDB) {
		return func(sdb *state.StateDB) { sdb.SetNonce(factory, nonce, tracing.NonceChangeUnspecified) }
	}
	// Without the endowment the creation fails before entering. Funding the
	// factory, which has code, flips no emptiness: both must be rejected.
	unfunded := func(sdb *state.StateDB) { sdb.SetBalance(factory, new(uint256.Int), tracing.BalanceChangeUnspecified) }
	for _, tc := range []struct {
		name        string
		sender      common.Address
		factoryCode []byte
		senderCode  []byte
		alter       func(*state.StateDB)
		want        error
		nonce       bool
	}{
		{"create2", sender2, create2, nil, nil, nil, false},
		{"create", sender1, create, nil, nil, nil, true},
		{"foreign sstore", sender2, program.New().Sstore(0, 1).Append(create2).Bytes(), nil, nil, ErrTraceViolation, false},
		{"value call", sender2, program.New().Call(nil, common.HexToAddress("0x04"), 1, 0, 0, 0, 0).Append(create2).Bytes(), nil, nil, ErrTraceViolation, false},
		{"value create", sender2, valueCreate, nil, nil, ErrTraceViolation, false},
		{"unaffordable value create", sender2, valueCreate, nil, unfunded, ErrTraceViolation, false},
		{"value create2", sender2, valueCreate2, nil, nil, ErrTraceViolation, false},
		{"unaffordable value create2", sender2, valueCreate2, nil, unfunded, ErrTraceViolation, false},
		{"no code", simulationSender, []byte{byte(vm.STOP)}, nil, nil, ErrTraceViolation, false},
		{"existing sender", sender2, create2, runtime, nil, ErrTraceViolation, false},
		{"wrong created address", simulationSender, create2, nil, nil, ErrTraceViolation, false},
		// A shared factory's delegation can change with one authorization.
		{"delegated factory", sender2, types.AddressToEIP7702Delegation(delegate), nil, func(sdb *state.StateDB) {
			sdb.SetCode(delegate, create2, tracing.CodeChangeUnspecified)
		}, ErrTraceViolation, false},
		// CREATE2 fails its precheck at the creator's maximum nonce.
		{"create2 below nonce limit", sender2, create2, nil, factoryNonce(math.MaxUint64 - 1), nil, true},
		{"create2 at nonce limit", sender2, create2, nil, factoryNonce(math.MaxUint64), ErrTraceViolation, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := []types.Frame{{Mode: types.ModeDefault, Target: &factory, GasLimits: types.Limits{Execution: 50_000, State: 500_000}, Value: new(uint256.Int)}, verifyFrame(types.ApproveExecutionAndPayment)}
			code := map[common.Address][]byte{factory: tc.factoryCode}
			if tc.senderCode != nil {
				code[tc.sender] = tc.senderCode
			}
			result, _, _, err := runSimulationAlter(t, tc.sender, frames, code, tc.alter)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if err != nil {
				return
			}
			want := dependencyCode
			if tc.nonce {
				want |= dependencyNonce
			}
			if result.dependencies.accounts[factory] != want {
				t.Fatalf("factory fields %v, want %v", result.dependencies.accounts[factory], want)
			}
			// The SSTORE's gas, and so the frame's outcome, depends on the
			// slot's head value.
			if _, ok := result.dependencies.slots[common.BigToHash(big.NewInt(7))]; !ok {
				t.Fatal("missing written sender slot")
			}
		})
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
			data := make([]byte, 8)
			binary.BigEndian.PutUint64(data, tc.deadline)
			target := params.FrameTxExpiryVerifier
			frames := []types.Frame{{Mode: types.ModeVerify, Target: &target, Data: data, GasLimits: types.Limits{Execution: 10_000}, Value: new(uint256.Int)}, verifyFrame(types.ApproveExecutionAndPayment)}
			result, err := runSimulation(t, simulationSender, frames, map[common.Address][]byte{target: tc.code})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if err == nil && (result.expiryDeadline == nil || *result.expiryDeadline != tc.deadline || result.dependencies.accounts[target] != dependencyCode) {
				t.Fatal("missing expiry dependencies")
			}
		})
	}
}

func TestSimulationPayerDependencies(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sponsor bool
		coded   bool
	}{
		{"self relay", false, false}, {"default sponsor", true, false}, {"coded paymaster", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := []types.Frame{verifyFrame(types.ApproveExecutionAndPayment)}
			code := make(map[common.Address][]byte)
			payer := simulationSender
			if tc.sponsor {
				payer = simulationHelper
				frames[0] = verifyFrame(types.ApproveExecution)
				pay := verifyFrame(types.ApprovePayment)
				pay.Target = &payer
				frames = append(frames, pay)
				if tc.coded {
					code[payer] = approveCode(program.New(), types.ApprovePayment)
				}
			} else {
				code[payer] = approveCode(program.New(), types.ApproveExecutionAndPayment)
			}
			result, sdb, tx, err := runSimulationAlter(t, simulationSender, frames, code, nil)
			if err != nil {
				t.Fatal(err)
			}
			if result.payer != payer || result.codedPaymaster != tc.coded {
				t.Fatalf("payer=%v coded=%v", result.payer, result.codedPaymaster)
			}
			if result.payerBalance.Cmp(uint256.NewInt(1e18)) != 0 {
				t.Fatalf("head payer balance %v, want %v", result.payerBalance, uint256.NewInt(1e18))
			}
			// Prefix simulation escrows the whole fee budget.
			wantBalance := new(uint256.Int).Sub(uint256.NewInt(1e18), tx.FrameMaxFee())
			if sdb.GetBalance(payer).Cmp(wantBalance) != 0 {
				t.Fatalf("simulation payer balance %v, want %v", sdb.GetBalance(payer), wantBalance)
			}
			if result.dependencies.accounts[simulationSender] != dependencyNonce|dependencyBalance|dependencyCode {
				t.Fatal("missing sender fields")
			}
			if result.dependencies.accounts[payer]&(dependencyBalance|dependencyCode) != dependencyBalance|dependencyCode {
				t.Fatal("missing payer fields")
			}
			if payer != simulationSender && result.dependencies.accounts[payer]&dependencyNonce != 0 {
				t.Fatal("unnecessary payer nonce dependency")
			}
		})
	}
}

func TestSimulationRequiredApproval(t *testing.T) {
	for _, code := range [][]byte{{byte(vm.STOP)}, program.New().Push(0).Push(0).Op(vm.REVERT).Bytes(), approveCode(program.New(), types.ApproveExecution)} {
		_, err := runSimulation(t, simulationSender, []types.Frame{verifyFrame(types.ApproveExecutionAndPayment)}, map[common.Address][]byte{simulationSender: code})
		if !errors.Is(err, core.ErrFrameTxInvalidExecution) {
			t.Fatalf("got %v, want invalid execution", err)
		}
	}
}
