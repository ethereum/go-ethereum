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
	"errors"
	stdmath "math"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

var (
	errNoFrameContext = errors.New("no frame transaction context")
	errInvalidTxParam = errors.New("invalid tx parameter")
)

// FrameChargeKey identifies a storage slot whose state-gas creation charge
// is outstanding within a frame transaction.
type FrameChargeKey struct {
	Address common.Address
	Slot    common.Hash
}

// FrameContext holds the transaction-scoped state of an executing EIP-8141
// frame transaction. It is shared by all frames of the transaction.
type FrameContext struct {
	Sender               common.Address
	Nonce                uint64
	MaxPriorityFeePerGas *uint256.Int
	MaxFee               *uint256.Int // fee budget covering execution, state and blob gas
	MaxCost              *uint256.Int // escrow collected from the payer on payment approval
	SigHash              [40]byte     // 40-byte signature hash, whose first 32 bytes are the canonical one
	Frames               []types.Frame

	// Proof frames run first, so the claim set is fixed when HASCLAIM can read it.
	Claims map[types.Claim]struct{}

	CurrentFrame int

	// Completed frames' receipts. Refills and batch rollback can still lower
	// their state gas. The frame loop fills in logs at the end.
	Receipts []types.FrameReceipt

	SenderApproved bool
	Payer          *common.Address

	// ChargeOwners maps outstanding slot creation charges to the frames
	// that paid them. Only SetChargeOwner and CreditStateRefund change it.
	ChargeOwners map[FrameChargeKey]int

	journal []frameChargeChange
}

// frameChargeChange records the previous owner and any cross-frame refund.
type frameChargeChange struct {
	key    FrameChargeKey
	owner  int    // Previous owner, or -1 if the slot wasn't charged.
	refund uint64 // Amount deducted from the previous owner's receipt.
}

// CurrentTarget returns the resolved target of the currently executing frame.
func (fc *FrameContext) CurrentTarget() common.Address {
	return fc.Frames[fc.CurrentFrame].ResolvedTarget(fc.Sender)
}

// InPureContext reports whether the current frame is a PROOF frame.
// The restriction applies at every call depth.
func (fc *FrameContext) InPureContext() bool {
	return fc != nil && fc.Frames[fc.CurrentFrame].Mode == types.ModeProof
}

// HasClaim reports whether the transaction proves the resolved claim, k || m ||
// key || msg, under verifier.
func (fc *FrameContext) HasClaim(verifier common.Address, claim []byte) bool {
	_, ok := fc.Claims[types.Claim{Verifier: verifier, Claim: string(claim)}]
	return ok
}

// ProvesKey reports whether verifier attests to key and the transaction's
// 32- or 40-byte signature hash. Claims have already undergone substitution.
func (fc *FrameContext) ProvesKey(verifier common.Address, key []byte) bool {
	var claim [2 + params.FrameTxClaimFieldMax + 40]byte
	claim[0] = byte(len(key))
	start := 2 + copy(claim[2:], key)
	copy(claim[start:], fc.SigHash[:])
	for _, m := range [...]byte{32, 40} {
		claim[1] = m
		if fc.HasClaim(verifier, claim[:start+int(m)]) {
			return true
		}
	}
	return false
}

// SELFDESTRUCT in a frame transaction reverts before any stack access or gas
// charge, even in a static or pure context.
var frameSelfdestruct = operation{
	execute:  func(*uint64, *EVM, *ScopeContext) ([]byte, error) { return nil, ErrExecutionReverted },
	maxStack: maxStack(0, 0),
}

// FrameContextSnapshot captures approvals, the journal length and the receipt count.
type FrameContextSnapshot struct {
	approved bool
	payer    *common.Address
	journal  int
	receipts int
}

// Snapshot captures the current frame context.
func (fc *FrameContext) Snapshot() FrameContextSnapshot {
	if fc == nil {
		return FrameContextSnapshot{}
	}
	return FrameContextSnapshot{approved: fc.SenderApproved, payer: fc.Payer, journal: len(fc.journal), receipts: len(fc.Receipts)}
}

// RestoreSnapshot restores a previously captured frame context: approvals are
// reset, the changes journaled since are undone, newest first, and the
// receipts appended since are dropped.
func (fc *FrameContext) RestoreSnapshot(s FrameContextSnapshot) {
	if fc == nil {
		return
	}
	fc.SenderApproved, fc.Payer = s.approved, s.payer
	for i := len(fc.journal) - 1; i >= s.journal; i-- {
		change := &fc.journal[i]
		if change.owner < 0 {
			delete(fc.ChargeOwners, change.key)
		} else {
			fc.ChargeOwners[change.key] = change.owner
			if change.refund != 0 {
				fc.Receipts[change.owner].StateGasUsed += change.refund
			}
		}
	}
	fc.journal = fc.journal[:s.journal]
	fc.Receipts = fc.Receipts[:s.receipts]
}

// SetChargeOwner records the executing frame as the owner of the outstanding
// creation charge of the slot.
func (fc *FrameContext) SetChargeOwner(key FrameChargeKey) {
	prev, ok := fc.ChargeOwners[key]
	if !ok {
		prev = -1
	}
	fc.journal = append(fc.journal, frameChargeChange{key: key, owner: prev})
	fc.ChargeOwners[key] = fc.CurrentFrame
}

// CreditStateRefund returns the refill for the executing frame's budget.
// A charge paid by an earlier frame reduces its receipt instead: the payer
// recovers it at settlement, but the current frame can't spend it.
func (fc *FrameContext) CreditStateRefund(key FrameChargeKey, amount uint64) uint64 {
	owner, ok := fc.ChargeOwners[key]
	if !ok {
		return amount
	}
	change := frameChargeChange{key: key, owner: owner}
	if owner != fc.CurrentFrame {
		change.refund = amount
		fc.Receipts[owner].StateGasUsed -= amount
		amount = 0
	}
	delete(fc.ChargeOwners, key)
	fc.journal = append(fc.journal, change)
	return amount
}

// FrameApprove validates and performs an APPROVE of the given scope for the
// currently executing frame. Payment approval consumes the sender nonce and
// escrows the maximum cost. State growth is charged to budget.
func (evm *EVM) FrameApprove(budget *GasBudget, scope uint64) error {
	fc, statedb := evm.FrameContext, evm.StateDB
	frame := &fc.Frames[fc.CurrentFrame]
	target := frame.ResolvedTarget(fc.Sender)
	allowed := frame.Flags & types.ApproveScopeMask
	if scope == 0 || scope&^allowed != 0 {
		return ErrExecutionReverted
	}
	approved, payer := fc.SenderApproved, fc.Payer
	if scope&types.ApproveExecution != 0 {
		if approved || target != fc.Sender {
			return ErrExecutionReverted
		}
		approved = true
	}
	if scope&types.ApprovePayment != 0 {
		if payer != nil || !approved || statedb.GetBalance(target).Cmp(fc.MaxCost) < 0 {
			return ErrExecutionReverted
		}
		nonce := statedb.GetNonce(fc.Sender)
		if nonce == stdmath.MaxUint64 {
			return ErrNonceUintOverflow
		}
		if statedb.Empty(fc.Sender) {
			if _, ok := budget.Charge(GasCosts{StateGas: params.AccountCreationSize * evm.Context.CostPerStateByte}); !ok {
				return ErrOutOfGas
			}
		}
		statedb.SetNonce(fc.Sender, nonce+1, tracing.NonceChangeEoACall)
		statedb.SubBalance(target, fc.MaxCost, tracing.BalanceDecreaseGasBuy)
		payer = &target
	}
	fc.SenderApproved, fc.Payer = approved, payer
	return nil
}

// opApprove implements the APPROVE instruction (EIP-8141). It exits the
// current call frame successfully, like RETURN, while updating the
// transaction-scoped approval context. Only the memory expansion is charged.
func opApprove(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	fc := evm.TxContext.FrameContext
	if fc == nil {
		return nil, errNoFrameContext
	}
	if evm.readOnly && fc.Frames[fc.CurrentFrame].Mode != types.ModeVerify {
		return nil, ErrWriteProtection
	}
	offset, length, scopeArg := scope.Stack.pop3()

	if scope.Contract.Address() != fc.CurrentTarget() {
		return nil, ErrExecutionReverted
	}
	scopeVal, overflow := scopeArg.Uint64WithOverflow()
	if overflow {
		return nil, ErrExecutionReverted
	}
	if err := evm.FrameApprove(&scope.Contract.Gas, scopeVal); err != nil {
		return nil, err
	}
	ret := scope.Memory.GetCopy(offset.Uint64(), length.Uint64())
	return ret, errStopToken
}

func frameByIndex(fc *FrameContext, index *uint256.Int) (*types.Frame, error) {
	i, overflow := index.Uint64WithOverflow()
	if overflow || i >= uint64(len(fc.Frames)) {
		return nil, errInvalidTxParam
	}
	return &fc.Frames[i], nil
}

// frameData reads with CALLDATACOPY padding, except that a proof frame
// can neither read nor be read.
func frameData(fc *FrameContext, index, offset *uint256.Int, size uint64) ([]byte, error) {
	frame, err := frameByIndex(fc, index)
	if err != nil || fc.InPureContext() || frame.Mode == types.ModeProof {
		return nil, errInvalidTxParam
	}
	start, overflow := offset.Uint64WithOverflow()
	if overflow {
		start = stdmath.MaxUint64
	}
	return getData(frame.Data, start, size), nil
}

// opTxParam implements the TXPARAM instruction (EIP-8141), giving access to
// transaction-scoped information.
func opTxParam(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	fc := evm.TxContext.FrameContext
	if fc == nil {
		return nil, errNoFrameContext
	}
	param := scope.Stack.pop()
	selector, overflow := param.Uint64WithOverflow()
	if overflow {
		return nil, errInvalidTxParam
	}
	switch selector {
	case 0x00:
		scope.Stack.get().SetUint64(types.FrameTxType)
	case 0x01:
		scope.Stack.get().SetUint64(fc.Nonce)
	case 0x02:
		scope.Stack.get().SetBytes(fc.Sender[:])
	case 0x03:
		scope.Stack.get().Set(fc.MaxPriorityFeePerGas)
	case 0x04:
		scope.Stack.get().Set(fc.MaxFee)
	case 0x07:
		scope.Stack.get().SetUint64(uint64(len(evm.TxContext.BlobHashes)))
	case 0x09:
		scope.Stack.get().SetUint64(uint64(len(fc.Frames)))
	case 0x0a:
		scope.Stack.get().SetUint64(uint64(fc.CurrentFrame))
	case 0x0b:
		scope.Stack.get().SetUint64(scope.Contract.Gas.StateGas)
	default:
		return nil, errInvalidTxParam
	}
	return nil, nil
}

// opFrameDataLoad implements the FRAMEDATALOAD instruction (EIP-8141),
// loading one 32-byte word of the chosen frame's data with CALLDATALOAD
// semantics.
func opFrameDataLoad(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	fc := evm.TxContext.FrameContext
	if fc == nil {
		return nil, errNoFrameContext
	}
	offset, frameIndex := scope.Stack.pop2()
	data, err := frameData(fc, frameIndex, offset, 32)
	if err != nil {
		return nil, err
	}
	scope.Stack.get().SetBytes(data)
	return nil, nil
}

// opFrameDataCopy implements the FRAMEDATACOPY instruction (EIP-8141),
// copying the chosen frame's data into memory with CALLDATACOPY semantics.
func opFrameDataCopy(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	fc := evm.TxContext.FrameContext
	if fc == nil {
		return nil, errNoFrameContext
	}
	memOffset, dataOffset, length, frameIndex := scope.Stack.pop4()
	data, err := frameData(fc, frameIndex, dataOffset, length.Uint64())
	if err != nil {
		return nil, err
	}
	scope.Memory.Set(memOffset.Uint64(), length.Uint64(), data)
	return nil, nil
}

// opFrameParam implements the FRAMEPARAM instruction (EIP-8141).
func opFrameParam(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	fc := evm.TxContext.FrameContext
	if fc == nil {
		return nil, errNoFrameContext
	}
	frameIndex, param := scope.Stack.pop2()

	frame, err := frameByIndex(fc, frameIndex)
	if err != nil {
		return nil, err
	}
	selector, overflow := param.Uint64WithOverflow()
	if overflow {
		return nil, errInvalidTxParam
	}
	// Status and gas usage are available only for completed frames.
	index := frameIndex.Uint64()
	switch selector {
	case 0x05, 0x0a, 0x0b:
		if index >= uint64(fc.CurrentFrame) || index >= uint64(len(fc.Receipts)) {
			return nil, errInvalidTxParam
		}
	}
	switch selector {
	case 0x00:
		scope.Stack.get().SetBytes(frame.ResolvedTarget(fc.Sender).Bytes())
	case 0x01:
		scope.Stack.get().SetUint64(frame.GasLimits.Execution)
	case 0x02:
		scope.Stack.get().SetUint64(frame.Mode)
	case 0x03:
		scope.Stack.get().SetUint64(frame.Flags)
	case 0x04:
		scope.Stack.get().SetUint64(uint64(len(frame.Data)))
	case 0x05:
		scope.Stack.get().SetUint64(fc.Receipts[index].Status)
	case 0x06:
		scope.Stack.get().SetUint64(frame.Flags & types.ApproveScopeMask)
	case 0x07:
		scope.Stack.get().SetUint64((frame.Flags & types.AtomicBatchFlag) >> 2)
	case 0x08:
		if frame.Value == nil {
			scope.Stack.get().Clear()
		} else {
			scope.Stack.get().Set(frame.Value)
		}
	case 0x09:
		scope.Stack.get().SetUint64(frame.GasLimits.State)
	case 0x0a:
		scope.Stack.get().SetUint64(fc.Receipts[index].GasUsed)
	case 0x0b:
		scope.Stack.get().SetUint64(fc.Receipts[index].StateGasUsed)
	default:
		return nil, errInvalidTxParam
	}
	return nil, nil
}

// opHasClaim implements the HASCLAIM instruction (EIP-8141), pushing 1 if the
// transaction proves the claim k || m || key || msg in memory under verifier
// and 0 otherwise. As in a proof frame, a zero msg of 32 or 40 bytes stands for
// the signature hash of that length. A verifier with any of its upper 12 bytes
// set matches no claim.
func opHasClaim(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	fc := evm.TxContext.FrameContext
	if fc == nil {
		return nil, errNoFrameContext
	}
	verifier, offset, length := scope.Stack.pop3()
	var found bool
	if hasClaimLength(length) && verifier.BitLen() <= 160 {
		claim, err := types.ResolveClaim(scope.Memory.GetPtr(offset.Uint64(), length.Uint64()), fc.SigHash)
		found = err == nil && uint64(len(claim)) == length.Uint64() && fc.HasClaim(common.Address(verifier.Bytes20()), claim)
	}
	if found {
		scope.Stack.get().SetOne()
	} else {
		scope.Stack.get().Clear()
	}
	return nil, nil
}

// hasClaimLength reports whether a HASCLAIM length can be that of a claim.
// HASCLAIM reads no memory for any other length.
func hasClaimLength(length *uint256.Int) bool {
	return length.IsUint64() && length.Uint64() >= 2+2*params.FrameTxClaimFieldMin && length.Uint64() <= 2+2*params.FrameTxClaimFieldMax
}
