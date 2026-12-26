# Changelog

All notable changes to the tracing interface will be documented in this file.

## [Unreleased]

### Behavior changes

- `OnOpcode` and `OnOpcodeV2` now report zero cost when `err` is non-nil. `OnFault` and `OnFaultV2` always report zero cost. This replaces the computed or partial costs previously reported for error events. Zero means the cost is omitted, not that the failed opcode consumes no gas. A pre-execution opcode event may already have reported the computed cost before the fault event.
- Explicit `REVERT` emits the computed cost through the opcode hook and reports `ErrExecutionReverted`, return data and `reverted == true` through the exit hook. It no longer emits a fault event. Preparation failures such as memory expansion running out of gas still report an opcode error with zero cost.

### Deprecated methods

- `OnCodeChange(addr common.Address, prevCodeHash common.Hash, prevCode []byte, codeHash common.Hash, code []byte)`: This hook is deprecated in favor of `OnCodeChangeV2` which includes a reason parameter ([#32525](https://github.com/ethereum/go-ethereum/pull/32525)).

### New methods

- `OnCodeChangeV2(addr common.Address, prevCodeHash common.Hash, prevCode []byte, codeHash common.Hash, code []byte, reason CodeChangeReason)`: This hook is called when a code change occurs. It is a successor to `OnCodeChange` with an additional reason parameter ([#32525](https://github.com/ethereum/go-ethereum/pull/32525)).

EIP-8037 splits gas into an execution and a state dimension, so every hook that carried a `uint64` amount has a `V2` successor carrying the `Gas` vector instead. The V1 hooks are **not** deprecated: they keep reporting the execution dimension and fire unchanged across the fork, which is all a tracer that does not care about state gas needs. Registering both variants of a pair is a mistake — only V2 is invoked.

- `OnGasChangeV2(old, new Gas, reason GasChangeReason)`: successor to `OnGasChange`. The dimension that did not change is passed through unchanged, so consumers always see the complete vector.
- `OnEnterV2(depth int, typ byte, from common.Address, to common.Address, input []byte, gas Gas, value *big.Int)`: successor to `OnEnter`, reporting the frame's complete entry budget.
- `OnExitV2(depth int, output []byte, gasLeft Gas, usage FrameGasUsage, err error, reverted bool)`: successor to `OnExit`. It reports the budget the frame leaves behind and the EVM's usage after exit accounting. `usage.Execution` excludes state charges paid from the execution budget, and `usage.State` is signed. Usage is zero for synthetic exits, including `SELFDESTRUCT` and out-of-gas halts before the root EVM frame is entered.
- `OnOpcodeV2(pc uint64, op byte, gas Gas, cost OpCost, scope OpContext, rData []byte, depth int, err error)` and `OnFaultV2(pc uint64, op byte, gas Gas, cost OpCost, scope OpContext, depth int, err error)`: successors to `OnOpcode` and `OnFault`. `cost.State` is signed: it is the net state gas the opcode charges before any frame it creates is entered, negative when the opcode refills state gas. Note that `gas.Execution - cost.Execution` is not the balance after the opcode when a state charge exceeds the reservoir and spills into the execution dimension; the sum of both dimensions is conserved instead.
- `OnTxEndV2(receipt *types.Receipt, usage *TxGasUsage, err error)`: successor to `OnTxEnd`, additionally reporting the transaction's EIP-8037 settlement: its contribution to the block's execution- and state-gas counters and its refund. `usage` is nil before Amsterdam, when the transaction failed validation, and when a message was executed without being settled as a transaction (e.g. `core/vm/runtime`).

### New types

- `CodeChangeReason` is a new type used to provide a reason for code changes. It includes various reasons such as contract creation, genesis initialization, EIP-7702 authorization, self-destruct, and revert operations ([#32525](https://github.com/ethereum/go-ethereum/pull/32525)).
- `Gas` is the two-dimensional gas vector introduced by EIP-8037, pairing ordinary execution gas with the state-access dimension. The `State` field is always zero before the fork.
- `FrameGasUsage` is the net execution and state gas used by an EVM frame and its descendants, reported by `OnExitV2`.
- `OpCost` is the two-dimensional cost of an opcode reported by `OnOpcodeV2` and `OnFaultV2`: execution gas, and the signed net state gas the opcode charges or refills.
- `GasChangeHookV2`, `EnterHookV2`, `ExitHookV2`, `OpcodeHookV2`, `FaultHookV2` and `TxEndHookV2` are the hook signatures of the methods above.
- `TxGasUsage` is the EIP-8037 settlement of a transaction reported by `OnTxEndV2`.

### Modified types

- `VMContext` gains the `Rules` field, the chain rules in effect for the execution, so tracers can tell whether the gas they are handed has a state dimension (EIP-8037) without a chain config of their own.
- `Hooks` gains the `OnGasChangeV2`, `OnEnterV2`, `OnExitV2`, `OnOpcodeV2`, `OnFaultV2` and `OnTxEndV2` fields. Within each pair the V2 hook takes precedence; the V1 hook is invoked only when no V2 hook is registered.
- `GasChangeReason` has a new value `GasChangeStateGasRepaid`, reported after `GasChangeCallLeftOverRefunded` when the merge of a child moves state-gas from the reservoir back to `gas_left`, repaying execution gas the frame had lent to a state charge the child refilled (EIP-8037). Previously that movement was folded into the leftover-refunded event, which then rose by more than the child had actually returned.
- `CodeChangeReason` has a new value `CodeChangeSetSelfDelegate`, reported when an EIP-7851 delegation recorded by `SETSELFDELEGATE` is written as code at the end of the top-level frame.
- `GasChangeReason` has a new value `GasChangeTxGasForwarded`, reported when the transaction hands its whole budget to the top-level frame. The receiving side was already reported as `GasChangeCallInitialBalance`, but the giving side was not, leaving a hole in the event stream at the transaction level.
- `GasChangeReason` has a new value `GasChangeRefundRevertedState`, reported when a reverting frame is refilled the state-gas its rolled back state creations had paid for (EIP-8037). Previously a revert emitted no gas change at all, so the refill was invisible to tracers.

## [v1.15.4](https://github.com/ethereum/go-ethereum/releases/tag/v1.15.4)

### Modified types

- `GasChangeReason` has been extended with auto-generated String() methods for better debugging and logging ([#31234](https://github.com/ethereum/go-ethereum/pull/31234)).
- `NonceChangeReason` has been extended with auto-generated String() methods for better debugging and logging ([#31234](https://github.com/ethereum/go-ethereum/pull/31234)).

## [v1.15.0](https://github.com/ethereum/go-ethereum/releases/tag/v1.15.0)

The tracing interface has been extended with backwards-compatible changes to support more use-cases and simplify tracer code. The most notable change is a state journaling library which emits reverse events when a call is reverted.

### Deprecated methods

- `OnSystemCallStart()`: This hook is deprecated in favor of `OnSystemCallStartV2(vm *VMContext)`.
- `OnNonceChange(addr common.Address, prev, new uint64)`: This hook is deprecated in favor of `OnNonceChangeV2(addr common.Address, prev, new uint64, reason NonceChangeReason)`.

### New methods

- `OnBlockHashRead(blockNum uint64, hash common.Hash)`: This hook is called when a block hash is read by EVM.
- `OnSystemCallStartV2(vm *VMContext)`. This allows access to EVM context during system calls. It is a successor to `OnSystemCallStart`.
- `OnNonceChangeV2(addr common.Address, prev, new uint64, reason NonceChangeReason)`: This hook is called when a nonce change occurs. It is a successor to `OnNonceChange`.

### New types

- `NonceChangeReason` is a new type used to provide a reason for nonce changes. Notably it includes `NonceChangeRevert` which will be emitted by the state journaling library when a nonce change is due to a revert.

### Modified types

- `VMContext.StateDB` has been extended with the following method:
  - `GetCodeHash(addr common.Address) common.Hash` method used to retrieve the code hash of an account.
- `BlockEvent` has been modified:
  - The `TD` (Total Difficulty) field has been removed ([#30744](https://github.com/ethereum/go-ethereum/pull/30744)).
- `BalanceChangeReason` has been extended with the `BalanceChangeRevert` reason. More on that below.
- `GasChangeReason` has been extended with the following reason:
  - `GasChangeTxDataFloor` is the amount of extra gas the transaction has to pay to reach the minimum gas requirement for the transaction data. This change will always be a negative change.

### State journaling

Tracers receive state changes events from the node. The tracer was so far expected to keep track of modified accounts and slots and revert those changes when a call frame failed. Now a utility tracer wrapper is provided which will emit "reverse change" events when a call frame fails. To use this feature the hooks have to be wrapped prior to registering the tracer. The following example demonstrates how to use the state journaling library:

```go
func init() {
    tracers.LiveDirectory.Register("test", func (cfg json.RawMessage) (*tracing.Hooks, error) {
        hooks, err := newTestTracer(cfg)
        if err != nil {
            return nil, err
        }
        return tracing.WrapWithJournal(hooks)
    })
}
```

The state changes that are covered by the journaling library are:

- `OnBalanceChange`. Note that `OnBalanceChange` will carry the `BalanceChangeRevert` reason.
- `OnNonceChange`, `OnNonceChangeV2`
- `OnCodeChange`
- `OnStorageChange`

## [v1.14.12](https://github.com/ethereum/go-ethereum/releases/tag/v1.14.12)

This release contains a change in behavior for `OnCodeChange` hook and an extension to the StateDB interface.

### Modified types

- `VMContext.StateDB` has been extended with the following method:
  - `GetTransientState(addr common.Address, slot common.Hash) common.Hash` method used to access contract transient storage ([#30531](https://github.com/ethereum/go-ethereum/pull/30531)).

### `OnCodeChange` change

The `OnCodeChange` hook is now called when the code of a contract is removed due to a selfdestruct. Previously, no code change was emitted on such occasions.

## [v1.14.10](https://github.com/ethereum/go-ethereum/releases/tag/v1.14.10)

### Modified types

- `OpContext` has been extended with the following method:
  - `ContractCode() []byte` provides access to the contract bytecode within the OpContext interface ([#30466](https://github.com/ethereum/go-ethereum/pull/30466)).

## [v1.14.9](https://github.com/ethereum/go-ethereum/releases/tag/v1.14.9)

### Modified types

- `GasChangeReason` has been extended with the following reasons which will be enabled only post-Verkle. There shouldn't be any gas changes with those reasons prior to the fork.
  - `GasChangeWitnessContractCollisionCheck` flags the event of adding to the witness when checking for contract address collision.


## [v1.14.4]

This release contained only minor extensions to the tracing interface.

### Modified types

- `GasChangeReason` has been extended with the following reasons that will only be active post-Verkle.
  - `GasChangeWitnessContractInit` flags the event of adding to the witness during the contract creation initialization step.
  - `GasChangeWitnessContractCreation` flags the event of adding to the witness during the contract creation finalization step.
  - `GasChangeWitnessCodeChunk` flags the event of adding one or more contract code chunks to the witness.

## [v1.14.3]

There have been minor backwards-compatible changes to the tracing interface to explicitly mark the execution of **system** contracts. As of now the only system call updates the parent beacon block root as per [EIP-4788](https://eips.ethereum.org/EIPS/eip-4788). Other system calls are being considered for the future hardfork.

### New methods

- `OnSystemCallStart()`: This hook is called when EVM starts processing a system call. Note system calls happen outside the scope of a transaction. This event will be followed by normal EVM execution events.
- `OnSystemCallEnd()`: This hook is called when EVM finishes processing a system call.

## [v1.14.0]

There has been a major breaking change in the tracing interface for custom native tracers. JS and built-in tracers are not affected by this change and tracing API methods may be used as before. This overhaul has been done as part of the new live tracing feature ([#29189](https://github.com/ethereum/go-ethereum/pull/29189)). To learn more about live tracing please refer to the [docs](https://geth.ethereum.org/docs/developers/evm-tracing/live-tracing).

**The `EVMLogger` interface which the tracers implemented has been removed.** It has been replaced by a new struct `tracing.Hooks`. `Hooks` keeps pointers to event listening functions. Internally the EVM will use these function pointers to emit events and can skip an event if the tracer has opted not to implement it. In fact this is the main reason for this change of approach. Another benefit is the ease of adding new hooks in future, and dynamically assigning event receivers.

The consequence of this change can be seen in the constructor of a tracer. Let's take the 4byte tracer as an example. Previously the constructor return an instance which satisfied the interface. Now it should return a pointer to `tracers.Tracer` (which is now also a struct as opposed to an interface) and explicitly assign the event listeners. As a side-benefit the tracers will not have to provide empty implementation of methods just to satisfy the interface:

```go
func newFourByteTracer(ctx *tracers.Context, _ json.RawMessage) (tracers.Tracer, error) {
	t := &fourByteTracer{
		ids: make(map[string]int),
	}
	return t, nil

}
```

And now:

```go
func newFourByteTracer(ctx *tracers.Context, _ json.RawMessage) (*tracers.Tracer, error) {
	t := &fourByteTracer{
		ids: make(map[string]int),
	}
	return &tracers.Tracer{
		Hooks: &tracing.Hooks{
			OnTxStart: t.onTxStart,
			OnEnter:   t.onEnter,
		},
		GetResult: t.getResult,
		Stop:      t.stop,
	}, nil
}
```

### Event listeners

If you have sharp eyes you might have noticed the new names for `OnTxStart` and `OnEnter`, previously called `CaptureTxStart` and `CaptureEnter`. Indeed there have been various modifications to the signatures of the event listeners. All method names now follow the `On*` pattern instead of `Capture*`. However the modifications are not limited to the names.

#### New methods

The live tracing feature was half about adding more observability into the state of the blockchain. As such there have been a host of method additions. Please consult the [Hooks](./hooks.go) struct for the full list of methods. Custom tracers which are invoked through the API (as opposed to "live" tracers) can benefit from the following new methods:

- `OnGasChange(old, new uint64, reason GasChangeReason)`: This hook tracks the lifetime of gas within a transaction and its subcalls. It will first track the initial purchase of gas with ether, then the following consumptions and refunds of gas until at the end the rest is returned.
- `OnBalanceChange(addr common.Address, prev, new *big.Int, reason BalanceChangeReason)`: This hook tracks the balance changes of accounts. Where possible a reason is provided for the change (e.g. a transfer, gas purchase, withdrawal deposit etc).
- `OnNonceChange(addr common.Address, prev, new uint64)`: This hook tracks the nonce changes of accounts.
- `OnCodeChange(addr common.Address, prevCodeHash common.Hash, prevCode []byte, codeHash common.Hash, code []byte)`: This hook tracks the code changes of accounts.
- `OnStorageChange(addr common.Address, slot common.Hash, prev, new common.Hash)`: This hook tracks the storage changes of accounts.
- `OnLogChange(log *types.Log)`: This hook tracks the logs emitted by the EVM.

#### Removed methods

The hooks `CaptureStart` and `CaptureEnd` have been removed. These hooks signaled the top-level call frame of a transaction. The relevant info will be now emitted by `OnEnter` and `OnExit` which are emitted for every call frame. They now contain a `depth` parameter which can be used to distinguish the top-level call frame when necessary. The `create bool` parameter to `CaptureStart` can now be inferred from `typ byte` in `OnEnter`, i.e. `vm.OpCode(typ) == vm.CREATE`.

#### Modified methods

- `CaptureTxStart` -> `OnTxStart(vm *VMContext, tx *types.Transaction, from common.Address)`. It now emits the full transaction object as well as `from` which should be used to get the sender address. The `*VMContext` is a replacement for the `*vm.EVM` object previously passed to `CaptureStart`.
- `CaptureTxEnd` -> `OnTxEnd(receipt *types.Receipt, err error)`. It now returns the full receipt object.
- `CaptureEnter` -> `OnEnter(depth int, typ byte, from common.Address, to common.Address, input []byte, gas uint64, value *big.Int)`. The new `depth int` parameter indicates the call stack depth. It is 0 for the top-level call. Furthermore, the location where `OnEnter` is called in the EVM is now made a soon as a call is started. This means some specific error cases that were not before calling `OnEnter/OnExit` will now do so, leading some transaction to have an extra call traced.
- `CaptureExit` -> `OnExit(depth int, output []byte, gasUsed uint64, err error, reverted bool)`. It has the new `depth` parameter, same as `OnEnter`. The new `reverted` parameter indicates whether the call frame was reverted.
- `CaptureState` -> `OnOpcode(pc uint64, op byte, gas, cost uint64, scope tracing.OpContext, rData []byte, depth int, err error)`. `op` is of type `byte` which can be cast to `vm.OpCode` when necessary. A `*vm.ScopeContext` is not passed anymore. It is replaced by `tracing.OpContext` which offers access to the memory, stack and current contract.
- `CaptureFault` -> `OnFault(pc uint64, op byte, gas, cost uint64, scope tracing.OpContext, depth int, err error)`. Similar to above.

[unreleased]: https://github.com/ethereum/go-ethereum/compare/v1.16.3...master
[v1.15.4]: https://github.com/ethereum/go-ethereum/releases/tag/v1.15.4
[v1.15.0]: https://github.com/ethereum/go-ethereum/releases/tag/v1.15.0
[v1.14.12]: https://github.com/ethereum/go-ethereum/releases/tag/v1.14.12
[v1.14.10]: https://github.com/ethereum/go-ethereum/releases/tag/v1.14.10
[v1.14.9]: https://github.com/ethereum/go-ethereum/releases/tag/v1.14.9
[v1.14.4]: https://github.com/ethereum/go-ethereum/releases/tag/v1.14.4
[v1.14.3]: https://github.com/ethereum/go-ethereum/releases/tag/v1.14.3
[v1.14.0]: https://github.com/ethereum/go-ethereum/releases/tag/v1.14.0
