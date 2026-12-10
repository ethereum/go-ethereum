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

package core

import (
	"bytes"
	"fmt"
	"math"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// ExecutionResult includes all output after executing given evm
// message no matter the execution itself is successful or not.
type ExecutionResult struct {
	UsedGas    uint64 // Total used gas, refunded gas is deducted
	MaxUsedGas uint64 // Maximum gas consumed during execution, excluding gas refunds.
	Err        error  // Any error encountered during the execution(listed in core/vm/errors.go)
	ReturnData []byte // Returned data from evm(function result or data supplied with revert opcode)

	// GasUsage is the EIP-8037 gas settlement reported to tracers, nil before Amsterdam.
	GasUsage *tracing.TxGasUsage

	// Frame transaction outputs (EIP-8141): the account that paid for the
	// transaction and the per-frame receipt entries.
	FramePayer    *common.Address
	FrameReceipts []types.FrameReceipt
}

// Unwrap returns the internal evm error which allows us for further
// analysis outside.
func (result *ExecutionResult) Unwrap() error {
	return result.Err
}

// Failed returns the indicator whether the execution is successful or not
func (result *ExecutionResult) Failed() bool { return result.Err != nil }

// Return is a helper function to help caller distinguish between revert reason
// and function return. Return returns the data after execution if no error occurs.
func (result *ExecutionResult) Return() []byte {
	if result.Err != nil {
		return nil
	}
	return common.CopyBytes(result.ReturnData)
}

// Revert returns the concrete revert reason if the execution is aborted by `REVERT`
// opcode. Note the reason can be nil if no data supplied with revert opcode.
func (result *ExecutionResult) Revert() []byte {
	if result.Err != vm.ErrExecutionReverted {
		return nil
	}
	return common.CopyBytes(result.ReturnData)
}

// IntrinsicGas computes the 'intrinsic gas' for a message with the given data.
func IntrinsicGas(data []byte, accessList types.AccessList, authList []types.SetCodeAuthorization, from common.Address, to *common.Address, value *uint256.Int, rules params.Rules) (uint64, error) {
	isContractCreation := to == nil

	// Set the starting gas for the raw transaction
	var gas uint64
	if rules.IsAmsterdam {
		gas = intrinsicBaseGasEIP2780(from, to, value)
	} else if isContractCreation && rules.IsHomestead {
		gas = params.TxGasContractCreation
	} else {
		gas = params.TxGas
	}
	// Add gas for authorizations
	if authList != nil {
		if rules.IsAmsterdam {
			gas += uint64(len(authList)) * params.ExecutionPerAuthBaseCost
		} else {
			gas += uint64(len(authList)) * params.CallNewAccountGas
		}
	}
	// Bump the required gas by the amount of transactional data
	dataLen := uint64(len(data))
	if dataLen > 0 {
		// Zero and non-zero bytes are priced differently
		z := uint64(bytes.Count(data, []byte{0}))
		nz := dataLen - z

		// Make sure we don't exceed uint64 for all data combinations
		nonZeroGas := params.TxDataNonZeroGasFrontier
		if rules.IsIstanbul {
			nonZeroGas = params.TxDataNonZeroGasEIP2028
		}
		if (math.MaxUint64-gas)/nonZeroGas < nz {
			return 0, ErrGasUintOverflow
		}
		gas += nz * nonZeroGas

		if (math.MaxUint64-gas)/params.TxDataZeroGas < z {
			return 0, ErrGasUintOverflow
		}
		gas += z * params.TxDataZeroGas

		if isContractCreation && rules.IsShanghai {
			lenWords := toWordSize(dataLen)
			if (math.MaxUint64-gas)/params.InitCodeWordGas < lenWords {
				return 0, ErrGasUintOverflow
			}
			gas += lenWords * params.InitCodeWordGas
		}
	}
	// Add the gas for accessList
	if accessList != nil {
		addresses := uint64(len(accessList))
		storageKeys := uint64(accessList.StorageKeys())

		// Amsterdam re-prices the per-entry access-list cost
		addressCost := params.TxAccessListAddressGas
		storageKeyCost := params.TxAccessListStorageKeyGas
		if rules.IsAmsterdam {
			addressCost = params.TxAccessListAddressGasAmsterdam
			storageKeyCost = params.TxAccessListStorageKeyGasAmsterdam
		}
		if (math.MaxUint64-gas)/addressCost < addresses {
			return 0, ErrGasUintOverflow
		}
		gas += addresses * addressCost
		if (math.MaxUint64-gas)/storageKeyCost < storageKeys {
			return 0, ErrGasUintOverflow
		}
		gas += storageKeys * storageKeyCost

		// EIP-7981: access list data is charged in addition to the base charge.
		if rules.IsAmsterdam {
			const (
				addressCost    = common.AddressLength * params.TxCostFloorPerToken7976 * params.TxTokenPerNonZeroByte
				storageKeyCost = common.HashLength * params.TxCostFloorPerToken7976 * params.TxTokenPerNonZeroByte
			)
			if (math.MaxUint64-gas)/addressCost < addresses {
				return 0, ErrGasUintOverflow
			}
			gas += addresses * addressCost
			if (math.MaxUint64-gas)/storageKeyCost < storageKeys {
				return 0, ErrGasUintOverflow
			}
			gas += storageKeys * storageKeyCost
		}
	}
	return gas, nil
}

// FrameTxIntrinsicGas computes the intrinsic execution gas of an EIP-8141
// frame transaction: the mandatory costs — base, per-frame, and value
// transfer — plus the standard calldata cost of the frames' data. Frame
// transactions carry no intrinsic state gas; state charges draw from the
// per-frame state budgets at runtime.
func FrameTxIntrinsicGas(frames []types.Frame, sender common.Address) (uint64, error) {
	gas, err := types.FrameTxIntrinsicGas(frames, sender)
	if err != nil {
		return 0, ErrGasUintOverflow
	}
	return gas, nil
}

// intrinsicBaseGasEIP2780 computes the intrinsic base cost of the transaction.
func intrinsicBaseGasEIP2780(from common.Address, to *common.Address, value *uint256.Int) uint64 {
	var (
		isContractCreation = to == nil
		isSelfTransfer     = to != nil && *to == from
		hasValue           = value != nil && !value.IsZero()
	)
	// tx.sender: signature recovery, the sender account's access and write,
	// and the inclusion of the transaction in the block (which is transient
	// and expires with history).
	gas := params.TxBaseCost2780

	// tx.to charge. Per EIP-2780 the recipient touch is charged at the cold
	// rate unconditionally at the intrinsic phase, independent of the account's
	// warm/cold state.
	switch {
	case isSelfTransfer:
		// The recipient account is already accessed and written as the sender.
	case isContractCreation:
		gas += params.CreateAccessAmsterdam
	default:
		gas += params.ColdAccountAccessAmsterdam
	}

	// tx.value charge.
	switch {
	case !hasValue || isSelfTransfer || isContractCreation:
		// No transfer log and no recipient balance write.
	default:
		gas += params.TxValueCost2780
	}
	return gas
}

// FloorDataGas computes the minimum gas required for a transaction based on its data tokens (EIP-7623).
func FloorDataGas(rules params.Rules, from common.Address, to *common.Address, value *uint256.Int, data []byte, accessList types.AccessList) (uint64, error) {
	var (
		tokens    uint64
		tokenCost uint64
	)
	if rules.IsAmsterdam {
		// EIP-7976 changes how calldata is priced.
		// From 10/40 to 64/64 for zero/non-zero bytes.
		tokenCost = params.TxCostFloorPerToken7976
		dataLen := uint64(len(data))
		if math.MaxUint64/params.TxTokenPerNonZeroByte < dataLen {
			return 0, ErrGasUintOverflow
		}
		tokens = dataLen * params.TxTokenPerNonZeroByte

		// EIP-7981 adds additional tokens for every entry in the accesslist
		const addressTokenCost = uint64(common.AddressLength) * params.TxTokenPerNonZeroByte
		addresses := uint64(len(accessList))
		if (math.MaxUint64-tokens)/addressTokenCost < addresses {
			return 0, ErrGasUintOverflow
		}
		tokens += addresses * addressTokenCost

		const storageKeyTokenCost = uint64(common.HashLength) * params.TxTokenPerNonZeroByte
		storageKeys := uint64(accessList.StorageKeys())
		if (math.MaxUint64-tokens)/storageKeyTokenCost < storageKeys {
			return 0, ErrGasUintOverflow
		}
		tokens += storageKeys * storageKeyTokenCost
	} else {
		var (
			z  = uint64(bytes.Count(data, []byte{0}))
			nz = uint64(len(data)) - z
		)
		// Pre-Amsterdam
		if math.MaxUint64/params.TxTokenPerNonZeroByte < nz {
			return 0, ErrGasUintOverflow
		}
		tokens = nz * params.TxTokenPerNonZeroByte
		if math.MaxUint64-tokens < z {
			return 0, ErrGasUintOverflow
		}
		tokens += z
		tokenCost = params.TxCostFloorPerToken
	}

	// The floor is anchored to the transaction base cost. Under EIP-2780 that
	// base is the per-resource decomposition (the same one used by the intrinsic
	// gas), so the floor never undercuts the transaction's own base.
	floorBase := params.TxGas
	if rules.IsAmsterdam {
		floorBase = intrinsicBaseGasEIP2780(from, to, value)
	}
	// Check for overflow
	if (math.MaxUint64-floorBase)/tokenCost < tokens {
		return 0, ErrGasUintOverflow
	}
	// Minimum gas required for a transaction based on its data tokens (EIP-7623).
	return floorBase + tokens*tokenCost, nil
}

// toWordSize returns the ceiled word size required for init code payment calculation.
func toWordSize(size uint64) uint64 {
	if size > math.MaxUint64-31 {
		return math.MaxUint64/32 + 1
	}
	return (size + 31) / 32
}

// A Message contains the data derived from a single transaction that is relevant to state
// processing.
type Message struct {
	To            *common.Address
	From          common.Address
	Nonce         uint64
	Value         *uint256.Int
	GasLimit      uint64
	GasPrice      *uint256.Int
	GasFeeCap     *uint256.Int
	GasTipCap     *uint256.Int
	Data          []byte
	AccessList    types.AccessList
	BlobGasFeeCap *uint256.Int
	TxHash        common.Hash

	// Frame transaction fields (EIP-8141). FrameMaxFee is the fee budget
	// covering all of the transaction's gas; GasFeeCap only carries its
	// per-gas view.
	Frames       []types.Frame
	FrameSigHash common.Hash
	FrameMaxFee  *uint256.Int

	BlobHashes            []common.Hash
	SetCodeAuthorizations []types.SetCodeAuthorization

	// When skipNonceCheck is true, the message nonce is not checked against the
	// account nonce in state.
	skipNonceCheck bool

	// When skipEOACheck is true, the message sender is not verified to be an EOA.
	skipEOACheck bool

	// When skipGasLimitCapCheck is true, the message gas limit is not checked
	// against the protocol defined tx gaslimit cap (EIP-7825, or EIP-8037 after
	// Amsterdam).
	skipGasLimitCapCheck bool

	// When skipExecutionGasCap is true, the whole gas limit is available for
	// execution after Amsterdam, instead of capping it at params.MaxTxGas and
	// moving the remainder into the EIP-8037 state gas reservoir.
	skipExecutionGasCap bool
}

// SkipNonceCheck disables the check of the message nonce against the account
// nonce in state.
func (msg *Message) SkipNonceCheck() *Message {
	msg.skipNonceCheck = true
	return msg
}

// SkipEOACheck disables the check that the message sender is an EOA.
func (msg *Message) SkipEOACheck() *Message {
	msg.skipEOACheck = true
	return msg
}

// SkipGasLimitCapCheck disables the check of the message gas limit against the
// protocol defined tx gaslimit cap.
func (msg *Message) SkipGasLimitCapCheck() *Message {
	msg.skipGasLimitCapCheck = true
	return msg
}

// SkipExecutionGasCapCheck lifts the params.MaxTxGas cap on the execution gas
// of the message after Amsterdam, so that the whole gas limit can be spent on
// execution.
func (msg *Message) SkipExecutionGasCapCheck() *Message {
	msg.skipExecutionGasCap = true
	return msg
}

// TransactionToMessage converts a transaction into a Message.
func TransactionToMessage(tx *types.Transaction, s types.Signer, baseFee *big.Int) (*Message, error) {
	from, err := types.Sender(s, tx)
	if err != nil {
		return nil, err
	}
	gasPrice, overflow := uint256.FromBig(tx.GasPrice())
	if overflow {
		return nil, fmt.Errorf("%w: address %v, maxFeePerGas bit length: %d", ErrFeeCapVeryHigh,
			from.Hex(), tx.GasPrice().BitLen())
	}
	txGasFeeCap := tx.GasFeeCap()
	gasFeeCap, overflow := uint256.FromBig(txGasFeeCap)
	if overflow {
		return nil, fmt.Errorf("%w: address %v, maxFeePerGas bit length: %d", ErrFeeCapVeryHigh,
			from.Hex(), tx.GasFeeCap().BitLen())
	}
	txGasTipCap := tx.GasTipCap()
	gasTipCap, overflow := uint256.FromBig(txGasTipCap)
	if overflow {
		return nil, fmt.Errorf("%w: address %v, maxPriorityFeePerGas bit length: %d", ErrTipVeryHigh,
			from.Hex(), tx.GasTipCap().BitLen())
	}
	value, overflow := uint256.FromBig(tx.Value())
	if overflow {
		return nil, fmt.Errorf("value exceeds 256 bits: address %v", from.Hex())
	}
	blobGasFeeCap, overflow := uint256.FromBig(tx.BlobGasFeeCap())
	if overflow {
		return nil, fmt.Errorf("blobGasFeeCap exceeds 256 bits: address %v", from.Hex())
	}

	msg := &Message{
		From:                  from,
		Nonce:                 tx.Nonce(),
		GasLimit:              tx.Gas(),
		GasPrice:              gasPrice,
		GasFeeCap:             gasFeeCap,
		GasTipCap:             gasTipCap,
		To:                    tx.To(),
		Value:                 value,
		Data:                  tx.Data(),
		AccessList:            tx.AccessList(),
		SetCodeAuthorizations: tx.SetCodeAuthorizations(),
		BlobHashes:            tx.BlobHashes(),
		BlobGasFeeCap:         blobGasFeeCap,
		TxHash:                tx.Hash(),
	}
	if tx.Type() == types.FrameTxType {
		// EIP-8141 static constraints are enforced at validation time, not
		// decode time, mirroring the reference implementation.
		if err := tx.FrameTxValidateStatic(); err != nil {
			return nil, err
		}
		msg.Frames = tx.Frames()
		msg.FrameSigHash = s.Hash(tx)
		msg.FrameMaxFee = tx.FrameMaxFee()
		msg.To = nil
		msg.Value = new(uint256.Int)
		msg.Data = nil
		msg.AccessList = nil
	}
	// If baseFee provided, set gasPrice to effectiveGasPrice.
	if baseFee != nil {
		effectiveGasPrice := new(big.Int).Add(baseFee, txGasTipCap)
		if effectiveGasPrice.Cmp(txGasFeeCap) > 0 {
			effectiveGasPrice = txGasFeeCap
		}
		// EffectiveGasPrice is already capped by txGasFeeCap, therefore
		// the overflow check is not required.
		msg.GasPrice = uint256.MustFromBig(effectiveGasPrice)
	}
	return msg, nil
}

// ApplyMessage computes the new state by applying the given message
// against the old state within the environment.
//
// ApplyMessage returns the bytes returned by any EVM execution (if it took place),
// the gas used (which includes gas refunds) and an error if it failed. An error always
// indicates a core error meaning that the message would always fail for that particular
// state and would never be accepted within a block.
func ApplyMessage(evm *vm.EVM, msg *Message, gp *GasPool) (*ExecutionResult, error) {
	// Do not panic if the gas pool is nil. This is allowed when executing
	// a single message via RPC invocation.
	if gp == nil {
		gp = NewGasPool(msg.GasLimit)
	}
	evm.SetTxContext(NewEVMTxContext(msg))
	return newStateTransition(evm, msg, gp).execute()
}

// FramePrefixResult identifies the payment approval reached during simulation.
type FramePrefixResult struct {
	Payer common.Address
	// PayerFrame is the index of the frame that approved payment.
	PayerFrame int
}

// ApplyFramePrefix executes at most the validation prefix ending at prefixEnd,
// stopping after a successful frame sets the payer. Callers must have verified
// the claims of the proof frames evaluated by protocol verifiers, which depend
// on no state, and classified the prefix before calling this entry: the
// simulation checks those frames' gas but takes their claims as holding.
// Proof frames with contract verifiers run in the pure context as in a block.
// The complete message is retained for introspection and maximum-cost accounting.
// Unlike ApplyMessage, the fee cap may be below the block base fee. No settlement,
// refunds, receipt logs or coinbase payment are performed.
// Any failed prefix frame invalidates the simulation, regardless of its mode.
//
// Execution mutates the supplied StateDB and gas pool, including the APPROVE
// nonce increment and maximum-cost debit. Callers must discard the simulation
// state and gas pool on every exit.
func ApplyFramePrefix(evm *vm.EVM, msg *Message, gp *GasPool, prefixEnd int) (*FramePrefixResult, error) {
	if prefixEnd < 0 || prefixEnd >= len(msg.Frames) {
		return nil, fmt.Errorf("%w: invalid validation prefix end", ErrFrameTxInvalidExecution)
	}
	if gp == nil {
		gp = NewGasPool(msg.GasLimit)
	}
	evm.SetTxContext(NewEVMTxContext(msg))
	st := newStateTransition(evm, msg, gp)
	st.prefixOnly, st.prefixEnd = true, prefixEnd
	if _, err := st.execute(); err != nil {
		return nil, err
	}
	return &st.prefixResult, nil
}

// stateTransition represents a state transition.
//
// == The State Transitioning Model
//
// A state transition is a change made when a transaction is applied to the current world
// state. The state transitioning model does all the necessary work to work out a valid new
// state root.
//
//  1. Nonce handling
//  2. Pre pay gas
//  3. Create a new state object if the recipient is nil
//  4. Value transfer
//
// == If contract creation ==
//
//	4a. Attempt to run transaction data
//	4b. If valid, use result as code for the new state object
//
// == end ==
//
//  5. Run Script section
//  6. Derive new state root
type stateTransition struct {
	gp           *GasPool
	msg          *Message
	gasRemaining vm.GasBudget
	state        vm.StateDB
	evm          *vm.EVM
	prefixOnly   bool
	prefixEnd    int
	prefixResult FramePrefixResult

	// frameMaxCost is the escrow a frame transaction's payer pays on
	// payment approval, derived from its fee budget in preCheck.
	frameMaxCost *uint256.Int
}

// newStateTransition initialises and returns a new state transition object.
func newStateTransition(evm *vm.EVM, msg *Message, gp *GasPool) *stateTransition {
	return &stateTransition{
		gp:    gp,
		evm:   evm,
		msg:   msg,
		state: evm.StateDB,
	}
}

// to returns the recipient of the message.
func (st *stateTransition) to() common.Address {
	if st.msg == nil || st.msg.To == nil /* contract creation */ {
		return common.Address{}
	}
	return *st.msg.To
}

// buyGas pre-pays gas from the sender's balance.
//
// The balance requirement is the worst-case ETH the tx may need to lock
// up: `msg.GasLimit × max(msg.GasPrice, msg.GasFeeCap) + msg.Value`,
// plus `blobGas × msg.BlobGasFeeCap` under Cancun. Insufficient balance
// returns ErrInsufficientFunds.
//
// After the check, the sender is actually debited `msg.GasLimit × msg.GasPrice`
// (plus `blobGas × blobBaseFee` under Cancun), the cap-vs-tip differential
// is settled at tx end.
func (st *stateTransition) buyGas() error {
	if st.msg.Frames != nil {
		// Frame transactions have no upfront gas purchase: the payer is
		// charged during execution via APPROVE. Only reserve room in the
		// block gas pool, exactly per dimension.
		execution, state, err := types.FrameTxGasReservation(st.msg.Frames, st.msg.From)
		if err != nil {
			return ErrGasUintOverflow
		}
		return st.gp.CheckGasAmsterdam(execution, state)
	}
	mgval := new(uint256.Int).SetUint64(st.msg.GasLimit)
	_, overflow := mgval.MulOverflow(mgval, st.msg.GasPrice)
	if overflow {
		return fmt.Errorf("%w: address %v required balance exceeds 256 bits", ErrInsufficientFunds, st.msg.From.Hex())
	}
	balanceCheck := new(uint256.Int).Set(mgval)
	if st.msg.GasFeeCap != nil {
		balanceCheck.SetUint64(st.msg.GasLimit)
		if _, overflow := balanceCheck.MulOverflow(balanceCheck, st.msg.GasFeeCap); overflow {
			return fmt.Errorf("%w: address %v required balance exceeds 256 bits", ErrInsufficientFunds, st.msg.From.Hex())
		}
	}
	if st.msg.Value != nil {
		if _, overflow := balanceCheck.AddOverflow(balanceCheck, st.msg.Value); overflow {
			return fmt.Errorf("%w: address %v required balance exceeds 256 bits", ErrInsufficientFunds, st.msg.From.Hex())
		}
	}

	if st.evm.ChainConfig().IsCancun(st.evm.Context.BlockNumber, st.evm.Context.Time) {
		if blobGas := st.blobGasUsed(); blobGas > 0 {
			// Check that the user has enough funds to cover blobGasUsed * tx.BlobGasFeeCap
			blobBalanceCheck := new(uint256.Int).SetUint64(blobGas)
			if _, overflow := blobBalanceCheck.MulOverflow(blobBalanceCheck, st.msg.BlobGasFeeCap); overflow {
				return fmt.Errorf("%w: address %v required balance exceeds 256 bits", ErrInsufficientFunds, st.msg.From.Hex())
			}
			if _, overflow := balanceCheck.AddOverflow(balanceCheck, blobBalanceCheck); overflow {
				return fmt.Errorf("%w: address %v required balance exceeds 256 bits", ErrInsufficientFunds, st.msg.From.Hex())
			}
			// Pay for blobGasUsed * actual blob fee
			blobBaseFee, overflow := uint256.FromBig(st.evm.Context.BlobBaseFee)
			if overflow {
				return fmt.Errorf("invalid blobBaseFee: %v", st.evm.Context.BlobBaseFee)
			}
			blobFee := new(uint256.Int).SetUint64(blobGas)

			// In practice, overflow checking is unnecessary, as blobBaseFee cannot exceed
			// BlobGasFeeCap. However, in eth_call it is still possible for users to specify
			// an excessively large blob base fee and bypass the blob base fee validation.
			_, overflow = blobFee.MulOverflow(blobFee, blobBaseFee)
			if overflow {
				return fmt.Errorf("%w: address %v required balance exceeds 256 bits", ErrInsufficientFunds, st.msg.From.Hex())
			}
			_, overflow = mgval.AddOverflow(mgval, blobFee)
			if overflow {
				return fmt.Errorf("%w: address %v required balance exceeds 256 bits", ErrInsufficientFunds, st.msg.From.Hex())
			}
		}
	}
	if have, want := st.state.GetBalance(st.msg.From), balanceCheck; have.Cmp(want) < 0 {
		return fmt.Errorf("%w: address %v have %v want %v", ErrInsufficientFunds, st.msg.From.Hex(), have, want)
	}
	// Deduct the gas cost from the sender's balance
	st.state.SubBalance(st.msg.From, mgval, tracing.BalanceDecreaseGasBuy)
	return nil
}

// initRuntimeGasBudget initializes the transaction's running gas budget with the
// gas remaining after the intrinsic cost has been deducted.
//
// After Amsterdam (EIP-8037) the intrinsic cost counts towards the EIP-7825
// execution-gas cap:
//
//	evm_gas              = tx.gas - intrinsic_gas
//	execution_gas_budget = TX_MAX_GAS_LIMIT - intrinsic_gas
//	gas_left             = min(execution_gas_budget, evm_gas)
//	state_gas_reservoir  = evm_gas - gas_left
func (st *stateTransition) initRuntimeGasBudget(rules params.Rules, intrinsicGas uint64) {
	evmGas := st.msg.GasLimit - intrinsicGas
	gasLeft := evmGas
	if rules.IsAmsterdam && !st.msg.skipExecutionGasCap {
		gasLeft = min(params.MaxTxGas-intrinsicGas, evmGas)
	}
	st.gasRemaining = vm.NewGasBudget(gasLeft, evmGas-gasLeft)

	if st.evm.Config.Tracer.HasGasHook() {
		st.evm.Config.Tracer.EmitGasChange(tracing.Gas{}, tracing.Gas{Execution: st.msg.GasLimit}, tracing.GasChangeTxInitialBalance)
		st.evm.Config.Tracer.EmitGasChange(tracing.Gas{Execution: st.msg.GasLimit}, st.gasRemaining.AsTracing(), tracing.GasChangeTxIntrinsicGas)
	}
}

// preCheck performs all pre-execution validation that does not require
// the EVM to run, then ends by calling buyGas to lock ether for prepay.
// It returns a consensus error if any of the following fail:
//
//   - Sender nonce matches state and is not at 2^64-1 (EIP-2681).
//
//   - EIP-7825 per-tx gas-limit cap on Osaka chains pre-Amsterdam.
//
//   - EIP-3607 sender-is-EOA, allowing accounts whose only code is an
//     EIP-7702 delegation designator.
//
//   - EIP-1559 fee-cap, tip-cap and base-fee constraints (London+).
//
//   - Blob-tx structural checks: non-nil `To`, non-empty hash list,
//     valid KZG versioned hashes, count below `BlobTxMaxBlobs` (Osaka+).
//
//   - Blob fee-cap not below the current blob base fee (Cancun+).
//
//   - EIP-7702 set-code-tx shape: non-nil `To` and non-empty
//     authorization list.
//
//   - EIP-3860 init code size cap on create transactions (Shanghai+,
//     with the raised Amsterdam cap).
//
//   - Insufficient block gas budget for including the transaction.
//
// The SkipNonceCheck / SkipEOACheck / SkipGasLimitCapCheck / NoBaseFee flags
// bypass subsets of these checks for simulation paths (eth_call, eth_estimateGas).
func (st *stateTransition) preCheck(rules params.Rules) error {
	// Only check transactions that are not fake
	msg := st.msg
	if !msg.skipNonceCheck {
		// Make sure this transaction's nonce is correct.
		stNonce := st.state.GetNonce(msg.From)
		if msgNonce := msg.Nonce; stNonce < msgNonce {
			return fmt.Errorf("%w: address %v, tx: %d state: %d", ErrNonceTooHigh,
				msg.From.Hex(), msgNonce, stNonce)
		} else if stNonce > msgNonce {
			return fmt.Errorf("%w: address %v, tx: %d state: %d", ErrNonceTooLow,
				msg.From.Hex(), msgNonce, stNonce)
		} else if stNonce+1 < stNonce {
			return fmt.Errorf("%w: address %v, nonce: %d", ErrNonceMax,
				msg.From.Hex(), stNonce)
		}
	}
	if !msg.skipGasLimitCapCheck {
		// Verify tx gas limit does not exceed the EIP-8037 total cap, or the EIP-7825 cap before it.
		if err := CheckGasLimitCap(msg.GasLimit, rules); err != nil {
			return err
		}
	}
	// Make sure the sender is an EOA. Frame transaction senders are exempt
	// from EIP-3607: smart accounts are the point.
	if !msg.skipEOACheck && msg.Frames == nil {
		code := st.state.GetCode(msg.From)

		// EIP-7702 exempts the delegation designator from EIP-3607, from Prague on.
		// An EIP-7851 delegation is not exempt, since its ECDSA key is disabled.
		if len(code) > 0 && !(types.IsEIP7702Delegation(code) && rules.IsPrague) {
			return fmt.Errorf("%w: address %v, len(code): %d", ErrSenderNoEOA, msg.From.Hex(), len(code))
		}
	}
	// Make sure that transaction gasFeeCap is greater than the baseFee (post london)
	if rules.IsLondon {
		// Skip the checks if gas fields are zero and baseFee was explicitly disabled (eth_call)
		skipCheck := st.evm.Config.NoBaseFee && msg.GasFeeCap.BitLen() == 0 && msg.GasTipCap.BitLen() == 0
		if msg.Frames != nil {
			// Frame transactions cap their total fee, not their price per
			// gas.
			if err := st.checkFrameFeeBudget(); err != nil {
				return err
			}
		} else if !skipCheck {
			if msg.GasFeeCap.Cmp(msg.GasTipCap) < 0 {
				return fmt.Errorf("%w: address %v, maxPriorityFeePerGas: %s, maxFeePerGas: %s", ErrTipAboveFeeCap,
					msg.From.Hex(), msg.GasTipCap, msg.GasFeeCap)
			}
			// This will panic if baseFee is nil, but basefee presence is verified
			// as part of header validation.
			if !st.prefixOnly && msg.GasFeeCap.CmpBig(st.evm.Context.BaseFee) < 0 {
				return fmt.Errorf("%w: address %v, maxFeePerGas: %s, baseFee: %s", ErrFeeCapTooLow,
					msg.From.Hex(), msg.GasFeeCap, st.evm.Context.BaseFee)
			}
		}
	}
	// Check that the access list is only present once EIP-2930 is active
	if msg.AccessList != nil && !rules.IsBerlin {
		return fmt.Errorf("%w: access list tx (sender %v)", ErrTxTypeNotSupported, msg.From)
	}
	// Check that the blob fee cap is only present once EIP-4844 is active
	if msg.BlobGasFeeCap != nil && !rules.IsCancun {
		return fmt.Errorf("%w: blob tx (sender %v)", ErrTxTypeNotSupported, msg.From)
	}
	// Check the blob version validity
	if msg.BlobHashes != nil {
		if !rules.IsCancun {
			return fmt.Errorf("%w: blob tx (sender %v)", ErrTxTypeNotSupported, msg.From)
		}
		// The to field of a blob tx type is mandatory, and a `BlobTx` transaction internally
		// has it as a non-nillable value, so any msg derived from blob transaction has it non-nil.
		// However, messages created through RPC (eth_call) don't have this restriction.
		// Frame transactions have no top-level destination and may carry an
		// empty blob hash list.
		if msg.To == nil && msg.Frames == nil {
			return ErrBlobTxCreate
		}
		if len(msg.BlobHashes) == 0 && msg.Frames == nil {
			return ErrMissingBlobHashes
		}
		if rules.IsOsaka && len(msg.BlobHashes) > params.BlobTxMaxBlobs {
			return ErrTooManyBlobs
		}
		for i, hash := range msg.BlobHashes {
			if !kzg4844.IsValidVersionedHash(hash[:]) {
				return fmt.Errorf("blob %d has invalid hash version", i)
			}
		}
	}
	// Check that the user is paying at least the current blob fee. Frame
	// transactions pay their blob fee from their fee budget instead.
	if rules.IsCancun && msg.Frames == nil {
		if st.blobGasUsed() > 0 {
			// Skip the checks if gas fields are zero and blobBaseFee was explicitly disabled (eth_call)
			skipCheck := st.evm.Config.NoBaseFee && msg.BlobGasFeeCap.BitLen() == 0
			if !skipCheck {
				// This will panic if blobBaseFee is nil, but blobBaseFee presence
				// is verified as part of header validation.
				if msg.BlobGasFeeCap.CmpBig(st.evm.Context.BlobBaseFee) < 0 {
					return fmt.Errorf("%w: address %v blobGasFeeCap: %v, blobBaseFee: %v", ErrBlobFeeCapTooLow,
						msg.From.Hex(), msg.BlobGasFeeCap, st.evm.Context.BlobBaseFee)
				}
			}
		}
	}
	// Check that EIP-7702 authorization list signatures are well formed.
	if msg.SetCodeAuthorizations != nil {
		if !rules.IsPrague {
			return fmt.Errorf("%w: setcode tx (sender %v)", ErrTxTypeNotSupported, msg.From)
		}
		if err := CheckSetCodeTx(msg.To, msg.SetCodeAuthorizations); err != nil {
			return fmt.Errorf("%w (sender %v)", err, msg.From)
		}
	}
	// Check whether the init code size has been exceeded (EIP-3860).
	if msg.To == nil {
		if err := vm.CheckMaxInitCodeSize(&rules, uint64(len(msg.Data))); err != nil {
			return err
		}
	}
	// Reserve the gas budget in the block gas pool
	var err error
	if st.msg.Frames != nil {
		// Frame transactions reserve their block gas per dimension in
		// buyGas.
	} else if rules.IsAmsterdam {
		executionGas := st.msg.GasLimit
		if !st.msg.skipExecutionGasCap {
			executionGas = min(executionGas, params.MaxTxGas)
		}
		err = st.gp.CheckGasAmsterdam(executionGas, st.msg.GasLimit)
	} else {
		err = st.gp.CheckGasLegacy(st.msg.GasLimit)
	}
	if err != nil {
		return err
	}
	return st.buyGas()
}

// CheckGasLimitCap checks the tx gas limit against the EIP-8037 total cap, or the EIP-7825 cap before it.
func CheckGasLimitCap(gasLimit uint64, rules params.Rules) error {
	if rules.IsAmsterdam && gasLimit > params.MaxTxTotalGas {
		return fmt.Errorf("%w (cap: %d, tx: %d)", ErrGasLimitTooHigh, params.MaxTxTotalGas, gasLimit)
	}
	if !rules.IsAmsterdam && rules.IsOsaka && gasLimit > params.MaxTxGas {
		return fmt.Errorf("%w (cap: %d, tx: %d)", ErrGasLimitTooHigh, params.MaxTxGas, gasLimit)
	}
	return nil
}

// CheckSetCodeTx checks that an EIP-7702 tx has a recipient and a non-empty authorization list.
func CheckSetCodeTx(to *common.Address, authList []types.SetCodeAuthorization) error {
	if to == nil {
		return ErrSetCodeTxCreate
	}
	if len(authList) == 0 {
		return ErrEmptyAuthList
	}
	return nil
}

// execute transitions the state by applying the current message and
// returns the EVM execution result with the following fields:
//
//   - used gas: total gas used, including gas refunded
//   - peak used gas: maximum gas used before applying refunds
//   - returndata: data returned by the EVM
//   - execution error: EVM-level errors that abort execution, such as
//     ErrOutOfGas or ErrExecutionReverted
//
// If a consensus error is encountered, it is returned directly with a
// nil EVM execution result.
func (st *stateTransition) execute() (*ExecutionResult, error) {
	var (
		msg              = st.msg
		rules            = st.evm.ChainConfig().Rules(st.evm.Context.BlockNumber, st.evm.Context.Random != nil, st.evm.Context.Time)
		isFrameTx        = msg.Frames != nil
		contractCreation = msg.To == nil && !isFrameTx
	)
	// Validate the message and pre-pay gas.
	if err := st.preCheck(rules); err != nil {
		return nil, err
	}
	var (
		intrinsicGas, floorDataGas uint64
		err                        error
	)
	if isFrameTx {
		intrinsicGas, floorDataGas, err = CheckFrameTxIntrinsicGas(msg.Frames, msg.From, msg.GasLimit, rules)
	} else {
		intrinsicGas, floorDataGas, err = CheckIntrinsicGas(msg.Data, msg.AccessList, msg.SetCodeAuthorizations, msg.From, msg.To, msg.Value, msg.GasLimit, rules, msg.skipExecutionGasCap)
	}
	if err != nil {
		return nil, err
	}
	// Top-call affordability, the sender must still be able to cover the value
	// transfer of the top frame after gas pre-pay.
	value := msg.Value
	if value == nil {
		value = new(uint256.Int)
	}
	if !value.IsZero() && !st.evm.Context.CanTransfer(st.state, msg.From, value) {
		return nil, fmt.Errorf("%w: address %v", ErrInsufficientFundsForTransfer, msg.From.Hex())
	}

	// Execute the preparatory steps for state transition which includes:
	// - prepare accessList(post-berlin)
	// - reset transient storage(EIP-1153)
	// - enable block-level accessList construction (EIP-7928)
	st.state.Prepare(rules, msg.From, st.evm.Context.Coinbase, msg.To, vm.ActivePrecompiles(rules), msg.AccessList)

	// Initialize the running gas budget with the post-intrinsic remainder.
	// Frame transactions carry no transaction-level budget: each frame runs
	// against its own declared per-dimension budgets and settlement derives
	// from the frame receipts.
	if !isFrameTx {
		st.initRuntimeGasBudget(rules, intrinsicGas)
	}

	// Execute the top-most frame, or the frame sequence of an EIP-8141
	// frame transaction.
	var (
		ret   []byte
		vmerr error // vm errors do not effect consensus

		framePayer    *common.Address
		frameReceipts []types.FrameReceipt
	)
	switch {
	case isFrameTx:
		// The frame context stays installed through gas settlement, which
		// refunds the payer.
		prevOrigin := st.evm.TxContext.Origin
		prevFrameContext := st.evm.TxContext.FrameContext
		defer func() {
			st.evm.TxContext.Origin = prevOrigin
			st.evm.TxContext.FrameContext = prevFrameContext
		}()
		framePayer, frameReceipts, err = st.applyFrames(rules)
		if err != nil {
			return nil, err
		}
		if st.prefixOnly {
			return nil, nil
		}
	case contractCreation:
		ret, vmerr = st.executeCreate(rules, value)
	default:
		ret, vmerr = st.executeCall(rules, value)
	}
	// Write the delegations recorded by SETSELFDELEGATE now that the top-level
	// frame is over (EIP-7851). A failed frame has already reverted them. The
	// frames of a frame transaction each wrote theirs as they ended.
	if !isFrameTx && vmerr == nil {
		st.state.ApplyPendingDelegations()
	}

	// Settle down the gas usage and refund the ETH back if any remaining
	var (
		gasUsed, peakUsed uint64
		gasUsage          *tracing.TxGasUsage
		framePriorityFee  *uint256.Int
	)
	if isFrameTx {
		gasUsed, peakUsed, framePriorityFee, gasUsage, err = st.settleFrameGas(frameReceipts, floorDataGas)
	} else {
		gasUsed, peakUsed, gasUsage, err = st.settleGas(rules, floorDataGas)
	}
	if err != nil {
		return nil, err
	}

	// Pay the effective transaction fee to the specific coinbase
	var fee *uint256.Int
	if isFrameTx {
		// The frame settlement capped the priority fee by the escrow.
		fee = framePriorityFee
	} else {
		effectiveTip := msg.GasPrice
		if rules.IsLondon {
			baseFee, overflow := uint256.FromBig(st.evm.Context.BaseFee)
			if overflow {
				return nil, fmt.Errorf("invalid baseFee: %v", st.evm.Context.BaseFee)
			}
			effectiveTip = new(uint256.Int).Sub(msg.GasPrice, baseFee)
		}
		if st.evm.Config.NoBaseFee && msg.GasFeeCap.Sign() == 0 && msg.GasTipCap.Sign() == 0 {
			// Zero the tip when NoBaseFee is set and the fee fields are 0. This avoids
			// a negative effectiveTip when simulating calls, while the coinbase is
			// still accessed like in a real block.
			effectiveTip = new(uint256.Int)
		}
		fee = new(uint256.Int).SetUint64(gasUsed)
		fee.Mul(fee, effectiveTip)
	}
	st.state.AddBalance(st.evm.Context.Coinbase, fee, tracing.BalanceIncreaseRewardTransactionFee)

	return &ExecutionResult{
		UsedGas:       gasUsed,
		MaxUsedGas:    peakUsed,
		Err:           vmerr,
		ReturnData:    ret,
		GasUsage:      gasUsage,
		FramePayer:    framePayer,
		FrameReceipts: frameReceipts,
	}, nil
}

// CheckIntrinsicGas computes the intrinsic gas and calldata floor and checks them
// against the gas limit and the protocol's execution gas cap.
func CheckIntrinsicGas(data []byte, accessList types.AccessList, authList []types.SetCodeAuthorization, from common.Address, to *common.Address, value *uint256.Int, gasLimit uint64, rules params.Rules, skipExecutionGasCap bool) (uint64, uint64, error) {
	// Calculate the intrinsic gas of this transaction and make sure the gas limit
	// is sufficient to cover that.
	intrinsicGas, err := IntrinsicGas(data, accessList, authList, from, to, value, rules)
	if err != nil {
		return 0, 0, err
	}
	if gasLimit < intrinsicGas {
		return 0, 0, fmt.Errorf("%w: have %d, want %d", ErrIntrinsicGas, gasLimit, intrinsicGas)
	}
	// Validate the EIP-7623 calldata floor against the gas limit. The floor inflates
	// the total gas usage at tx end, so the gas limit must be sufficient to cover that.
	var floorDataGas uint64
	if rules.IsPrague {
		floorDataGas, err = FloorDataGas(rules, from, to, value, data, accessList)
		if err != nil {
			return 0, 0, err
		}
		// Make sure the transaction has sufficient gas allowance to
		// pay the floor cost.
		if gasLimit < floorDataGas {
			return 0, 0, fmt.Errorf("%w: have %d, want %d", ErrFloorDataGas, gasLimit, floorDataGas)
		}
	}
	// In Amsterdam, the transaction gas limit is allowed to exceed
	// params.MaxTxGas, but the intrinsic cost and calldata floor
	// cost is still capped by it.
	if rules.IsAmsterdam && !skipExecutionGasCap && max(intrinsicGas, floorDataGas) > params.MaxTxGas {
		return 0, 0, fmt.Errorf("%w: intrinsic cost %v, floor: %v", ErrFloorDataGas, intrinsicGas, floorDataGas)
	}
	return intrinsicGas, floorDataGas, nil
}

// CheckFrameTxIntrinsicGas is the frame transaction counterpart of
// CheckIntrinsicGas: it computes the intrinsic gas and calldata floor of the
// frames and checks them against the derived gas limit. The execution
// dimension alone is capped by params.MaxTxGas; the frames' state budgets
// are bounded by the encoding limit and the block capacity.
func CheckFrameTxIntrinsicGas(frames []types.Frame, from common.Address, gasLimit uint64, rules params.Rules) (uint64, uint64, error) {
	intrinsicGas, err := FrameTxIntrinsicGas(frames, from)
	if err != nil {
		return 0, 0, err
	}
	if gasLimit < intrinsicGas {
		return 0, 0, fmt.Errorf("%w: have %d, want %d", ErrIntrinsicGas, gasLimit, intrinsicGas)
	}
	var floorDataGas uint64
	if rules.IsPrague {
		floorDataGas, err = types.FrameTxFloorGas(frames, from)
		if err != nil {
			return 0, 0, err
		}
		if gasLimit < floorDataGas {
			return 0, 0, fmt.Errorf("%w: have %d, want %d", ErrFloorDataGas, gasLimit, floorDataGas)
		}
	}
	if rules.IsAmsterdam && max(intrinsicGas, floorDataGas) > params.MaxTxGas {
		return 0, 0, fmt.Errorf("%w: intrinsic cost %v, floor: %v", ErrFloorDataGas, intrinsicGas, floorDataGas)
	}
	return intrinsicGas, floorDataGas, nil
}

// executeCreate runs the top-level frame of a contract-creation transaction
// and returns the EVM return data and the frame-level execution error.
func (st *stateTransition) executeCreate(rules params.Rules, value *uint256.Int) ([]byte, error) {
	msg := st.msg

	var chargedCreation bool
	if rules.IsAmsterdam {
		addr := crypto.CreateAddress(msg.From, st.state.GetNonce(msg.From))
		if st.state.Empty(addr) {
			if !st.chargeRuntimeGas(vm.GasCosts{StateGas: params.AccountCreationSize * st.evm.Context.CostPerStateByte}) {
				// The nonce increment normally performed inside evm.Create
				// must still happen for the included transaction.
				st.state.SetNonce(msg.From, st.state.GetNonce(msg.From)+1, tracing.NonceChangeContractCreator)

				st.haltTopFrame(vm.CREATE, addr, msg.Data, value)
				return nil, vm.ErrOutOfGas
			}
			chargedCreation = true
		}
	}
	// The first frame is entered with the gas remaining after the runtime
	// charges.
	prior := st.gasRemaining
	child := st.gasRemaining.ForwardAll()
	st.traceBudgetChange(prior, tracing.GasChangeTxGasForwarded)

	ret, _, result, vmerr := st.evm.Create(msg.From, msg.Data, child, value)
	st.gasRemaining.Absorb(result, st.evm.Config.Tracer)

	// If the contract creation failed (e.g. the initcode reverted or halted),
	// refill the account-creation state gas charged at runtime.
	if rules.IsAmsterdam && chargedCreation && vmerr != nil {
		prior = st.gasRemaining
		st.gasRemaining.RefundState(params.AccountCreationSize * st.evm.Context.CostPerStateByte)
		st.traceBudgetChange(prior, tracing.GasChangeRefundAccountCreation)
	}
	// If the top-most frame halted, drain the leftover execution gas rather
	// than returning it to the sender. The frame exit itself already burned
	// its gas left, but the refill above repays the execution gas the charge
	// originally borrowed, and on a halt that repayment must be burned as
	// well. The state dimension is left untouched.
	if rules.IsAmsterdam && vmerr != nil && vmerr != vm.ErrExecutionReverted {
		prior = st.gasRemaining
		st.gasRemaining.DrainExecution()
		st.traceBudgetChange(prior, tracing.GasChangeCallFailedExecution)
	}
	return ret, vmerr
}

// executeCall runs the top-level frame of a message-call transaction and
// returns the EVM return data and the frame-level execution error.
func (st *stateTransition) executeCall(rules params.Rules, value *uint256.Int) ([]byte, error) {
	msg := st.msg

	// Increment the nonce for the next transaction.
	st.state.SetNonce(msg.From, st.state.GetNonce(msg.From)+1, tracing.NonceChangeEoACall)

	if rules.IsAmsterdam {
		snapshot := st.state.Snapshot()
		if !st.applyAuthorizations(rules, st.msg.SetCodeAuthorizations) {
			st.state.RevertToSnapshot(snapshot)
			st.haltTopFrame(vm.CALL, st.to(), msg.Data, value)
			return nil, vm.ErrOutOfGas
		}
		if !st.chargeCallRecipientEIP2780(value) {
			st.state.RevertToSnapshot(snapshot)
			st.haltTopFrame(vm.CALL, st.to(), msg.Data, value)
			return nil, vm.ErrOutOfGas
		}
	} else {
		// Apply EIP-7702 authorizations.
		st.applyAuthorizations(rules, msg.SetCodeAuthorizations)

		// Perform convenience warming of sender's delegation target. Although the
		// sender is already warmed in Prepare(..), it's possible a delegation to
		// the account was deployed during this transaction. To handle correctly,
		// simply wait until the final state of delegations is determined before
		// performing the resolution and warming.
		if addr, ok := types.ParseDelegation(st.state.GetCode(*msg.To)); ok {
			st.state.AddAddressToAccessList(addr)
		}
	}
	prior := st.gasRemaining
	child := st.gasRemaining.ForwardAll()
	st.traceBudgetChange(prior, tracing.GasChangeTxGasForwarded)

	ret, result, vmerr := st.evm.Call(msg.From, st.to(), msg.Data, child, value)
	st.gasRemaining.Absorb(result, st.evm.Config.Tracer)

	// If the call frame reverts or halts exceptionally, the charged state-gas
	// is refilled back to the state reservoir in Amsterdam.
	if rules.IsAmsterdam && vmerr != nil && !value.IsZero() && st.evm.StateDB.Empty(st.to()) {
		prior = st.gasRemaining
		st.gasRemaining.RefundState(params.AccountCreationSize * st.evm.Context.CostPerStateByte)
		st.traceBudgetChange(prior, tracing.GasChangeRefundAccountCreation)
	}
	// If the top-most frame halted, drain the leftover execution gas rather
	// than returning it to the sender. The frame exit itself already burned
	// its gas left, but the refill above repays the execution gas the charge
	// originally borrowed, and on a halt that repayment must be burned as
	// well.
	if rules.IsAmsterdam && vmerr != nil && vmerr != vm.ErrExecutionReverted {
		prior = st.gasRemaining
		st.gasRemaining.DrainExecution()
		st.traceBudgetChange(prior, tracing.GasChangeCallFailedExecution)
	}
	return ret, vmerr
}

// haltTopFrame halts the transaction before its first frame is entered: the
// execution gas is burned and the reservoir kept, as for any halted frame.
func (st *stateTransition) haltTopFrame(typ vm.OpCode, to common.Address, input []byte, value *uint256.Int) {
	entryGas := st.gasRemaining
	st.gasRemaining = entryGas.ExitHalt()
	endGas := st.gasRemaining

	tracer := st.evm.Config.Tracer
	if tracer == nil {
		return
	}
	tracer.EmitGasChange(entryGas.AsTracing(), tracing.Gas{}, tracing.GasChangeTxGasForwarded)
	tracer.EmitEnter(0, byte(typ), st.msg.From, to, input, entryGas.AsTracing(), value.ToBig())
	tracer.EmitGasChange(tracing.Gas{}, entryGas.AsTracing(), tracing.GasChangeCallInitialBalance)
	tracer.EmitGasChange(entryGas.AsTracing(), endGas.AsTracing(), tracing.GasChangeCallFailedExecution)

	// A frame's gas events always end at zero: whatever it did not burn goes back
	// to the caller, which for the top frame is the transaction itself.
	handover := !endGas.IsZero()
	if handover {
		tracer.EmitGasChange(endGas.AsTracing(), tracing.Gas{}, tracing.GasChangeCallLeftOverReturned)
	}
	tracer.EmitExit(0, nil, entryGas.AsTracing(), endGas.AsTracing(), tracing.FrameGasUsage{}, vm.VMErrorFromErr(vm.ErrOutOfGas), true)

	// Handover the remaining gas back to the transaction itself.
	if handover {
		tracer.EmitGasChange(tracing.Gas{}, endGas.AsTracing(), tracing.GasChangeCallLeftOverRefunded)
	}
}

// traceBudgetChange reports a change to the transaction's own gas budget. These
// happen outside any EVM frame, which emits no events of its own for them.
func (st *stateTransition) traceBudgetChange(prior vm.GasBudget, reason tracing.GasChangeReason) {
	if st.evm.Config.Tracer.HasGasHook() {
		if pt, rt := prior.AsTracing(), st.gasRemaining.AsTracing(); pt != rt {
			st.evm.Config.Tracer.EmitGasChange(pt, rt, reason)
		}
	}
}

// chargeRuntimeGas deducts an EIP-2780 runtime charge from the transaction's
// gas budget and reports whether the budget covered it.
func (st *stateTransition) chargeRuntimeGas(cost vm.GasCosts) bool {
	prior, ok := st.gasRemaining.Charge(cost)
	if !ok {
		return false
	}
	if st.evm.Config.Tracer.HasGasHook() {
		st.evm.Config.Tracer.EmitGasChange(prior.AsTracing(), st.gasRemaining.AsTracing(), tracing.GasChangeTxRuntimeGas)
	}
	return true
}

// chargeCallRecipientEIP2780 applies the EIP-2780 runtime charges for the
// top-level recipient of a message-call transaction, before the first frame is
// entered:
//
//   - if the recipient is EIP-161 empty and the transaction carries value,
//     the durable state growth of the new account;
//
//   - if the recipient is an EIP-7702 delegated account, resolving the
//     delegation loads the target's code: a cold account access, or a warm
//     access if the target is already warm.
//
// Each charge is deducted before the state access it prices is performed:
// under EIP-7928 every account load is recorded in the block access list, so
// an access the budget cannot cover must not happen at all.
func (st *stateTransition) chargeCallRecipientEIP2780(value *uint256.Int) bool {
	to := *st.msg.To

	// This runs in the topmost frame before any bytecode executes, non-existence
	// is equivalent with EIP-161-empty, as no preceding operation can leave a
	// transient EIP-161-empty account (such as zero-value transfer).
	if !value.IsZero() && st.state.Empty(to) {
		if !st.chargeRuntimeGas(vm.GasCosts{StateGas: params.AccountCreationSize * st.evm.Context.CostPerStateByte}) {
			return false
		}
	}
	// A delegation at a protocol verifier's address is not followed (EIP-8141).
	if target, delegated := types.ParseDelegation(st.state.GetCode(to)); delegated && !st.evm.IsProtocolVerifier(to) {
		// Pay the delegation-target access before the target is warmed and
		// its code resolved (loaded).
		cost := vm.GasCosts{ExecutionGas: params.ColdAccountAccessAmsterdam}
		if st.state.AddressInAccessList(target) {
			cost.ExecutionGas = params.WarmAccountAccessAmsterdam
		}
		if !st.chargeRuntimeGas(cost) {
			return false
		}
		st.state.AddAddressToAccessList(target)

		// Record the delegation in the block level accessList explicitly
		st.state.GetCode(target)
	}
	return true
}

// settleGas finalizes the per-tx gas accounting after EVM execution:
//
//   - Snapshots the EIP-8037 block-level 2D figures (tx_execution_gas,
//     tx_state_gas) before any refund.
//   - Computes the receipt scalar tx_gas_used by applying the EIP-3529
//     refund and the EIP-7623 calldata floor.
//   - Charges the block gas pool (2D under Amsterdam, scalar pre-Amsterdam).
//   - Refunds the leftover gas to the sender as ETH.
//
// Under Amsterdam it also returns the settlement for tracers.
func (st *stateTransition) settleGas(rules params.Rules, floorDataGas uint64) (gasUsed, peakUsed uint64, usage *tracing.TxGasUsage, err error) {
	if st.gasRemaining.UsedStateGas < 0 {
		return 0, 0, nil, fmt.Errorf("negative topmost frame state gas usage, %d", st.gasRemaining.UsedStateGas)
	}
	txStateGas := uint64(st.gasRemaining.UsedStateGas)

	// EIP-8037:
	// tx_gas_used_before_refund = tx.gas - tx_output.gas_left - tx_output.state_gas_reservoir
	// tx_state_gas = tx_output.execution_state_gas_used
	// tx_execution_gas = max(tx_gas_used_before_refund - tx_state_gas, calldata_floor_gas_cost)
	//
	// From here on the two pools are one refundable amount: the refund and the
	// calldata floor apply to the total, and the sender is paid the total. The
	// settlement events below therefore carry it in the execution slot alone.
	gasLeft := st.gasRemaining.ExecutionGas + st.gasRemaining.StateGas
	gasUsedBeforeRefund := st.msg.GasLimit - gasLeft

	if gasUsedBeforeRefund < txStateGas {
		return 0, 0, nil, fmt.Errorf("negative topmost frame execution gas usage, total: %d, state: %d", gasUsedBeforeRefund, txStateGas)
	}
	txExecutionGas := max(gasUsedBeforeRefund-txStateGas, floorDataGas)

	// EIP-3529: tx_gas_refund = min(tx_gas_used_before_refund/5, refund_counter).
	refund := st.calcRefund(gasUsedBeforeRefund)
	if st.evm.Config.Tracer.HasGasHook() {
		st.evm.Config.Tracer.EmitGasChange(tracing.Gas{Execution: gasLeft}, tracing.Gas{Execution: gasLeft + refund}, tracing.GasChangeTxRefunds)
	}
	gasLeft += refund
	gasUsed = gasUsedBeforeRefund - refund

	// EIP-7623: tx_gas_used = max(tx_gas_used_after_refund, calldata_floor).
	peakUsed = gasUsedBeforeRefund
	if rules.IsPrague && gasUsed < floorDataGas {
		diff := floorDataGas - gasUsed
		if st.evm.Config.Tracer.HasGasHook() {
			st.evm.Config.Tracer.EmitGasChange(tracing.Gas{Execution: gasLeft}, tracing.Gas{Execution: gasLeft - diff}, tracing.GasChangeTxDataFloor)
		}
		gasLeft -= diff
		gasUsed = floorDataGas
		peakUsed = max(peakUsed, floorDataGas)
	}

	// Settle down the final gas consumption in the block-level pool
	if rules.IsAmsterdam {
		if err = st.gp.ChargeGasAmsterdam(txExecutionGas, txStateGas, gasUsed); err != nil {
			return 0, 0, nil, err
		}
		usage = &tracing.TxGasUsage{
			Block:  tracing.Gas{Execution: txExecutionGas, State: txStateGas},
			Refund: refund,
		}
	} else {
		if err = st.gp.ChargeGasLegacy(gasLeft, gasUsed); err != nil {
			return 0, 0, nil, err
		}
	}

	// Refund leftover gas as ETH to the sender.
	if gasLeft > 0 {
		refund := new(uint256.Int).Mul(uint256.NewInt(gasLeft), st.msg.GasPrice)
		st.state.AddBalance(st.msg.From, refund, tracing.BalanceIncreaseGasReturn)

		if st.evm.Config.Tracer.HasGasHook() {
			st.evm.Config.Tracer.EmitGasChange(tracing.Gas{Execution: gasLeft}, tracing.Gas{}, tracing.GasChangeTxLeftOverReturned)
		}
	}
	return gasUsed, peakUsed, usage, nil
}

// settleFrameGas finalizes the gas accounting of an EIP-8141 frame
// transaction after all frames have executed. Both gas dimensions settle
// from the final receipts: each frame's unused gas is its budget less its
// receipt's usage, so gas a rollback or a later frame's refill removed from
// a receipt counts as unused without further accounting. The payer, who
// escrowed the transaction's maximum cost at APPROVE, receives back
// everything beyond the burned base fee and the returned priority fee,
// which the caller credits to the coinbase.
func (st *stateTransition) settleFrameGas(receipts []types.FrameReceipt, floorDataGas uint64) (gasUsed, peakUsed uint64, priorityFee *uint256.Int, usage *tracing.TxGasUsage, err error) {
	msg := st.msg
	standardGasLimit, err := types.FrameTxStandardGasLimit(msg.Frames, msg.From)
	if err != nil {
		return 0, 0, nil, nil, ErrGasUintOverflow
	}
	var unusedGas, txStateGas uint64
	for i := range receipts {
		limits := &msg.Frames[i].GasLimits
		if receipts[i].GasUsed > limits.Execution || receipts[i].StateGasUsed > limits.State {
			return 0, 0, nil, nil, fmt.Errorf("frame %d gas usage exceeds its budget", i)
		}
		unusedGas += limits.Execution - receipts[i].GasUsed
		unusedGas += limits.State - receipts[i].StateGasUsed
		txStateGas += receipts[i].StateGasUsed
	}
	// The settlement anchor less the gas not charged at settlement, then
	// the EIP-3529 refund capped at a fifth of the pre-refund usage.
	gasUsedBeforeRefund := standardGasLimit - unusedGas
	refund := st.calcRefund(gasUsedBeforeRefund)
	gasUsedAfterRefund := gasUsedBeforeRefund - refund

	// The EIP-7623 calldata floor binds the execution dimension alone: the
	// payer pays the post-refund usage less the final attributed state
	// gas, held to the floor, while the block accounts the pre-refund
	// usage under the same floor — storage refunds reduce what the payer
	// pays without reducing block execution gas (EIP-7778). A
	// state-dominated refund can drive the payer-facing subtraction
	// negative, which the floor clamps.
	payerExecutionGas := floorDataGas
	if gasUsedAfterRefund > txStateGas && gasUsedAfterRefund-txStateGas > floorDataGas {
		payerExecutionGas = gasUsedAfterRefund - txStateGas
	}
	blockExecutionGas := max(gasUsedBeforeRefund-txStateGas, floorDataGas)
	// The payer pays for exactly the capacity the transaction occupies
	// across both dimensions.
	gasUsed = payerExecutionGas + txStateGas
	peakUsed = max(gasUsedBeforeRefund, gasUsed)

	// Settle the final consumption in the block-level pool, per dimension.
	if err = st.gp.ChargeGasAmsterdam(blockExecutionGas, txStateGas, gasUsed); err != nil {
		return 0, 0, nil, nil, err
	}
	usage = &tracing.TxGasUsage{
		Block:  tracing.Gas{Execution: blockExecutionGas, State: txStateGas},
		Refund: refund,
	}

	// Disburse the escrow collected at APPROVE: the gas used at the base
	// fee, plus the blob gas at the blob base fee, is burned. The coinbase
	// receives the priority fee per gas on the gas used, capped by what the
	// escrow holds after the burn, and the payer gets back the rest.
	fc := st.evm.TxContext.FrameContext
	if fc.Payer == nil {
		return 0, 0, nil, nil, fmt.Errorf("%w: no frame approved gas payment", ErrFrameTxInvalidExecution)
	}
	baseFee, overflow := uint256.FromBig(st.evm.Context.BaseFee)
	if overflow {
		return 0, 0, nil, nil, fmt.Errorf("invalid baseFee: %v", st.evm.Context.BaseFee)
	}
	burned := new(uint256.Int).SetUint64(gasUsed)
	if baseFee != nil {
		burned.Mul(burned, baseFee)
	} else {
		burned.Clear()
	}
	if blobGas := st.blobGasUsed(); blobGas > 0 {
		blobBaseFee, overflow := uint256.FromBig(st.evm.Context.BlobBaseFee)
		if overflow {
			return 0, 0, nil, nil, fmt.Errorf("invalid blobBaseFee: %v", st.evm.Context.BlobBaseFee)
		}
		blobFee := new(uint256.Int).SetUint64(blobGas)
		blobFee.Mul(blobFee, blobBaseFee)
		burned.Add(burned, blobFee)
	}
	// The fee budget check bounds the burn by the escrow, gas used being
	// at most max_gas.
	if burned.Gt(fc.MaxCost) {
		return 0, 0, nil, nil, fmt.Errorf("frame transaction fee exceeds collected maximum: %v > %v", burned, fc.MaxCost)
	}
	left := new(uint256.Int).Sub(fc.MaxCost, burned)
	priorityFee = new(uint256.Int).SetUint64(gasUsed)
	if _, overflow := priorityFee.MulOverflow(priorityFee, msg.GasTipCap); overflow || priorityFee.Gt(left) {
		priorityFee.Set(left)
	}
	st.state.AddBalance(*fc.Payer, left.Sub(left, priorityFee), tracing.BalanceIncreaseGasReturn)
	if st.evm.Config.Tracer.HasGasHook() {
		st.evm.Config.Tracer.EmitGasChange(tracing.Gas{Execution: unusedGas + refund}, tracing.Gas{}, tracing.GasChangeTxLeftOverReturned)
	}
	return gasUsed, peakUsed, priorityFee, usage, nil
}

// validateAuthorization validates an EIP-7702 authorization against the state.
func (st *stateTransition) validateAuthorization(auth *types.SetCodeAuthorization) (authority common.Address, err error) {
	// Verify chain ID is null or equal to current chain ID.
	if !auth.ChainID.IsZero() && auth.ChainID.CmpBig(st.evm.ChainConfig().ChainID) != 0 {
		return authority, ErrAuthorizationWrongChainID
	}
	// Limit nonce to 2^64-1 per EIP-2681.
	if auth.Nonce+1 < auth.Nonce {
		return authority, ErrAuthorizationNonceOverflow
	}
	// Validate signature values and recover authority.
	authority, err = auth.Authority()
	if err != nil {
		return authority, fmt.Errorf("%w: %v", ErrAuthorizationInvalidSignature, err)
	}
	// Check the authority account
	//  1) doesn't have code or has existing delegation
	//  2) matches the auth's nonce
	//
	// Note it is added to the access list even if the authorization is invalid.
	st.state.AddAddressToAccessList(authority)
	code := st.state.GetCode(authority)

	// An EIP-7851 delegation fails this check, so its ECDSA key can't authorize.
	if len(code) != 0 && !types.IsEIP7702Delegation(code) {
		return authority, ErrAuthorizationDestinationHasCode
	}
	if have := st.state.GetNonce(authority); have != auth.Nonce {
		return authority, ErrAuthorizationNonceMismatch
	}
	return authority, nil
}

// authTracking tracks the charges already paid for an authority by earlier
// authorizations in the same transaction.
type authTracking struct {
	written         bool // first-write ACCOUNT_WRITE surcharge paid
	authBaseCovered bool // indicator exists at tx start, or paid earlier
}

// applyAuthorization applies an EIP-7702 code delegation to the state.
func (st *stateTransition) applyAuthorization(rules params.Rules, auth *types.SetCodeAuthorization, authorities map[common.Address]*authTracking) error {
	authority, err := st.validateAuthorization(auth)
	if err != nil {
		return err
	}
	oldDelegation, curDelegated := types.ParseDelegation(st.state.GetCode(authority))

	if !rules.IsAmsterdam {
		if st.state.Exist(authority) {
			st.state.AddRefund(params.CallNewAccountGas - params.TxAuthTupleGas)
		}
	} else {
		// EIP-2780: charge the state-dependent authorization costs at runtime.
		// The authority's cold access was already charged unconditionally at the
		// intrinsic phase, so only state-dependent costs remain here.
		var cost vm.GasCosts

		track := authorities[authority]
		if track == nil {
			track = &authTracking{authBaseCovered: curDelegated}
			authorities[authority] = track
		}
		// Every valid authorization writes the authority account: the
		// nonce bump, and possibly the delegation indicator. The first
		// write to an account within the transaction carries the
		// first-write surcharge. At this point the accounts whose write
		// has already been paid for are:
		//
		//   - the sender: TX_BASE_COST prices its account write, and the
		//     gas prepayment and nonce bump have already happened;
		//
		//   - authorities written by preceding valid authorizations in
		//     this list, which carried the surcharge themselves;
		//
		//   - tx.to, but only when the transaction carries value:
		//     TX_VALUE_COST prepaid the recipient write at the intrinsic
		//     phase. A zero-value transaction pays no TX_VALUE_COST, so a
		//     write to tx.to here is still the first paid write.
		hasValue := st.msg.Value != nil && !st.msg.Value.IsZero()
		if !track.written && authority != st.msg.From && (authority != st.to() || !hasValue) {
			cost.ExecutionGas += params.AccountWriteAmsterdam
			track.written = true
		}
		// Durable state growth of the new account
		if st.state.Empty(authority) {
			cost.StateGas += params.AccountCreationSize * st.evm.Context.CostPerStateByte
		}
		// Charge the net-new indicator bytes at most once per authority;
		// clearing within the same transaction refunds nothing.
		if auth.Address != (common.Address{}) && !track.authBaseCovered {
			cost.StateGas += params.AuthorizationCreationSize * st.evm.Context.CostPerStateByte
			track.authBaseCovered = true
		}
		if !st.chargeRuntimeGas(cost) {
			return ErrOutOfGasRuntime
		}
	}
	// Update nonce and account code.
	st.state.SetNonce(authority, auth.Nonce+1, tracing.NonceChangeAuthorization)

	// Delegation to zero address means clear.
	if auth.Address == (common.Address{}) {
		if curDelegated {
			st.state.SetCode(authority, nil, tracing.CodeChangeAuthorizationClear)
		}
		return nil
	}
	// Install delegation to auth.Address if the delegation changed
	if !curDelegated || auth.Address != oldDelegation {
		st.state.SetCode(authority, types.AddressToEIP7702Delegation(auth.Address), tracing.CodeChangeAuthorization)
	}
	return nil
}

// applyAuthorizations applies the EIP-7702 code delegations to the state.
// It reports whether the transaction budget covered all runtime authorization
// charges.
func (st *stateTransition) applyAuthorizations(rules params.Rules, auths []types.SetCodeAuthorization) bool {
	authorities := make(map[common.Address]*authTracking)
	for _, auth := range auths {
		if err := st.applyAuthorization(rules, &auth, authorities); err == ErrOutOfGasRuntime {
			return false
		}
	}
	return true
}

// calcRefund computes the EIP-3529 refund cap against tx_gas_used_before_refund.
func (st *stateTransition) calcRefund(gasUsedBeforeRefund uint64) uint64 {
	quotient := params.RefundQuotient
	if st.evm.ChainConfig().IsLondon(st.evm.Context.BlockNumber) {
		quotient = params.RefundQuotientEIP3529
	}
	refund := gasUsedBeforeRefund / quotient
	if refund > st.state.GetRefund() {
		refund = st.state.GetRefund()
	}
	return refund
}

// blobGasUsed returns the amount of blob gas used by the message.
func (st *stateTransition) blobGasUsed() uint64 {
	return uint64(len(st.msg.BlobHashes) * params.BlobTxBlobGasPerBlob)
}

// checkFrameFeeBudget checks a frame transaction's max_fee budget against the
// block's base fees (EIP-8141): it must cover the worst-case charge, max_gas
// at the base fee plus the blob gas at the blob base fee. It derives the
// escrow the payer pays on payment approval and installs the price GASPRICE
// reports. Prefix simulation, which is not tied to the base fees of the
// including block, escrows the whole budget, the upper bound of the escrow
// at any base fees.
func (st *stateTransition) checkFrameFeeBudget() error {
	msg := st.msg
	maxFee := msg.FrameMaxFee
	if maxFee == nil {
		maxFee = new(uint256.Int)
	}
	baseFee, overflow := uint256.FromBig(st.evm.Context.BaseFee)
	if overflow {
		return fmt.Errorf("invalid baseFee: %v", st.evm.Context.BaseFee)
	}
	blobBaseFee, overflow := uint256.FromBig(st.evm.Context.BlobBaseFee)
	if overflow {
		return fmt.Errorf("invalid blobBaseFee: %v", st.evm.Context.BlobBaseFee)
	}
	if baseFee == nil {
		baseFee = new(uint256.Int)
	}
	maxCost, gasPrice, ok := types.FrameTxFeeBudget(maxFee, msg.GasTipCap, msg.GasLimit, st.blobGasUsed(), baseFee, blobBaseFee)
	switch {
	case st.prefixOnly:
		maxCost = maxFee
		if !ok {
			gasPrice = baseFee
		}
	case !ok:
		// The error text matches ErrFeeCapTooLow, the failure EIP-8141
		// fixtures classify an insufficient budget as.
		return fmt.Errorf("%w: address %v, maxFee: %s, baseFee: %s, blobBaseFee: %v", ErrFeeCapTooLow,
			msg.From.Hex(), maxFee, baseFee, st.evm.Context.BlobBaseFee)
	}
	st.frameMaxCost = maxCost
	st.evm.TxContext.GasPrice = gasPrice
	return nil
}

// Frame receipt status codes (EIP-8141).
const (
	frameStatusFailed  uint64 = 0
	frameStatusSuccess uint64 = 1
	frameStatusSkipped uint64 = 2
)

// frameLogRange records a frame's slice of the transaction's log journal.
// Log positions are indexes into the transaction's log list so that atomic
// batch rollbacks, which truncate the log journal, keep the recorded ranges
// consistent.
type frameLogRange struct {
	start, end int
}

// applyFrames executes the frame sequence of an EIP-8141 frame transaction
// as the execution stage of the state transition.
//
// Each frame executes in order as a top-level call against fresh gas pools
// holding its declared per-dimension budgets; unused gas is not available to
// later frames. Approvals granted by the APPROVE instruction accumulate in
// the transaction-scoped frame context: execution approval unlocks SENDER
// frames and payment approval collects the maximum transaction cost from
// the payer. After all frames have run a payer must have been set; gas
// settlement then refunds the payer everything beyond the actual fee.
//
// The frame context is left installed on the EVM for settlement; the caller
// is responsible for restoring it.
func (st *stateTransition) applyFrames(rules params.Rules) (*common.Address, []types.FrameReceipt, error) {
	msg := st.msg

	maxFee := msg.FrameMaxFee
	if maxFee == nil {
		maxFee = new(uint256.Int)
	}
	frameCtx := &vm.FrameContext{
		Sender:               msg.From,
		Nonce:                msg.Nonce,
		MaxPriorityFeePerGas: msg.GasTipCap,
		MaxFee:               maxFee,
		MaxCost:              st.frameMaxCost,
		SigHash:              msg.FrameSigHash,
		Frames:               msg.Frames,
		Claims:               types.FrameTxClaims(msg.Frames, msg.From, msg.FrameSigHash),
		ChargeOwners:         make(map[vm.FrameChargeKey]int),
	}
	st.evm.TxContext.FrameContext = frameCtx

	precompiles := make(map[common.Address]struct{})
	for _, addr := range vm.ActivePrecompiles(rules) {
		precompiles[addr] = struct{}{}
	}

	countLogs := func() int {
		if st.prefixOnly {
			return 0 // Prefix simulation never materializes receipt logs.
		}
		return len(st.state.GetLogs(msg.TxHash, 0, common.Hash{}, 0))
	}
	frameCount := len(msg.Frames)
	if st.prefixOnly {
		frameCount = st.prefixEnd + 1
	}

	var (
		logRanges = make([]frameLogRange, 0, frameCount)

		inBatch       bool
		skipBatch     bool
		batchStart    int
		batchSnapshot int
		batchCtx      vm.FrameContextSnapshot
		batchLogCount int
	)
	for i := range msg.Frames[:frameCount] {
		frame := &msg.Frames[i]
		frameCtx.CurrentFrame = i
		hasBatchFlag := frame.Flags&types.AtomicBatchFlag != 0

		// A frame with the atomic batch flag opens a batch that runs up to
		// and including the next frame without the flag.
		if hasBatchFlag && !inBatch {
			inBatch = true
			batchStart = i
			batchSnapshot = st.state.Snapshot()
			batchCtx = frameCtx.Snapshot()
			batchLogCount = countLogs()
		}
		terminatesBatch := inBatch && !hasBatchFlag

		if skipBatch {
			// A frame of a failed atomic batch never executes; its
			// zero-usage receipt makes its allotted gas — in both
			// dimensions — count as unused.
			logCount := countLogs()
			frameCtx.Receipts = append(frameCtx.Receipts, types.FrameReceipt{Status: frameStatusSkipped})
			logRanges = append(logRanges, frameLogRange{logCount, logCount})
			if terminatesBatch {
				inBatch, skipBatch = false, false
			}
			continue
		}

		var caller common.Address
		if frame.Mode == types.ModeSender {
			if !frameCtx.SenderApproved {
				return nil, nil, fmt.Errorf("%w: SENDER frame before execution approval", ErrFrameTxInvalidExecution)
			}
			caller = msg.From
		} else {
			caller = params.FrameTxEntryPoint
		}
		// The ORIGIN opcode returns the frame caller throughout all call
		// depths, and transient storage is discarded between frames.
		st.evm.TxContext.Origin = caller
		st.state.ClearTransientStorage()

		if frame.Mode == types.ModeProof {
			// A proof frame evaluates its verifier; if its claim does not
			// hold, the transaction is invalid. It is charged its full
			// execution budget, so its usage does not depend on the proof,
			// and it leaves nothing behind: its access sets are its own.
			if !st.verifyClaim(frameCtx, frame, precompiles) {
				return nil, nil, fmt.Errorf("%w: proof frame claim does not hold", ErrFrameTxInvalidExecution)
			}
			logCount := countLogs()
			frameCtx.Receipts = append(frameCtx.Receipts, types.FrameReceipt{Status: frameStatusSuccess, GasUsed: frame.GasLimits.Execution})
			logRanges = append(logRanges, frameLogRange{logCount, logCount})
			continue
		}

		// Checkpoint at frame entry, before any charge: a failing frame's
		// context — its state gas, plus any edits it made to earlier
		// receipts and the ownership map — restores to here.
		var (
			entryCtx      = frameCtx.Snapshot()
			frameSnapshot = st.state.Snapshot()
			logStart      = countLogs()
		)
		receipt, vmerr := st.executeFrame(frameCtx, frame, caller, precompiles)
		if vmerr != nil {
			// Discard the frame's effects, including the pre-warming of the
			// frame's resolved target, and roll back the frame context.
			st.state.RevertToSnapshot(frameSnapshot)
			frameCtx.RestoreSnapshot(entryCtx)
			// Public-mempool validation rejects every failed prefix frame,
			// including a DEFAULT deploy that block execution can tolerate.
			if st.prefixOnly {
				return nil, nil, fmt.Errorf("%w: validation prefix frame failed", ErrFrameTxInvalidExecution)
			}
			// A failing VERIFY frame — reverting or halting exceptionally —
			// invalidates the whole transaction.
			if frame.Mode == types.ModeVerify {
				return nil, nil, fmt.Errorf("%w: VERIFY frame failed", ErrFrameTxInvalidExecution)
			}
		} else {
			// Each frame of a frame transaction is a top-level frame: write
			// the delegations SETSELFDELEGATE recorded in it (EIP-7851). The
			// write is one of the frame's journaled state changes, so an
			// atomic batch unrolled later takes it back with the rest.
			st.state.ApplyPendingDelegations()
		}
		frameCtx.Receipts = append(frameCtx.Receipts, receipt)
		logRanges = append(logRanges, frameLogRange{logStart, countLogs()})

		if receipt.Status == frameStatusFailed && inBatch {
			// Unroll the atomic batch: restore the state and the frame
			// context to the condition immediately before the batch began —
			// undoing, with the batch's state changes, the refills its
			// frames applied to pre-batch receipts — and re-append the
			// receipts of the executed batch frames keeping their status
			// and execution gas, with their logs emptied and their state
			// gas zeroed. The gas the batch frames consumed remains
			// charged, since their receipts keep it.
			st.state.RevertToSnapshot(batchSnapshot)
			executed := append([]types.FrameReceipt{}, frameCtx.Receipts[batchStart:]...)
			frameCtx.RestoreSnapshot(batchCtx)
			for j, r := range executed {
				frameCtx.Receipts = append(frameCtx.Receipts, types.FrameReceipt{
					Status:  r.Status,
					GasUsed: r.GasUsed,
				})
				logRanges[batchStart+j] = frameLogRange{batchLogCount, batchLogCount}
			}
			if terminatesBatch {
				inBatch = false
			} else {
				skipBatch = true
			}
		} else if terminatesBatch {
			inBatch = false
		}
		if st.prefixOnly {
			// Check only after failure handling has restored any reverted
			// approvals. Never let an incomplete approval escape the
			// classifier's bounded validation prefix.
			if frameCtx.Payer != nil {
				st.prefixResult = FramePrefixResult{Payer: *frameCtx.Payer, PayerFrame: i}
				return frameCtx.Payer, nil, nil
			}
			if i == st.prefixEnd {
				return nil, nil, fmt.Errorf("%w: validation prefix did not approve gas payment", ErrFrameTxInvalidExecution)
			}
		}
	}

	if frameCtx.Payer == nil {
		return nil, nil, fmt.Errorf("%w: no frame approved gas payment", ErrFrameTxInvalidExecution)
	}

	// Materialize the per-frame logs from the final log journal.
	logs := st.state.GetLogs(msg.TxHash, 0, common.Hash{}, 0)
	for i := range frameCtx.Receipts {
		frameLogs := []*types.Log{}
		if r := logRanges[i]; r.end > r.start && r.end <= len(logs) {
			frameLogs = logs[r.start:r.end]
		}
		frameCtx.Receipts[i].Logs = frameLogs
	}
	return frameCtx.Payer, frameCtx.Receipts, nil
}

// executeFrame runs a single frame as a top-level call and reduces its
// outcome to a receipt.
//
// Every frame is charged its resolved target's warm or cold access at frame
// entry, from its own execution gas budget, before anything else: resolving
// the target's code is how the protocol dispatches the frame. A VERIFY frame
// whose resolved target has no code then runs the protocol default code
// instead of an EVM, unless that target is a precompile, which dispatches in
// every mode, or a protocol verifier, which halts the frame exceptionally in
// every mode: only a proof frame, which verifyClaim evaluates instead, may
// target one. As with an ordinary CALL, a caller that cannot cover the
// transferred value fails the frame, consuming the gas charged so far; the
// remaining entry charges — the state gas of a value transfer reviving a
// dead account and the access for resolving an EIP-7702 delegation — halt
// the frame exceptionally when a budget cannot cover them, consuming the
// execution budget whole.
//
// A failing frame reports zero state gas; the caller extends the rollback
// over the frame-entry charges by restoring the entry snapshots.
func (st *stateTransition) executeFrame(frameCtx *vm.FrameContext, frame *types.Frame, caller common.Address, precompiles map[common.Address]struct{}) (types.FrameReceipt, error) {
	var (
		target = frame.ResolvedTarget(frameCtx.Sender)
		budget = vm.NewFrameGasBudget(frame.GasLimits.Execution, frame.GasLimits.State)
	)
	// Charge the resolved target's access before it is warmed: under
	// EIP-7928 every account load is recorded in the block access list, so
	// an access the budget cannot cover must not happen at all.
	accessCost := params.ColdAccountAccessAmsterdam
	if st.state.AddressInAccessList(target) {
		accessCost = params.WarmAccountAccessAmsterdam
	}
	if !budget.ChargeExecutionOnly(accessCost) {
		return types.FrameReceipt{Status: frameStatusFailed, GasUsed: frame.GasLimits.Execution}, vm.ErrOutOfGas
	}
	st.state.AddAddressToAccessList(target)

	// Resolving the target's code is how the protocol dispatches the frame;
	// the account read lands in the block access list even when a later
	// entry check fails the frame.
	code := st.state.GetCode(target)

	// Codeless, non-precompile targets of VERIFY frames execute the
	// protocol default code, which draws no execution gas of its own.
	_, isPrecompile := precompiles[target]
	isProtocolVerifier := st.evm.IsProtocolVerifier(target)
	if frame.Mode == types.ModeVerify && !isPrecompile && !isProtocolVerifier && len(code) == 0 {
		vmerr := st.runDefaultVerifyFrame(frameCtx, frame, target, &budget)
		if vmerr != nil && vmerr != vm.ErrExecutionReverted {
			// The APPROVE could not cover the sender-creation state
			// charge: the frame halts exceptionally, consuming its
			// execution budget.
			return types.FrameReceipt{Status: frameStatusFailed, GasUsed: frame.GasLimits.Execution}, vmerr
		}
		receipt := types.FrameReceipt{
			Status:       frameStatusSuccess,
			GasUsed:      frame.GasLimits.Execution - budget.ExecutionGas,
			StateGasUsed: frame.GasLimits.State - budget.StateGas,
		}
		if vmerr != nil {
			receipt.Status = frameStatusFailed
			receipt.StateGasUsed = 0
		}
		return receipt, vmerr
	}

	// As with an ordinary CALL, a caller that cannot cover the transferred
	// value fails the frame, consuming the gas charged so far.
	value := frame.Value
	if value == nil {
		value = new(uint256.Int)
	}
	if !value.IsZero() && st.state.GetBalance(caller).Cmp(value) < 0 {
		return types.FrameReceipt{
			Status:  frameStatusFailed,
			GasUsed: frame.GasLimits.Execution - budget.ExecutionGas,
		}, vm.ErrInsufficientBalance
	}
	// A SENDER frame at a codeless sender whose data starts with the
	// set-delegate selector runs the set-delegate operation of the protocol
	// default code (EIP-7851).
	if frame.Mode == types.ModeSender && target == frameCtx.Sender && len(code) == 0 && bytes.HasPrefix(frame.Data, types.FrameTxSetDelegateSelector) {
		vmerr := st.runDefaultSetDelegateFrame(frameCtx, frame, &budget)
		if vmerr != nil && vmerr != vm.ErrExecutionReverted {
			// A charge its pool could not cover, or a delegate the
			// instruction refuses: the frame halts exceptionally,
			// consuming its execution budget.
			return types.FrameReceipt{Status: frameStatusFailed, GasUsed: frame.GasLimits.Execution}, vmerr
		}
		receipt := types.FrameReceipt{
			Status:       frameStatusSuccess,
			GasUsed:      frame.GasLimits.Execution - budget.ExecutionGas,
			StateGasUsed: frame.GasLimits.State - budget.StateGas,
		}
		if vmerr != nil {
			receipt.Status = frameStatusFailed
			receipt.StateGasUsed = 0
		}
		return receipt, vmerr
	}
	// A value transfer reviving a dead account is permanent state growth,
	// charged from the frame's state gas pool before its code executes.
	if !value.IsZero() && st.state.Empty(target) {
		if _, ok := budget.Charge(vm.GasCosts{StateGas: params.AccountCreationSize * st.evm.Context.CostPerStateByte}); !ok {
			return types.FrameReceipt{Status: frameStatusFailed, GasUsed: frame.GasLimits.Execution}, vm.ErrOutOfGas
		}
	}
	// Resolving an EIP-7702 delegation loads the delegated code: a warm or
	// cold account access from the frame's execution budget. A delegation at
	// a protocol verifier's address is not followed: the call halts anyway.
	if addr, ok := types.ParseDelegation(code); ok && !isProtocolVerifier {
		delegationCost := params.ColdAccountAccessAmsterdam
		if st.state.AddressInAccessList(addr) {
			delegationCost = params.WarmAccountAccessAmsterdam
		}
		if !budget.ChargeExecutionOnly(delegationCost) {
			return types.FrameReceipt{Status: frameStatusFailed, GasUsed: frame.GasLimits.Execution}, vm.ErrOutOfGas
		}
		st.state.AddAddressToAccessList(addr)
		// Record the delegated code load in the block level access list.
		st.state.GetCode(addr)
	}

	var (
		leftover vm.GasBudget
		vmerr    error
	)
	if frame.Mode == types.ModeVerify {
		// Only VERIFY's APPROVE may bypass write protection.
		_, leftover, vmerr = st.evm.StaticCall(caller, target, frame.Data, budget)
	} else {
		_, leftover, vmerr = st.evm.Call(caller, target, frame.Data, budget, value)
	}
	receipt := types.FrameReceipt{
		Status:       frameStatusSuccess,
		GasUsed:      frame.GasLimits.Execution - leftover.ExecutionGas,
		StateGasUsed: frame.GasLimits.State - leftover.StateGas,
	}
	if vmerr != nil {
		receipt.Status = frameStatusFailed
		receipt.StateGasUsed = 0
	}
	return receipt, vmerr
}

// runDefaultVerifyFrame executes the EIP-8141 default code for a VERIFY
// frame whose resolved target has no code: the frame approves the scope
// allowed by its flags, provided its data is empty and the transaction
// proves the claim of the secp256k1 protocol verifier for the resolved
// target as key and the canonical signature hash as msg, as HASCLAIM tests
// it. The default code draws no execution gas of its own; it can consume
// state gas through APPROVE, when incrementing the nonce creates the sender
// account.
func (st *stateTransition) runDefaultVerifyFrame(frameCtx *vm.FrameContext, frame *types.Frame, target common.Address, budget *vm.GasBudget) error {
	allowedScope := frame.Flags & types.ApproveScopeMask
	if allowedScope == types.ApproveNone {
		return vm.ErrExecutionReverted
	}
	if len(frame.Data) != 0 {
		return vm.ErrExecutionReverted
	}
	if !frameCtx.ProvesSecp256k1Signature(target) {
		return vm.ErrExecutionReverted
	}
	return vm.FrameApprove(st.state, frameCtx, budget, allowedScope)
}

// verifyClaim evaluates a proof frame's verifier, returning whether its
// claim holds.
//
// The input is key || msg || proof, the signature hash standing in for a
// zero msg. A protocol verifier is evaluated natively: its claim holds if
// the proof is valid and the frame's gas covers the verifier's cost, and it
// reads no state. Any other verifier is called in the pure context; its
// claim holds if the call succeeds, whatever it returns. A prefix simulation
// takes a protocol verifier's claim as holding, see ApplyFramePrefix.
//
// The frame has its own access sets, holding only the precompiles and the
// protocol verifiers, so a contract verifier is always charged cold and
// nothing it touches stays warm for later frames: its state effects, the
// warming included, are rolled back when the frame exits. A verifier that is
// a precompile, has no code, or has a delegation indicator, fails.
func (st *stateTransition) verifyClaim(frameCtx *vm.FrameContext, frame *types.Frame, precompiles map[common.Address]struct{}) bool {
	var (
		verifier      = frame.ResolvedTarget(frameCtx.Sender)
		budget        = vm.NewFrameGasBudget(frame.GasLimits.Execution, 0)
		_, precompile = precompiles[verifier]
		rules         = st.evm.GetRules()
	)
	protocolVerifier, isProtocolVerifier := vm.LookupProtocolVerifier(rules, verifier)
	accessCost := params.ColdAccountAccessAmsterdam
	if precompile || isProtocolVerifier {
		accessCost = params.WarmAccountAccessAmsterdam
	}
	if !budget.ChargeExecutionOnly(accessCost) {
		return false
	}
	key, msg, proof := frame.ResolveClaim(frameCtx.SigHash)
	if isProtocolVerifier {
		if !budget.ChargeExecutionOnly(protocolVerifier.Gas) {
			return false
		}
		if st.prefixOnly {
			return true
		}
		input := make([]byte, 0, params.FrameTxClaimLength+len(proof))
		input = append(append(append(input, key[:]...), msg[:]...), proof...)
		return protocolVerifier.Verify(input)
	}
	if precompile {
		return false
	}
	code := st.state.GetCode(verifier)
	if len(code) == 0 {
		return false
	}
	if _, delegated := types.ParseDelegation(code); delegated {
		return false
	}
	// The verifier takes frame.Data with the signature hash in place of a
	// zero msg; the proof is left in place.
	input := frame.Data
	if msg != common.Hash(frame.Data[common.HashLength:params.FrameTxClaimLength]) {
		input = bytes.Clone(frame.Data)
		copy(input[common.HashLength:], msg[:])
	}
	snapshot := st.state.Snapshot()
	_, _, err := st.evm.StaticCall(params.FrameTxEntryPoint, verifier, input, budget)
	st.state.RevertToSnapshot(snapshot)
	return err == nil
}

// runDefaultSetDelegateFrame executes the set-delegate operation of the
// EIP-8141 default code: a sender without code receives an EIP-7851
// ECDSA-disabled delegation to the address in the frame's data.
//
// The frame must open an atomic batch whose next frame is a SENDER frame at
// the sender, so the new delegate runs in the same batch, and the transaction
// must carry the sender's secp256k1 signature over the canonical signature
// hash. Anything else reverts the frame. The operation then applies
// SETSELFDELEGATE for the sender: the delegate's access is charged from the
// execution budget and the delegate is checked as the instruction does,
// halting the frame exceptionally on a delegate it refuses. The instruction's
// own cost is not charged; the new indicator is paid as state gas instead,
// with the sender's creation when the account does not exist yet.
func (st *stateTransition) runDefaultSetDelegateFrame(frameCtx *vm.FrameContext, frame *types.Frame, budget *vm.GasBudget) error {
	// The selector, 12 bytes of zero padding, then the address.
	data := frame.Data
	if len(data) != types.FrameTxSetDelegateDataLength || !bytes.Equal(data[4:16], make([]byte, 12)) {
		return vm.ErrExecutionReverted
	}
	delegate := common.BytesToAddress(data[16:])

	if frame.Flags&types.AtomicBatchFlag == 0 {
		return vm.ErrExecutionReverted
	}
	next := frameCtx.CurrentFrame + 1
	if next >= len(frameCtx.Frames) {
		return vm.ErrExecutionReverted
	}
	nextFrame := &frameCtx.Frames[next]
	if nextFrame.Mode != types.ModeSender || nextFrame.ResolvedTarget(frameCtx.Sender) != frameCtx.Sender {
		return vm.ErrExecutionReverted
	}
	if !frameCtx.ProvesSecp256k1Signature(frameCtx.Sender) {
		return vm.ErrExecutionReverted
	}
	accessCost := params.ColdAccountAccessAmsterdam
	if st.state.AddressInAccessList(delegate) {
		accessCost = params.WarmAccountAccessAmsterdam
	}
	if !budget.ChargeExecutionOnly(accessCost) {
		return vm.ErrOutOfGas
	}
	st.state.AddAddressToAccessList(delegate)

	if !st.evm.ValidSelfDelegate(delegate) {
		return vm.ErrSelfDelegateInvalidDelegate
	}
	stateCost := uint64(params.AuthorizationCreationSize) * st.evm.Context.CostPerStateByte
	if st.state.Empty(frameCtx.Sender) {
		stateCost += params.AccountCreationSize * st.evm.Context.CostPerStateByte
	}
	if _, ok := budget.Charge(vm.GasCosts{StateGas: stateCost}); !ok {
		return vm.ErrOutOfGas
	}
	st.state.SetPendingDelegation(frameCtx.Sender, delegate)
	return nil
}

// validateAuthorization validates an EIP-7702 authorization against the state.
