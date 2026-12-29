// Copyright 2024 The go-ethereum Authors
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

// Package tracing defines hooks for 'live tracing' of block processing and transaction
// execution. Here we define the low-level [Hooks] object that carries hooks which are
// invoked by the go-ethereum core at various points in the state transition.
//
// To create a tracer that can be invoked with Geth, you need to register it using
// [github.com/ethereum/go-ethereum/eth/tracers.LiveDirectory.Register].
//
// See https://geth.ethereum.org/docs/developers/evm-tracing/live-tracing for a tutorial.
package tracing

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie/trienode"
	"github.com/holiman/uint256"
)

// OpContext provides the context at which the opcode is being
// executed in, including the memory, stack and various contract-level information.
type OpContext interface {
	MemoryData() []byte
	StackData() []uint256.Int
	Caller() common.Address
	Address() common.Address
	CallValue() *uint256.Int
	CallInput() []byte
	ContractCode() []byte

	// RefundBeforeOpcode returns the transaction refund counter before metering
	// the opcode.
	RefundBeforeOpcode() uint64
}

// StateDB gives tracers access to the whole state.
type StateDB interface {
	GetBalance(common.Address) *uint256.Int
	GetNonce(common.Address) uint64
	GetCode(common.Address) []byte
	GetCodeHash(common.Address) common.Hash
	GetState(common.Address, common.Hash) common.Hash
	GetTransientState(common.Address, common.Hash) common.Hash
	Exist(common.Address) bool
	GetRefund() uint64
}

// VMContext provides the context for the EVM execution.
type VMContext struct {
	Coinbase    common.Address
	BlockNumber *big.Int
	Time        uint64
	Random      *common.Hash
	BaseFee     *big.Int

	// Rules are the chain rules in effect for the execution.
	Rules params.Rules

	// StateDB provides read access to the state being executed on.
	StateDB StateDB
}

// BlockEvent is emitted upon tracing an incoming block.
// It contains the block as well as consensus related information.
type BlockEvent struct {
	Block     *types.Block
	Finalized *types.Header
	Safe      *types.Header
}

// StateUpdate represents the state mutations resulting from block execution.
// It provides access to account changes, storage changes, and contract code
// deployments with both previous and new values.
type StateUpdate struct {
	OriginRoot  common.Hash // State root before the update
	Root        common.Hash // State root after the update
	BlockNumber uint64

	// AccountChanges contains all account state changes keyed by address.
	AccountChanges map[common.Address]*AccountChange

	// StorageChanges contains all storage slot changes keyed by address and storage slot key.
	StorageChanges map[common.Address]map[common.Hash]*StorageChange

	// CodeChanges contains all contract code changes keyed by address.
	CodeChanges map[common.Address]*CodeChange

	// TrieChanges contains trie node mutations keyed by address hash and trie node path.
	TrieChanges map[common.Hash]map[string]*TrieNodeChange
}

// AccountChange represents a change to an account's state.
type AccountChange struct {
	Prev *types.StateAccount // nil if account was created
	New  *types.StateAccount // nil if account was deleted
}

// StorageChange represents a change to a storage slot.
type StorageChange struct {
	Prev common.Hash // previous value (zero if slot was created)
	New  common.Hash // new value (zero if slot was deleted)
}

type ContractCode struct {
	Hash   common.Hash
	Code   []byte
	Exists bool // true if the code was existent
}

// CodeChange represents a change in contract code of an account.
type CodeChange struct {
	Prev *ContractCode // nil if no code existed before
	New  *ContractCode
}

type TrieNodeChange struct {
	Prev *trienode.Node
	New  *trienode.Node
}

type (
	/*
		- VM events -
	*/

	// TxStartHook is called before the execution of a transaction starts.
	// Call simulations don't come with a valid signature. `from` field
	// to be used for address of the caller.
	TxStartHook = func(vm *VMContext, tx *types.Transaction, from common.Address)

	// TxEndHook is called after the execution of a transaction ends.
	TxEndHook = func(receipt *types.Receipt, err error)

	// TxEndHookV2 is the multi-dimensional successor to TxEndHook. usage is the
	// transaction's EIP-8037 gas settlement; it is nil before Amsterdam, when the
	// transaction failed validation, and when the caller executed a message
	// without settling it as a transaction. If both hooks are set, only V2 is
	// invoked; register at most one.
	TxEndHookV2 = func(receipt *types.Receipt, usage *TxGasUsage, err error)

	// EnterHook is invoked when the processing of a message starts.
	//
	// Take note that EnterHook, when in the context of a live tracer, can be invoked
	// outside of the `OnTxStart` and `OnTxEnd` hooks when dealing with system calls,
	// see [OnSystemCallStartHook] and [OnSystemCallEndHook] for more information.
	EnterHook = func(depth int, typ byte, from common.Address, to common.Address, input []byte, gas uint64, value *big.Int)

	// ExitHook is invoked when the processing of a message ends.
	// `revert` is true when there was an error during the execution.
	// Exceptionally, before the homestead hardfork a contract creation that
	// ran out of gas when attempting to persist the code to database did not
	// count as a call failure and did not cause a revert of the call. This will
	// be indicated by `reverted == false` and `err == ErrCodeStoreOutOfGas`.
	//
	// Take note that ExitHook, when in the context of a live tracer, can be invoked
	// outside of the `OnTxStart` and `OnTxEnd` hooks when dealing with system calls,
	// see [OnSystemCallStartHook] and [OnSystemCallEndHook] for more information.
	ExitHook = func(depth int, output []byte, gasUsed uint64, err error, reverted bool)

	// EnterHookV2 is the multi-dimensional successor to EnterHook: gas is the
	// frame's complete entry budget rather than its execution dimension alone.
	// Pre-Amsterdam the State field is always zero. If both hooks are set, only
	// V2 is invoked; register at most one.
	EnterHookV2 = func(depth int, typ byte, from common.Address, to common.Address, input []byte, gas Gas, value *big.Int)

	// ExitHookV2 is the multi-dimensional successor to ExitHook. It reports the
	// remaining frame budget and the EVM's frame gas usage after exit accounting.
	// Usage is zero for synthetic exits, such as SELFDESTRUCT and a transaction
	// that runs out of gas before entering its root frame. If both hooks are set,
	// only V2 is invoked; register at most one.
	ExitHookV2 = func(depth int, output []byte, gasLeft Gas, usage FrameGasUsage, err error, reverted bool)

	// OpcodeHook is invoked just prior to the execution of an opcode.
	// If err is non-nil, cost is zero.
	OpcodeHook = func(pc uint64, op byte, gas, cost uint64, scope OpContext, rData []byte, depth int, err error)

	// FaultHook is invoked on an exceptional halt during the execution of an opcode.
	// Cost is zero; a preceding OpcodeHook may already have reported the computed cost.
	FaultHook = func(pc uint64, op byte, gas, cost uint64, scope OpContext, depth int, err error)

	// OpcodeHookV2 is the multi-dimensional successor to OpcodeHook: gas is the
	// budget before the opcode and cost its two-dimensional cost. If both hooks
	// are set, only V2 is invoked; register at most one.
	// If err is non-nil, cost is empty, matching OpcodeHook's zero cost.
	OpcodeHookV2 = func(pc uint64, op byte, gas Gas, cost OpCost, scope OpContext, rData []byte, depth int, err error)

	// FaultHookV2 is the multi-dimensional successor to FaultHook. See OpcodeHookV2
	// for how the two dimensions relate. Cost is always empty.
	FaultHookV2 = func(pc uint64, op byte, gas Gas, cost OpCost, scope OpContext, depth int, err error)

	// GasChangeHook reports changes to the execution gas. Tracers
	// that don't need the EIP-8037 (Amsterdam) state-access dimension can
	// implement only this hook; it fires unchanged across the fork. If both
	// this and GasChangeHookV2 are set, only V2 is invoked; implement exactly
	// one to avoid double-counting.
	GasChangeHook = func(old, new uint64, reason GasChangeReason)

	// GasChangeHookV2 is the multi-dimensional successor to GasChangeHook,
	// invoked when any gas dimension changes and exposing the EIP-8037
	// (Amsterdam) state-access dimension alongside the execution one. The
	// non-changing dimension is passed through unchanged in both `old` and
	// `new`, so consumers always see the complete gas vector. Pre-Amsterdam
	// the State field is always zero, making a V2-only tracer behave exactly
	// like a V1 one. If both hooks are set, only V2 is invoked; register at
	// most one to avoid double-counting.
	GasChangeHookV2 = func(old, new Gas, reason GasChangeReason)

	/*
		- Chain events -
	*/

	// BlockchainInitHook is called when the blockchain is initialized.
	BlockchainInitHook = func(chainConfig *params.ChainConfig)

	// CloseHook is called when the blockchain closes.
	CloseHook = func()

	// BlockStartHook is called before executing `block`.
	// `td` is the total difficulty prior to `block`.
	BlockStartHook = func(event BlockEvent)

	// BlockEndHook is called after executing a block.
	BlockEndHook = func(err error)

	// SkippedBlockHook indicates a block was skipped during processing
	// due to it being known previously. This can happen e.g. when recovering
	// from a crash.
	SkippedBlockHook = func(event BlockEvent)

	// GenesisBlockHook is called when the genesis block is being processed.
	GenesisBlockHook = func(genesis *types.Block, alloc types.GenesisAlloc)

	// OnSystemCallStartHook is called when a system call is about to be executed.
	//
	// After this hook, the EVM call tracing will happened as usual so you will
	// receive a `OnEnter/OnExit` as well as state hooks between this hook and the
	// `OnSystemCallEndHook`.
	//
	// Note that system call happens outside normal transaction execution, so the
	// `OnTxStart/OnTxEnd` hooks will not be invoked.
	OnSystemCallStartHook = func()

	// OnSystemCallStartHookV2 is called when a system call is about to be executed. Refer
	// to `OnSystemCallStartHook` for more information.
	OnSystemCallStartHookV2 = func(vm *VMContext)

	// OnSystemCallEndHook is called when a system call has finished executing. Today,
	// this hook is invoked when the EIP-4788 system call is about to be executed to set the
	// beacon block root.
	OnSystemCallEndHook = func()

	// StateUpdateHook is called after state is committed for a block.
	// It provides access to the complete state mutations including account changes,
	// storage changes, trie node mutations, and contract code deployments.
	StateUpdateHook = func(update *StateUpdate)

	/*
		- State events -
	*/

	// BalanceChangeHook is called when the balance of an account changes.
	BalanceChangeHook = func(addr common.Address, prev, new *big.Int, reason BalanceChangeReason)

	// NonceChangeHook is called when the nonce of an account changes.
	NonceChangeHook = func(addr common.Address, prev, new uint64)

	// NonceChangeHookV2 is called when the nonce of an account changes.
	NonceChangeHookV2 = func(addr common.Address, prev, new uint64, reason NonceChangeReason)

	// CodeChangeHook is called when the code of an account changes.
	CodeChangeHook = func(addr common.Address, prevCodeHash common.Hash, prevCode []byte, codeHash common.Hash, code []byte)

	// CodeChangeHookV2 is called when the code of an account changes.
	CodeChangeHookV2 = func(addr common.Address, prevCodeHash common.Hash, prevCode []byte, codeHash common.Hash, code []byte, reason CodeChangeReason)

	// StorageChangeHook is called when the storage of an account changes.
	StorageChangeHook = func(addr common.Address, slot common.Hash, prev, new common.Hash)

	// LogHook is called when a log is emitted.
	LogHook = func(log *types.Log)

	// BlockHashReadHook is called when EVM reads the blockhash of a block.
	BlockHashReadHook = func(blockNumber uint64, hash common.Hash)
)

type Hooks struct {
	// VM events
	OnTxStart     TxStartHook
	OnTxEnd       TxEndHook
	OnTxEndV2     TxEndHookV2
	OnEnter       EnterHook
	OnEnterV2     EnterHookV2
	OnExit        ExitHook
	OnExitV2      ExitHookV2
	OnOpcode      OpcodeHook
	OnOpcodeV2    OpcodeHookV2
	OnFault       FaultHook
	OnFaultV2     FaultHookV2
	OnGasChange   GasChangeHook
	OnGasChangeV2 GasChangeHookV2

	// Chain events
	OnBlockchainInit    BlockchainInitHook
	OnClose             CloseHook
	OnBlockStart        BlockStartHook
	OnBlockEnd          BlockEndHook
	OnSkippedBlock      SkippedBlockHook
	OnGenesisBlock      GenesisBlockHook
	OnSystemCallStart   OnSystemCallStartHook
	OnSystemCallStartV2 OnSystemCallStartHookV2
	OnSystemCallEnd     OnSystemCallEndHook
	OnStateUpdate       StateUpdateHook

	// State events
	OnBalanceChange BalanceChangeHook
	OnNonceChange   NonceChangeHook
	OnNonceChangeV2 NonceChangeHookV2
	OnCodeChange    CodeChangeHook
	OnCodeChangeV2  CodeChangeHookV2
	OnStorageChange StorageChangeHook
	OnLog           LogHook

	// Block hash read
	OnBlockHashRead BlockHashReadHook
}

// HasTxEndHook reports whether a transaction-end hook is registered.
func (h *Hooks) HasTxEndHook() bool {
	return h != nil && (h.OnTxEndV2 != nil || h.OnTxEnd != nil)
}

// EmitTxEnd dispatches a transaction-end event, preferring the multi-dimensional
// hook. The single-dimensional one receives the receipt alone.
func (h *Hooks) EmitTxEnd(receipt *types.Receipt, usage *TxGasUsage, err error) {
	if h == nil {
		return
	}
	if h.OnTxEndV2 != nil {
		h.OnTxEndV2(receipt, usage, err)
		return
	}
	if h.OnTxEnd != nil {
		h.OnTxEnd(receipt, err)
	}
}

// EmitSystemCallStart dispatches a system call start, preferring the hook that
// receives the VM context.
func (h *Hooks) EmitSystemCallStart(vm *VMContext) {
	if h == nil {
		return
	}
	if h.OnSystemCallStartV2 != nil {
		h.OnSystemCallStartV2(vm)
		return
	}
	if h.OnSystemCallStart != nil {
		h.OnSystemCallStart()
	}
}

// EmitSystemCallEnd dispatches a system call end.
func (h *Hooks) EmitSystemCallEnd() {
	if h != nil && h.OnSystemCallEnd != nil {
		h.OnSystemCallEnd()
	}
}

// HasGasHook reports whether any gas-change hook is registered. Call sites
// should use this to short-circuit before constructing the Gas / GasBudget
// arguments to EmitGasChange when tracing is off — the dispatch is otherwise
// always paid the cost of evaluating those args.
func (h *Hooks) HasGasHook() bool {
	return h != nil && (h.OnGasChangeV2 != nil || h.OnGasChange != nil)
}

// EmitGasChange dispatches a gas change event to the registered hooks. If the
// multi-dimensional OnGasChangeV2 hook is set it is invoked with the full Gas
// vectors; otherwise the single-dimensional OnGasChange hook is invoked with
// the execution-gas dimension only. The call is a no-op when the receiver is
// nil, when neither hook is registered, or when the reason is GasChangeIgnored.
//
// Call sites SHOULD use this helper instead of invoking the hooks directly so
// that both variants stay consistent across the Amsterdam fork boundary.
func (h *Hooks) EmitGasChange(old, new Gas, reason GasChangeReason) {
	if h == nil || reason == GasChangeIgnored {
		return
	}
	if h.OnGasChangeV2 != nil {
		h.OnGasChangeV2(old, new, reason)
		return
	}
	if h.OnGasChange != nil {
		h.OnGasChange(old.Execution, new.Execution, reason)
	}
}

// EmitEnter dispatches a frame-entry event, preferring the multi-dimensional
// hook and falling back to the execution dimension for the single-dimensional one.
func (h *Hooks) EmitEnter(depth int, typ byte, from common.Address, to common.Address, input []byte, gas Gas, value *big.Int) {
	if h == nil {
		return
	}
	if h.OnEnterV2 != nil {
		h.OnEnterV2(depth, typ, from, to, input, gas, value)
		return
	}
	if h.OnEnter != nil {
		h.OnEnter(depth, typ, from, to, input, gas.Execution, value)
	}
}

// EmitExit dispatches a frame-exit event. The multi-dimensional hook receives the
// leftover budget and frame usage. The single-dimensional hook receives the
// decrease in the execution balance, derived from the entry budget.
func (h *Hooks) EmitExit(depth int, output []byte, gas, gasLeft Gas, usage FrameGasUsage, err error, reverted bool) {
	if h == nil {
		return
	}
	if h.OnExitV2 != nil {
		h.OnExitV2(depth, output, gasLeft, usage, err, reverted)
		return
	}
	if h.OnExit != nil {
		var used uint64
		if gas.Execution > gasLeft.Execution {
			used = gas.Execution - gasLeft.Execution
		}
		h.OnExit(depth, output, used, err, reverted)
	}
}

// HasOpcodeHook reports whether an opcode hook is registered.
func (h *Hooks) HasOpcodeHook() bool {
	return h != nil && (h.OnOpcodeV2 != nil || h.OnOpcode != nil)
}

// EmitOpcode dispatches an opcode event.
func (h *Hooks) EmitOpcode(pc uint64, op byte, gas Gas, cost OpCost, scope OpContext, rData []byte, depth int, err error) {
	if h == nil {
		return
	}
	if h.OnOpcodeV2 != nil {
		h.OnOpcodeV2(pc, op, gas, cost, scope, rData, depth, err)
		return
	}
	if h.OnOpcode != nil {
		h.OnOpcode(pc, op, gas.Execution, cost.Execution, scope, rData, depth, err)
	}
}

// HasFaultHook reports whether a fault hook is registered.
func (h *Hooks) HasFaultHook() bool {
	return h != nil && (h.OnFaultV2 != nil || h.OnFault != nil)
}

// EmitFault dispatches an opcode fault event.
func (h *Hooks) EmitFault(pc uint64, op byte, gas Gas, cost OpCost, scope OpContext, depth int, err error) {
	if h == nil {
		return
	}
	if h.OnFaultV2 != nil {
		h.OnFaultV2(pc, op, gas, cost, scope, depth, err)
		return
	}
	if h.OnFault != nil {
		h.OnFault(pc, op, gas.Execution, cost.Execution, scope, depth, err)
	}
}

// BalanceChangeReason is used to indicate the reason for a balance change, useful
// for tracing and reporting.
type BalanceChangeReason byte

//go:generate go run golang.org/x/tools/cmd/stringer -type=BalanceChangeReason -trimprefix=BalanceChange -output gen_balance_change_reason_stringer.go

const (
	BalanceChangeUnspecified BalanceChangeReason = 0

	// Issuance
	// BalanceIncreaseRewardMineUncle is a reward for mining an uncle block.
	BalanceIncreaseRewardMineUncle BalanceChangeReason = 1

	// BalanceIncreaseRewardMineBlock is a reward for mining a block.
	BalanceIncreaseRewardMineBlock BalanceChangeReason = 2

	// BalanceIncreaseWithdrawal is ether withdrawn from the beacon chain.
	BalanceIncreaseWithdrawal BalanceChangeReason = 3

	// BalanceIncreaseGenesisBalance is ether allocated at the genesis block.
	BalanceIncreaseGenesisBalance BalanceChangeReason = 4

	// Transaction fees
	// BalanceIncreaseRewardTransactionFee is the transaction tip increasing
	// block builder's balance.
	BalanceIncreaseRewardTransactionFee BalanceChangeReason = 5

	// BalanceDecreaseGasBuy is ether spent to purchase gas for a transaction,
	// part of which is burnt under EIP-1559.
	BalanceDecreaseGasBuy BalanceChangeReason = 6

	// BalanceIncreaseGasReturn is ether returned for unused gas at the end
	// of execution.
	BalanceIncreaseGasReturn BalanceChangeReason = 7

	// DAO fork
	// BalanceIncreaseDaoContract is ether sent to the DAO refund contract.
	BalanceIncreaseDaoContract BalanceChangeReason = 8

	// BalanceDecreaseDaoAccount is ether taken from a DAO account to be moved
	// to the refund contract.
	BalanceDecreaseDaoAccount BalanceChangeReason = 9

	// BalanceChangeTransfer is ether transferred via a call: a decrease for the
	// sender and an increase for the recipient.
	BalanceChangeTransfer BalanceChangeReason = 10

	// BalanceChangeTouchAccount is a zero-value transfer that only touch-creates
	// an account.
	BalanceChangeTouchAccount BalanceChangeReason = 11

	// BalanceIncreaseSelfdestruct is added to the recipient as indicated by a
	// selfdestructing account.
	BalanceIncreaseSelfdestruct BalanceChangeReason = 12

	// BalanceDecreaseSelfdestruct is deducted from a contract due to self-destruct.
	BalanceDecreaseSelfdestruct BalanceChangeReason = 13

	// BalanceDecreaseSelfdestructBurn is ether sent to an account already
	// self-destructed within the same tx (captured at end of tx). It excludes a
	// self-destruct that appoints itself as recipient.
	BalanceDecreaseSelfdestructBurn BalanceChangeReason = 14

	// BalanceChangeRevert reverts the balance to a previous value on call
	// failure. Emitted only when the tracer opts into WrapWithJournal.
	BalanceChangeRevert BalanceChangeReason = 15
)

// Gas represents a multi-dimensional gas budget introduced by EIP-8037.
// It carries the execution gas and the state-access gas, which are
// metered independently from the Amsterdam fork onwards.
//
// Before Amsterdam, gas metering is single-dimensional and only the Execution
// field is meaningful; State is always zero. The struct is shaped so that
// pre-Amsterdam call sites can populate it as Gas{Execution: g} without loss
// of fidelity relative to the legacy single-uint64 hook.
type Gas struct {
	Execution uint64 // Execution is the budget for ordinary execution gas.
	State     uint64 // State is the budget dedicated to state-access gas (zero pre-Amsterdam).
}

// FrameGasUsage is the net gas used by an EVM frame and its descendants after
// exit accounting.
type FrameGasUsage struct {
	// Execution is the pure execution gas usage. It excludes state charges
	// even when they are paid from the execution budget.
	Execution uint64

	// State is the net cost of state gas alone, regardless of which budget
	// paid for it. It can be negative when the frame refills more than it charges.
	State int64
}

// TxGasUsage is the EIP-8037 gas settlement of a transaction.
type TxGasUsage struct {
	// Block is the transaction's contribution to the block's execution- and
	// state-gas counters. The execution part includes the calldata floor and,
	// per EIP-7778, is not reduced by the refund.
	Block Gas

	// Refund is the EIP-3529 refund, capped at a fifth of the gas used before
	// refunds, as applied before the calldata floor.
	Refund uint64
}

// OpCost is the two-dimensional cost of a single opcode (EIP-8037). State is
// the net state gas the opcode charges before any frame it creates is entered:
// positive for a charge, negative when the opcode refills state gas, as an
// SSTORE does when it clears a slot the transaction created.
type OpCost struct {
	Execution uint64
	State     int64
}

// GasChangeReason is used to indicate the reason for a gas change, useful
// for tracing and reporting.
//
// There is essentially two types of gas changes, those that can be emitted once
// per transaction and those that can be emitted on a call basis, so possibly
// multiple times per transaction.
//
// They can be recognized easily by their name, those that start with `GasChangeTx`
// are emitted once per transaction, while those that start with `GasChangeCall`
// are emitted on a call basis.
type GasChangeReason byte

//go:generate go run golang.org/x/tools/cmd/stringer -type=GasChangeReason -trimprefix=GasChange -output gen_gas_change_reason_stringer.go

const (
	GasChangeUnspecified GasChangeReason = 0

	// GasChangeTxInitialBalance is the tx's initial balance, equal to its gas
	// limit. At most one per transaction.
	GasChangeTxInitialBalance GasChangeReason = 1

	// GasChangeTxIntrinsicGas is the intrinsic cost of the transaction. Exactly
	// one per transaction.
	GasChangeTxIntrinsicGas GasChangeReason = 2

	// GasChangeTxRefunds is the sum of all refunds accrued during execution
	// (e.g. a storage slot being cleared), an increase. At most one per tx.
	GasChangeTxRefunds GasChangeReason = 3

	// GasChangeTxLeftOverReturned is the gas left at the end of the transaction,
	// returned to the account (its Wei value refunded to the caller). Always a
	// decrease towards 0; not emitted when no gas is left. At most one per tx.
	GasChangeTxLeftOverReturned GasChangeReason = 4

	// GasChangeCallInitialBalance is the initial balance of a call, equal to its
	// gas limit. At most one per call.
	GasChangeCallInitialBalance GasChangeReason = 5

	// GasChangeCallLeftOverReturned is recorded on the callee: its leftover leaving
	// it for the caller, always down to 0. Emitted before the callee's OnExit; not
	// emitted when no gas is left. The caller books the same transfer as
	// GasChangeCallLeftOverRefunded.
	GasChangeCallLeftOverReturned GasChangeReason = 6

	// GasChangeCallLeftOverRefunded is recorded on the caller: the callee's
	// leftover arriving, always an increase. Emitted after the callee's OnExit;
	// not emitted when nothing is refunded. For the top-level frame the caller is
	// the transaction itself.
	GasChangeCallLeftOverRefunded GasChangeReason = 7

	// GasChangeCallContractCreation is the gas burned for a CREATE.
	GasChangeCallContractCreation GasChangeReason = 8

	// GasChangeCallContractCreation2 is the gas burned for a CREATE2.
	GasChangeCallContractCreation2 GasChangeReason = 9

	// GasChangeCallCodeStorage is the gas charged for code storage.
	GasChangeCallCodeStorage GasChangeReason = 10

	// GasChangeCallOpCode is the gas charged for an executed opcode; the exact
	// opcode is available via OnOpcode.
	GasChangeCallOpCode GasChangeReason = 11

	// GasChangeCallPrecompiledContract is the gas charged for a precompile.
	GasChangeCallPrecompiledContract GasChangeReason = 12

	// GasChangeCallStorageColdAccess is the gas charged for a cold storage
	// access under EIP-2929.
	//
	// Deprecated: no longer emitted. Cold accesses are charged while computing an
	// opcode's dynamic gas and are reported by its GasChangeCallOpCode event.
	GasChangeCallStorageColdAccess GasChangeReason = 13

	// GasChangeCallFailedExecution is the remaining gas burned when execution
	// fails without a revert.
	GasChangeCallFailedExecution GasChangeReason = 14

	// GasChangeWitnessContractInit flags a witness addition during the contract
	// creation initialization step.
	GasChangeWitnessContractInit GasChangeReason = 15

	// GasChangeWitnessContractCreation flags a witness addition during the
	// contract creation finalization step.
	GasChangeWitnessContractCreation GasChangeReason = 16

	// GasChangeWitnessCodeChunk flags adding one or more code chunks to the
	// witness.
	GasChangeWitnessCodeChunk GasChangeReason = 17

	// GasChangeWitnessContractCollisionCheck flags a witness addition during the
	// contract address collision check.
	GasChangeWitnessContractCollisionCheck GasChangeReason = 18

	// GasChangeTxDataFloor is the extra gas charged to meet the EIP-7623
	// calldata floor. Always a decrease.
	GasChangeTxDataFloor GasChangeReason = 19

	// GasChangeRefundAccountCreation cancels a pre-charged account-creation cost
	// when no account is created.
	GasChangeRefundAccountCreation GasChangeReason = 20

	// GasChangeTxRuntimeGas is the gas charged for the state-dependent costs of
	// the transaction per EIP-2780.
	GasChangeTxRuntimeGas GasChangeReason = 21

	// GasChangeAccountCreation is the conditional account-creation state cost
	// charged in the creating frame when a CREATE/CREATE2 is about to create a
	// new account (EIP-8037).
	GasChangeAccountCreation GasChangeReason = 22

	// GasChangeRefundRevertedState is the state-gas refilled into a frame's budget
	// when it reverts, because the state creations it paid for are rolled back
	// (EIP-8037).
	GasChangeRefundRevertedState GasChangeReason = 23

	// GasChangeTxGasForwarded is the transaction's whole budget being handed to its
	// top-level frame, which reports the receiving side as GasChangeCallInitialBalance.
	// Deeper frames are funded by their caller's opcode instead.
	GasChangeTxGasForwarded GasChangeReason = 24

	// GasChangeStateGasRepaid is state-gas moved from a frame's reservoir back to
	// its gas_left when a child merges, repaying execution gas the frame had lent
	// to state charges that the child then refilled (EIP-8037). Emitted right
	// after GasChangeCallLeftOverRefunded; not emitted when nothing is owed.
	GasChangeStateGasRepaid GasChangeReason = 25

	// GasChangeIgnored indicates the gas change should be ignored, as it is
	// tracked manually by a direct emit of the gas change event.
	GasChangeIgnored GasChangeReason = 0xFF
)

// NonceChangeReason is used to indicate the reason for a nonce change.
type NonceChangeReason byte

//go:generate go run golang.org/x/tools/cmd/stringer -type=NonceChangeReason -trimprefix NonceChange -output gen_nonce_change_reason_stringer.go

const (
	NonceChangeUnspecified NonceChangeReason = 0

	// NonceChangeGenesis is the nonce allocated to accounts at genesis.
	NonceChangeGenesis NonceChangeReason = 1

	// NonceChangeEoACall is the nonce change due to an EoA call.
	NonceChangeEoACall NonceChangeReason = 2

	// NonceChangeContractCreator is the nonce change of an account creating a contract.
	NonceChangeContractCreator NonceChangeReason = 3

	// NonceChangeNewContract is the nonce change of a newly created contract.
	NonceChangeNewContract NonceChangeReason = 4

	// NonceChangeAuthorization is the nonce change due to a EIP-7702 authorization.
	NonceChangeAuthorization NonceChangeReason = 5

	// NonceChangeRevert reverts the nonce to a previous value on call failure.
	// Emitted only when the tracer opts into WrapWithJournal.
	NonceChangeRevert NonceChangeReason = 6

	// NonceChangeSelfdestruct resets the nonce to zero on a self-destruct.
	NonceChangeSelfdestruct NonceChangeReason = 7
)

// CodeChangeReason is used to indicate the reason for a code change.
type CodeChangeReason byte

//go:generate go run golang.org/x/tools/cmd/stringer -type=CodeChangeReason -trimprefix=CodeChange -output gen_code_change_reason_stringer.go

const (
	CodeChangeUnspecified CodeChangeReason = 0

	// CodeChangeContractCreation is when a new contract is deployed via
	// CREATE/CREATE2 operations.
	CodeChangeContractCreation CodeChangeReason = 1

	// CodeChangeGenesis is when contract code is set during blockchain genesis
	// or initial setup.
	CodeChangeGenesis CodeChangeReason = 2

	// CodeChangeAuthorization is when code is set via EIP-7702 Set Code Authorization.
	CodeChangeAuthorization CodeChangeReason = 3

	// CodeChangeAuthorizationClear is when EIP-7702 delegation is cleared by
	// setting to zero address.
	CodeChangeAuthorizationClear CodeChangeReason = 4

	// CodeChangeSelfDestruct is when contract code is cleared due to self-destruct.
	CodeChangeSelfDestruct CodeChangeReason = 5

	// CodeChangeRevert reverts the code to a previous value on call failure.
	// Emitted only when the tracer opts into WrapWithJournal.
	CodeChangeRevert CodeChangeReason = 6

	// CodeChangeSetSelfDelegate is when an EIP-7851 delegation recorded by
	// SETSELFDELEGATE is written at the end of the top-level frame.
	CodeChangeSetSelfDelegate CodeChangeReason = 7
)
