// Copyright 2014 The go-ethereum Authors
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
	"errors"
	"math/big"
	"slices"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

type (
	// CanTransferFunc is the signature of a transfer guard function
	CanTransferFunc func(StateDB, common.Address, *uint256.Int) bool
	// TransferFunc is the signature of a transfer function
	TransferFunc func(StateDB, common.Address, common.Address, *uint256.Int, *params.Rules)
	// GetHashFunc returns the n'th block hash in the blockchain
	// and is used by the BLOCKHASH EVM op code.
	GetHashFunc func(uint64) common.Hash
)

func (evm *EVM) precompile(addr common.Address) (PrecompiledContract, bool) {
	if evm.IsProtocolVerifier(addr) {
		return claimOnly{}, true
	}
	p, ok := evm.precompiles[addr]
	return p, ok
}

// BlockContext provides the EVM with auxiliary information. Once provided
// it shouldn't be modified.
type BlockContext struct {
	// CanTransfer returns whether the account contains
	// sufficient ether to transfer the value
	CanTransfer CanTransferFunc
	// Transfer transfers ether from one account to the other
	Transfer TransferFunc
	// GetHash returns the hash corresponding to n
	GetHash GetHashFunc

	// Block information
	Coinbase    common.Address // Provides information for COINBASE
	GasLimit    uint64         // Provides information for GASLIMIT
	BlockNumber *big.Int       // Provides information for NUMBER
	Time        uint64         // Provides information for TIME
	Difficulty  *big.Int       // Provides information for DIFFICULTY
	BaseFee     *big.Int       // Provides information for BASEFEE (0 if vm runs with NoBaseFee flag and 0 gas price)
	BlobBaseFee *big.Int       // Provides information for BLOBBASEFEE (0 if vm runs with NoBaseFee flag and 0 blob gas price)
	Random      *common.Hash   // Provides information for PREVRANDAO
	SlotNum     uint64         // Provides information for SLOTNUM

	CostPerStateByte uint64 // CostPerByte for new state after EIP-8037
}

// TxContext provides the EVM with information about a transaction.
// All fields can change between transactions.
type TxContext struct {
	// Message information
	Origin     common.Address // Provides information for ORIGIN
	GasPrice   *uint256.Int   // Provides information for GASPRICE (and is used to zero the basefee if NoBaseFee is set)
	BlobHashes []common.Hash  // Provides information for BLOBHASH

	// FrameContext is the transaction-scoped context of an executing
	// EIP-8141 frame transaction. Nil for all other transactions.
	FrameContext *FrameContext
}

// EVM is the Ethereum Virtual Machine base object and provides
// the necessary tools to run a contract on the given state with
// the provided context. It should be noted that any error
// generated through any of the calls should be considered a
// revert-state-and-consume-all-gas operation, no checks on
// specific errors should ever be performed. The interpreter makes
// sure that any errors generated are to be considered faulty code.
//
// The EVM should never be reused and is not thread safe.
type EVM struct {
	// Context provides auxiliary blockchain related information
	Context BlockContext
	TxContext

	// StateDB gives access to the underlying state
	StateDB StateDB

	// table holds the opcode specific handlers
	table *JumpTable

	// frameTable overrides SELFDESTRUCT for all calls of a frame transaction.
	frameTable *JumpTable

	// pureTable holds the handlers of the pure context of a PROOF frame's
	// verifier (EIP-8141), derived from table on first use.
	pureTable *JumpTable

	// depth is the current call stack
	depth int

	// chainConfig contains information about the current chain
	chainConfig *params.ChainConfig

	// chain rules contains the chain rules for the current epoch
	chainRules params.Rules

	// virtual machine configuration options used to initialise the evm
	Config Config

	// abort is used to abort the EVM calling operations
	abort atomic.Bool

	// callGasTemp holds the gas available for the current call. This is needed because the
	// available gas is calculated in gasCall* according to the 63/64 rule and later
	// applied in opCall*.
	callGasTemp uint64

	// precompiles holds the precompiled contracts for the current epoch
	precompiles map[common.Address]PrecompiledContract

	// jumpDests stores results of JUMPDEST analysis.
	jumpDests JumpDestCache

	// precompileCache stores outputs of pure precompile runs, may be nil.
	precompileCache *PrecompileCache

	readOnly   bool             // Whether to throw on stateful modifications
	returnData []byte           // Last CALL's return data for subsequent reuse
	creating   []common.Address // Stack of accounts currently executing initcode (EIP-7851)

	arena *stackArena

	// forceTableLoop is a test-only switch. The differential test sets it so
	// that Run uses the table loop (execTraced) for the whole call tree, which
	// lets the test compare it against the generated dispatch.
	forceTableLoop bool
}

// NewEVM constructs an EVM instance with the supplied block context, state
// database and several configs. It meant to be used throughout the entire
// state transition of a block, with the transaction context switched as
// needed by calling evm.SetTxContext.
func NewEVM(blockCtx BlockContext, statedb StateDB, chainConfig *params.ChainConfig, config Config) *EVM {
	evm := &EVM{
		Context:     blockCtx,
		StateDB:     statedb,
		Config:      config,
		chainConfig: chainConfig,
		chainRules:  chainConfig.Rules(blockCtx.BlockNumber, blockCtx.Random != nil, blockCtx.Time),
		jumpDests:   newMapJumpDests(),
		arena:       newArena(),
	}
	evm.precompiles = *activePrecompiledContracts(evm.chainRules)

	switch {
	case evm.chainRules.IsBogota:
		evm.table = &bogotaInstructionSet
	case evm.chainRules.IsAmsterdam:
		evm.table = &amsterdamInstructionSet
	case evm.chainRules.IsOsaka:
		evm.table = &osakaInstructionSet
	case evm.chainRules.IsPrague:
		evm.table = &pragueInstructionSet
	case evm.chainRules.IsCancun:
		evm.table = &cancunInstructionSet
	case evm.chainRules.IsShanghai:
		evm.table = &shanghaiInstructionSet
	case evm.chainRules.IsMerge:
		evm.table = &mergeInstructionSet
	case evm.chainRules.IsLondon:
		evm.table = &londonInstructionSet
	case evm.chainRules.IsBerlin:
		evm.table = &berlinInstructionSet
	case evm.chainRules.IsIstanbul:
		evm.table = &istanbulInstructionSet
	case evm.chainRules.IsConstantinople:
		evm.table = &constantinopleInstructionSet
	case evm.chainRules.IsByzantium:
		evm.table = &byzantiumInstructionSet
	case evm.chainRules.IsEIP158:
		evm.table = &spuriousDragonInstructionSet
	case evm.chainRules.IsEIP150:
		evm.table = &tangerineWhistleInstructionSet
	case evm.chainRules.IsHomestead:
		evm.table = &homesteadInstructionSet
	default:
		evm.table = &frontierInstructionSet
	}
	var extraEips []int
	if len(evm.Config.ExtraEips) > 0 {
		// Deep-copy jumptable to prevent modification of opcodes in other tables
		evm.table = copyJumpTable(evm.table)
	}
	for _, eip := range evm.Config.ExtraEips {
		if err := EnableEIP(eip, evm.table); err != nil {
			// Disable it, so caller can check if it's activated or not
			log.Error("EIP activation failed", "eip", eip, "error", err)
		} else {
			extraEips = append(extraEips, eip)
		}
	}
	evm.Config.ExtraEips = extraEips
	return evm
}

// SetPrecompiles sets the precompiled contracts for the EVM.
// This method is only used through RPC calls.
// It is not thread-safe.
func (evm *EVM) SetPrecompiles(precompiles PrecompiledContracts) {
	evm.precompiles = precompiles
	// Overridden precompiles no longer match the address keyed result cache.
	evm.precompileCache = nil
}

// SetJumpDestCache configures a shared analysis cache. It is fronted by a
// per-transaction map, so that eviction from the shared cache never causes the
// same code to be re-analysed within a transaction.
func (evm *EVM) SetJumpDestCache(jumpDests JumpDestCache) {
	if jumpDests == nil {
		evm.jumpDests = newMapJumpDests()
		return
	}
	evm.jumpDests = newLayeredJumpDests(jumpDests)
}

// SetPrecompileCache configures the precompile result cache.
func (evm *EVM) SetPrecompileCache(cache *PrecompileCache) {
	evm.precompileCache = cache
}

// SetStateDB configures the state for interaction.
func (evm *EVM) SetStateDB(statedb *state.StateDB) {
	evm.StateDB = statedb
}

// SetTxContext resets the EVM with a new transaction context.
// This is not threadsafe and should only be done very cautiously.
func (evm *EVM) SetTxContext(txCtx TxContext) {
	evm.TxContext = txCtx

	// Reset the per-tx jumpdest map
	if jumpDests, ok := evm.jumpDests.(*layeredJumpDests); ok {
		jumpDests.reset()
	}
}

// Cancel cancels any running EVM operation. This may be called concurrently and
// it's safe to be called multiple times.
func (evm *EVM) Cancel() {
	evm.abort.Store(true)
}

// Release returns some memory allocated by the EVM, should be called after the EVM was used
// for the last time. Not necessary, but an improvement.
func (evm *EVM) Release() {
	returnStack(evm.arena)
}

// Cancelled returns true if Cancel has been called
func (evm *EVM) Cancelled() bool {
	return evm.abort.Load()
}

func isSystemCall(caller common.Address) bool {
	return caller == params.SystemAddress
}

// Call executes the contract associated with the addr with the given input as
// parameters. It also handles any necessary value transfer required and takse
// the necessary steps to create accounts and reverses the state in case of an
// execution error or failed value transfer.
func (evm *EVM) Call(caller common.Address, addr common.Address, input []byte, gas GasBudget, value *uint256.Int) (ret []byte, result GasBudget, err error) {
	// Capture the tracer start/end events in debug mode
	if evm.Config.Tracer != nil {
		evm.captureBegin(evm.depth, CALL, caller, addr, input, gas, value.ToBig())
		defer func(startGas GasBudget) {
			evm.captureEnd(evm.depth, startGas, result, ret, err)
		}(gas)
	}
	// Fail if we're trying to execute above the call depth limit
	if evm.depth > int(params.CallCreateDepth) {
		return nil, gas, ErrDepth
	}
	syscall := isSystemCall(caller) && evm.TxContext.FrameContext == nil

	// Fail if we're trying to transfer more than the available balance.
	if !syscall && !value.IsZero() && !evm.Context.CanTransfer(evm.StateDB, caller, value) {
		return nil, gas, ErrInsufficientBalance
	}
	snapshot := evm.StateDB.Snapshot()
	approvals := evm.TxContext.FrameContext.Snapshot()
	p, isPrecompile := evm.precompile(addr)
	if !evm.StateDB.Exist(addr) {
		if !isPrecompile && evm.chainRules.IsEIP158 && value.IsZero() {
			// Calling a non-existing account, don't do anything.
			return nil, gas, nil
		}
		evm.StateDB.CreateAccount(addr)
	}
	// Perform the value transfer only in non-syscall mode.
	// Calling this is required even for zero-value transfers,
	// to ensure the state clearing mechanism is applied.
	//
	// Zero-value top-level frame calls (EIP-8141) skip the transfer so
	// that the entry point is not touched into the block access list.
	if !syscall {
		if evm.TxContext.FrameContext == nil || evm.depth > 0 || !value.IsZero() {
			evm.Context.Transfer(evm.StateDB, caller, addr, value, &evm.chainRules)
		}
	}

	if isPrecompile {
		ret, gas, err = RunPrecompiledContract(evm.StateDB, p, addr, input, gas, evm.Config.Tracer, evm.chainRules, evm.precompileCache)
	} else {
		// Initialise a new contract and set the code that is to be used by the EVM.
		code := evm.resolveCode(addr)
		if len(code) == 0 {
			ret, err = nil, nil // gas is unchanged
		} else {
			// The contract is a scoped environment for this execution context only.
			contract := NewContract(caller, addr, value, gas, evm.jumpDests)
			contract.IsSystemCall = syscall
			contract.SetCallCode(evm.resolveCodeHash(addr), code)
			ret, err = evm.Run(contract, input, false)
			gas = contract.Gas
		}
	}

	// Calculate the remaining gas at the end of frame
	exitGas := gas.Exit(err)
	if err != nil {
		evm.StateDB.RevertToSnapshot(snapshot)
		evm.TxContext.FrameContext.RestoreSnapshot(approvals)
		evm.traceFrameExit(gas, exitGas, err)
	}
	return ret, exitGas, err
}

// CallCode executes the contract associated with the addr with the given input
// as parameters. It also handles any necessary value transfer required and takes
// the necessary steps to create accounts and reverses the state in case of an
// execution error or failed value transfer.
//
// CallCode differs from Call in the sense that it executes the given address'
// code with the caller as context.
func (evm *EVM) CallCode(caller common.Address, addr common.Address, input []byte, gas GasBudget, value *uint256.Int) (ret []byte, result GasBudget, err error) {
	// Invoke tracer hooks that signal entering/exiting a call frame
	if evm.Config.Tracer != nil {
		evm.captureBegin(evm.depth, CALLCODE, caller, addr, input, gas, value.ToBig())
		defer func(startGas GasBudget) {
			evm.captureEnd(evm.depth, startGas, result, ret, err)
		}(gas)
	}
	// Fail if we're trying to execute above the call depth limit
	if evm.depth > int(params.CallCreateDepth) {
		return nil, gas, ErrDepth
	}
	// Fail if we're trying to transfer more than the available balance
	if !evm.Context.CanTransfer(evm.StateDB, caller, value) {
		return nil, gas, ErrInsufficientBalance
	}
	snapshot := evm.StateDB.Snapshot()
	approvals := evm.TxContext.FrameContext.Snapshot()

	// It is allowed to call precompiles, even via delegatecall
	if p, isPrecompile := evm.precompile(addr); isPrecompile {
		ret, gas, err = RunPrecompiledContract(evm.StateDB, p, addr, input, gas, evm.Config.Tracer, evm.chainRules, evm.precompileCache)
	} else {
		// Initialise a new contract and set the code that is to be used by the EVM.
		// The contract is a scoped environment for this execution context only.
		contract := NewContract(caller, caller, value, gas, evm.jumpDests)
		contract.SetCallCode(evm.resolveCodeHash(addr), evm.resolveCode(addr))
		ret, err = evm.Run(contract, input, false)
		gas = contract.Gas
	}

	// Calculate the remaining gas at the end of frame
	exitGas := gas.Exit(err)
	if err != nil {
		evm.StateDB.RevertToSnapshot(snapshot)
		evm.TxContext.FrameContext.RestoreSnapshot(approvals)
		evm.traceFrameExit(gas, exitGas, err)
	}
	return ret, exitGas, err
}

// DelegateCall executes the contract associated with the addr with the given input
// as parameters. It reverses the state in case of an execution error.
//
// DelegateCall differs from CallCode in the sense that it executes the given address'
// code with the caller as context and the caller is set to the caller of the caller.
func (evm *EVM) DelegateCall(originCaller common.Address, caller common.Address, addr common.Address, input []byte, gas GasBudget, value *uint256.Int) (ret []byte, result GasBudget, err error) {
	// Invoke tracer hooks that signal entering/exiting a call frame
	if evm.Config.Tracer != nil {
		// DELEGATECALL inherits value from parent call
		evm.captureBegin(evm.depth, DELEGATECALL, caller, addr, input, gas, value.ToBig())
		defer func(startGas GasBudget) {
			evm.captureEnd(evm.depth, startGas, result, ret, err)
		}(gas)
	}
	// Fail if we're trying to execute above the call depth limit
	if evm.depth > int(params.CallCreateDepth) {
		return nil, gas, ErrDepth
	}
	snapshot := evm.StateDB.Snapshot()
	approvals := evm.TxContext.FrameContext.Snapshot()

	// It is allowed to call precompiles, even via delegatecall
	if p, isPrecompile := evm.precompile(addr); isPrecompile {
		ret, gas, err = RunPrecompiledContract(evm.StateDB, p, addr, input, gas, evm.Config.Tracer, evm.chainRules, evm.precompileCache)
	} else {
		contract := NewContract(originCaller, caller, value, gas, evm.jumpDests)
		contract.SetCallCode(evm.resolveCodeHash(addr), evm.resolveCode(addr))
		ret, err = evm.Run(contract, input, false)
		gas = contract.Gas
	}

	// Calculate the remaining gas at the end of frame
	exitGas := gas.Exit(err)
	if err != nil {
		evm.StateDB.RevertToSnapshot(snapshot)
		evm.TxContext.FrameContext.RestoreSnapshot(approvals)
		evm.traceFrameExit(gas, exitGas, err)
	}
	return ret, exitGas, err
}

// StaticCall executes the contract associated with the addr with the given input
// as parameters while disallowing any modifications to the state during the call.
// Opcodes that attempt to perform such modifications will result in exceptions
// instead of performing the modifications.
func (evm *EVM) StaticCall(caller common.Address, addr common.Address, input []byte, gas GasBudget) (ret []byte, result GasBudget, err error) {
	// Invoke tracer hooks that signal entering/exiting a call frame
	if evm.Config.Tracer != nil {
		evm.captureBegin(evm.depth, STATICCALL, caller, addr, input, gas, nil)
		defer func(startGas GasBudget) {
			evm.captureEnd(evm.depth, startGas, result, ret, err)
		}(gas)
	}
	// Fail if we're trying to execute above the call depth limit
	if evm.depth > int(params.CallCreateDepth) {
		return nil, gas, ErrDepth
	}
	// We take a snapshot here. This is a bit counter-intuitive, and could probably be skipped.
	// However, even a staticcall is considered a 'touch'. On mainnet, static calls were introduced
	// after all empty accounts were deleted, so this is not required. However, if we omit this,
	// then certain tests start failing; stRevertTest/RevertPrecompiledTouchExactOOG.json.
	// We could change this, but for now it's left for legacy reasons
	snapshot := evm.StateDB.Snapshot()
	approvals := evm.TxContext.FrameContext.Snapshot()

	// We do an AddBalance of zero here, just in order to trigger a touch.
	// This doesn't matter on Mainnet, where all empties are gone at the time of Byzantium,
	// but is the correct thing to do and matters on other networks, in tests, and potential
	// future scenarios
	evm.StateDB.AddBalance(addr, new(uint256.Int), tracing.BalanceChangeTouchAccount)

	if p, isPrecompile := evm.precompile(addr); isPrecompile {
		ret, gas, err = RunPrecompiledContract(evm.StateDB, p, addr, input, gas, evm.Config.Tracer, evm.chainRules, evm.precompileCache)
	} else {
		contract := NewContract(caller, addr, new(uint256.Int), gas, evm.jumpDests)
		contract.SetCallCode(evm.resolveCodeHash(addr), evm.resolveCode(addr))
		ret, err = evm.Run(contract, input, true)
		gas = contract.Gas
	}

	// Calculate the remaining gas at the end of frame
	exitGas := gas.Exit(err)
	if err != nil {
		evm.StateDB.RevertToSnapshot(snapshot)
		evm.TxContext.FrameContext.RestoreSnapshot(approvals)
		evm.traceFrameExit(gas, exitGas, err)
	}
	return ret, exitGas, err
}

// traceFrameExit reports the budget change a failing frame applies on its way out:
// a halt burns the gas left, a revert refills the state-gas its rolled back state
// creations had paid for. Pre-EIP-8037 a revert moves nothing and stays silent.
func (evm *EVM) traceFrameExit(gas, exitGas GasBudget, err error) {
	if !evm.Config.Tracer.HasGasHook() {
		return
	}
	if err != ErrExecutionReverted {
		evm.Config.Tracer.EmitGasChange(gas.AsTracing(), exitGas.AsTracing(), tracing.GasChangeCallFailedExecution)
	} else if gas != exitGas {
		evm.Config.Tracer.EmitGasChange(gas.AsTracing(), exitGas.AsTracing(), tracing.GasChangeRefundRevertedState)
	}
}

// createFramePreCheck the precondition before executing the contract deployment,
// halts the create frame if fails with any check below.
func (evm *EVM) createFramePreCheck(caller common.Address, value *uint256.Int) error {
	if evm.depth > int(params.CallCreateDepth) {
		return ErrDepth
	}
	if !evm.Context.CanTransfer(evm.StateDB, caller, value) {
		return ErrInsufficientBalance
	}
	nonce := evm.StateDB.GetNonce(caller)
	if nonce+1 < nonce {
		return ErrNonceUintOverflow
	}
	return nil
}

// pendingAccountCreation returns the account-creation state gas the CREATE or
// CREATE2 about to run will charge, for the opcode hook, which fires before the
// opcode executes. The destination is read under the same conditions as in
// opCreate*, after the opcode's gas is charged and the precheck passed, so the
// block access list records the same access whether tracing or not.
func (evm *EVM) pendingAccountCreation(op OpCode, scope *ScopeContext) uint64 {
	if !evm.chainRules.IsAmsterdam {
		return 0
	}
	var (
		stack  = scope.Stack
		caller = scope.Contract.Address()
	)
	if evm.createFramePreCheck(caller, stack.peek()) != nil {
		return 0
	}
	var address common.Address
	if op == CREATE {
		address = crypto.CreateAddress(caller, evm.StateDB.GetNonce(caller))
	} else {
		// Memory is expanded after the hook, so the initcode may extend past
		// it; the missing tail reads as zeros.
		var (
			offset, size = stack.back(1).Uint64(), stack.back(2).Uint64()
			initcode     []byte
		)
		if end := offset + size; end <= uint64(scope.Memory.Len()) {
			initcode = scope.Memory.GetPtr(offset, size)
		} else {
			initcode = make([]byte, size)
			if offset < uint64(scope.Memory.Len()) {
				copy(initcode, scope.Memory.GetPtr(offset, uint64(scope.Memory.Len())-offset))
			}
		}
		address = crypto.CreateAddress2(caller, stack.back(3).Bytes32(), crypto.Keccak256(initcode))
	}
	if !evm.StateDB.Empty(address) {
		return 0
	}
	return params.AccountCreationSize * evm.Context.CostPerStateByte
}

// chargeAccountCreation runs the create-frame precheck and charges the
// account-creation state gas since Amsterdam, before the 63/64ths split.
//
// The charge only applies if the destination is empty, skipping pre-funded
// deployment destinations. Note, a destination colliding on storage alone
// (zero nonce, zero balance, empty code) is still empty and is charged.
//
// If halt is true, the caller must terminate with the returned error:
//   - a failed precheck halts the create frame only and parent frame continues,
//   - an insufficient charge halts the parent frame with ErrOutOfGas.
func (evm *EVM) chargeAccountCreation(scope *ScopeContext, contractAddr common.Address, value *uint256.Int) (charged, halt bool, err error) {
	if !evm.chainRules.IsAmsterdam {
		return false, false, nil
	}
	if err := evm.createFramePreCheck(scope.Contract.Address(), value); err != nil {
		scope.Stack.get().Clear()
		evm.returnData = nil
		return false, true, nil
	}
	if !evm.StateDB.Empty(contractAddr) {
		return false, false, nil
	}
	cost := params.AccountCreationSize * evm.Context.CostPerStateByte
	if !scope.Contract.chargeState(cost, evm.Config.Tracer, tracing.GasChangeAccountCreation) {
		return false, true, ErrOutOfGas
	}
	return true, false, nil
}

// create creates a new contract using code as deployment code.
func (evm *EVM) create(caller common.Address, code []byte, gas GasBudget, value *uint256.Int, address common.Address, typ OpCode) (ret []byte, createAddress common.Address, result GasBudget, err error) {
	// Since Amsterdam, the precheck has been folded into the parent frame
	// due to account-creation determination, so skip the duplicate check here.
	if !evm.chainRules.IsAmsterdam {
		err = evm.createFramePreCheck(caller, value)
	}
	if evm.Config.Tracer != nil {
		evm.captureBegin(evm.depth, typ, caller, address, code, gas, value.ToBig())
		defer func(startGas GasBudget) {
			evm.captureEnd(evm.depth, startGas, result, ret, err)
		}(gas)
	}
	if err != nil {
		return nil, common.Address{}, gas, err
	}
	// Increment the caller's nonce after passing all validations
	evm.StateDB.SetNonce(caller, evm.StateDB.GetNonce(caller)+1, tracing.NonceChangeContractCreator)

	// We add this to the access list _before_ taking a snapshot. Even if the
	// creation fails, the access-list change should not be rolled back.
	if evm.chainRules.IsEIP2929 {
		evm.StateDB.AddAddressToAccessList(address)
	}
	// Ensure there's no existing contract already at the designated address.
	// Account is regarded as existent if either of these conditions is met:
	// - the nonce is non-zero
	// - the code is non-empty
	contractHash := evm.StateDB.GetCodeHash(address)
	if evm.StateDB.GetNonce(address) != 0 ||
		(contractHash != (common.Hash{}) && contractHash != types.EmptyCodeHash) { // non-empty code
		halt := gas.ExitHalt()
		if evm.Config.Tracer.HasGasHook() {
			evm.Config.Tracer.EmitGasChange(gas.AsTracing(), halt.AsTracing(), tracing.GasChangeCallFailedExecution)
		}
		// EIP-8037 collision rule: the state reservoir is fully preserved on
		// address collision while execution gas is burnt.
		return nil, common.Address{}, halt, ErrContractAddressCollision
	}
	// Create a new account on the state only if the object was not present.
	// It might be possible the contract code is deployed to a pre-existent
	// account with non-zero balance.
	snapshot := evm.StateDB.Snapshot()
	approvals := evm.TxContext.FrameContext.Snapshot()
	if !evm.StateDB.Exist(address) {
		evm.StateDB.CreateAccount(address)
	}
	// CreateContract means that regardless of whether the account previously existed
	// in the state trie or not, it _now_ becomes created as a _contract_ account.
	// This is performed _prior_ to executing the initcode,  since the initcode
	// acts inside that account.
	evm.StateDB.CreateContract(address)

	if evm.chainRules.IsEIP158 {
		evm.StateDB.SetNonce(address, 1, tracing.NonceChangeNewContract)
	}
	evm.Context.Transfer(evm.StateDB, caller, address, value, &evm.chainRules)

	// Initialise a new contract and set the code that is to be used by the EVM.
	// The contract is a scoped environment for this execution context only.
	contract := NewContract(caller, address, value, gas, evm.jumpDests)

	// Explicitly set the code to a null hash to prevent caching of jump analysis
	// for the initialization code.
	contract.SetCallCode(common.Hash{}, code)
	contract.IsDeployment = true

	ret, err = evm.initNewContract(contract, address)

	// Special case: ErrCodeStoreOutOfGas pre-Homestead does NOT roll back
	// state and gas is preserved (i.e., treated as success).
	if err != nil && (evm.chainRules.IsHomestead || err != ErrCodeStoreOutOfGas) {
		evm.StateDB.RevertToSnapshot(snapshot)
		evm.TxContext.FrameContext.RestoreSnapshot(approvals)

		exit := contract.Gas.Exit(err)
		evm.traceFrameExit(contract.Gas, exit, err)
		return ret, address, exit, err
	}
	// Either success, or pre-Homestead ErrCodeStoreOutOfGas (gas preserved).
	// Both packaged as a success-form GasBudget.
	return ret, address, contract.Gas.ExitSuccess(), err
}

// isCreating reports whether addr's initcode is currently executing.
func (evm *EVM) isCreating(addr common.Address) bool {
	return slices.Contains(evm.creating, addr)
}

// initNewContract runs a new contract's creation code, performs checks on the
// resulting code that is to be deployed, and consumes necessary gas.
func (evm *EVM) initNewContract(contract *Contract, address common.Address) ([]byte, error) {
	evm.creating = append(evm.creating, address)
	defer func() {
		evm.creating = evm.creating[:len(evm.creating)-1]
	}()

	ret, err := evm.Run(contract, nil, false)
	if err != nil {
		return ret, err
	}
	// EIP-7851: if initcode recorded a pending delegation for the account
	// being created, deposit that indicator instead of returned code.
	// Returning non-empty data alongside a pending indicator halts creation.
	pending := evm.StateDB.GetPendingDelegation(address)
	code := ret
	if pending != (common.Address{}) {
		if len(ret) > 0 {
			return ret, ErrInvalidCode
		}
		code = types.AddressToEIP7851Delegation(pending)
	} else if len(ret) >= 1 && ret[0] == 0xEF && evm.chainRules.IsLondon {
		// Check prefix before gas calculation.
		// Reject code starting with 0xEF if EIP-3541 is enabled.
		return ret, ErrInvalidCode
	}
	if evm.chainRules.IsAmsterdam {
		// Check max code size BEFORE charging gas so over-max code
		// does not consume state gas (which would inflate tx_state).
		if err := CheckMaxCodeSize(&evm.chainRules, uint64(len(code))); err != nil {
			return ret, err
		}
		// Charge execution gas (hash cost) before state gas.
		executionCost := toWordSize(uint64(len(code))) * params.Keccak256WordGas
		if !contract.chargeExecution(executionCost, evm.Config.Tracer, tracing.GasChangeCallCodeStorage) {
			return ret, ErrCodeStoreOutOfGas
		}
		// Charge state gas (code-deposit) afterwards.
		stateCost := uint64(len(code)) * evm.Context.CostPerStateByte
		if !contract.chargeState(stateCost, evm.Config.Tracer, tracing.GasChangeCallCodeStorage) {
			return ret, ErrCodeStoreOutOfGas
		}
	} else {
		createDataCost := uint64(len(code)) * params.CreateDataGas
		if !contract.chargeExecution(createDataCost, evm.Config.Tracer, tracing.GasChangeCallCodeStorage) {
			return ret, ErrCodeStoreOutOfGas
		}
		if err := CheckMaxCodeSize(&evm.chainRules, uint64(len(code))); err != nil {
			return ret, err
		}
	}
	if len(code) > 0 {
		evm.StateDB.SetCode(address, code, tracing.CodeChangeContractCreation)
	}
	if pending != (common.Address{}) {
		evm.StateDB.SetPendingDelegation(address, common.Address{})
	}
	return code, nil
}

// Create creates a new contract using code as deployment code.
func (evm *EVM) Create(caller common.Address, code []byte, gas GasBudget, value *uint256.Int) (ret []byte, contractAddr common.Address, result GasBudget, err error) {
	contractAddr = crypto.CreateAddress(caller, evm.StateDB.GetNonce(caller))
	return evm.create(caller, code, gas, value, contractAddr, CREATE)
}

// Create2 creates a new contract using code as deployment code.
//
// The different between Create2 with Create is Create2 uses keccak256(0xff ++ msg.sender ++ salt ++ keccak256(init_code))[12:]
// instead of the usual sender-and-nonce-hash as the address where the contract is initialized at.
func (evm *EVM) Create2(caller common.Address, code []byte, gas GasBudget, endowment *uint256.Int, salt *uint256.Int) (ret []byte, contractAddr common.Address, result GasBudget, err error) {
	inithash := crypto.Keccak256Hash(code)
	contractAddr = crypto.CreateAddress2(caller, salt.Bytes32(), inithash[:])
	return evm.create(caller, code, gas, endowment, contractAddr, CREATE2)
}

// resolveCode returns the code associated with the account. It follows
// EIP-7702 delegations from Prague and EIP-7851 delegations from Bogota.
func (evm *EVM) resolveCode(addr common.Address) []byte {
	code := evm.StateDB.GetCode(addr)
	if !evm.chainRules.IsPrague {
		return code
	}
	if target, ok := types.ParseDelegationForFork(code, evm.chainRules.IsBogota); ok {
		// A delegation to a precompile or protocol verifier resolves to empty
		// code even if code sits at that address (EIP-7702, EIP-8141).
		if _, isPrecompile := evm.precompile(target); isPrecompile || evm.IsProtocolVerifier(target) {
			return nil
		}
		// Note we only follow one level of delegation.
		return evm.StateDB.GetCode(target)
	}
	return code
}

// resolveCodeHash returns the code hash associated with the provided address.
// After Prague, it can also resolve code hash of the account pointed to by a
// delegation designator. Although this is not accessible in the EVM it is used
// internally to associate jumpdest analysis to code.
func (evm *EVM) resolveCodeHash(addr common.Address) common.Hash {
	if evm.chainRules.IsPrague {
		code := evm.StateDB.GetCode(addr)
		if target, ok := types.ParseDelegationForFork(code, evm.chainRules.IsBogota); ok {
			if _, isPrecompile := evm.precompile(target); isPrecompile || evm.IsProtocolVerifier(target) {
				return types.EmptyCodeHash
			}
			// Note we only follow one level of delegation.
			return evm.StateDB.GetCodeHash(target)
		}
	}
	return evm.StateDB.GetCodeHash(addr)
}

// ChainConfig returns the environment's chain configuration
func (evm *EVM) ChainConfig() *params.ChainConfig { return evm.chainConfig }

func (evm *EVM) captureBegin(depth int, typ OpCode, from common.Address, to common.Address, input []byte, startGas GasBudget, value *big.Int) {
	tracer := evm.Config.Tracer
	tracer.EmitEnter(depth, byte(typ), from, to, input, startGas.AsTracing(), value)
	if tracer.HasGasHook() {
		tracer.EmitGasChange(tracing.Gas{}, startGas.AsTracing(), tracing.GasChangeCallInitialBalance)
	}
}

func (evm *EVM) captureEnd(depth int, startGas GasBudget, leftOverGas GasBudget, ret []byte, err error) {
	tracer := evm.Config.Tracer
	if !leftOverGas.IsZero() && tracer.HasGasHook() {
		tracer.EmitGasChange(leftOverGas.AsTracing(), tracing.Gas{}, tracing.GasChangeCallLeftOverReturned)
	}
	var reverted bool
	if err != nil {
		reverted = true
	}
	if !evm.chainRules.IsHomestead && errors.Is(err, ErrCodeStoreOutOfGas) {
		reverted = false
	}
	usage := tracing.FrameGasUsage{
		Execution: leftOverGas.UsedExecutionGas,
		State:     leftOverGas.UsedStateGas,
	}
	tracer.EmitExit(depth, ret, startGas.AsTracing(), leftOverGas.AsTracing(), usage, VMErrorFromErr(err), reverted)
}

// GetVMContext provides context about the block being executed as well as state
// to the tracers.
func (evm *EVM) GetVMContext() *tracing.VMContext {
	// Tracers are handed a view of the state whose reads leave no trace in the
	// execution, e.g. in the block-level access list.
	var statedb tracing.StateDB
	if evm.StateDB != nil {
		statedb = state.NewTracerView(evm.StateDB)
	}
	return &tracing.VMContext{
		Coinbase:    evm.Context.Coinbase,
		BlockNumber: evm.Context.BlockNumber,
		Time:        evm.Context.Time,
		Random:      evm.Context.Random,
		BaseFee:     evm.Context.BaseFee,
		Rules:       evm.chainRules,
		StateDB:     statedb,
	}
}

// GetRules returns the chain rules used throughout the EVM execution.
func (evm *EVM) GetRules() params.Rules {
	return evm.chainRules
}
