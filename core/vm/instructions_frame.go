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
	SigHash              common.Hash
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

	// Journal approvals, receipt edits and ownership changes with the same
	// rollback scope as state. No call copies the ownership map.
	journal []frameJournalEntry
}

// frameJournalKind names the change a frameJournalEntry undoes.
type frameJournalKind uint8

const (
	frameJournalApproval frameJournalKind = iota
	frameJournalRefund
	frameJournalOwner
)

// frameJournalEntry is one undo record of the frame context journal.
type frameJournalEntry struct {
	kind frameJournalKind

	approved bool            // frameJournalApproval: previous SenderApproved
	payer    *common.Address // frameJournalApproval: previous Payer

	owner  int            // frameJournalRefund: edited receipt; frameJournalOwner: previous owner, -1 when the slot had none
	amount uint64         // frameJournalRefund: state gas to give back
	key    FrameChargeKey // frameJournalOwner: the slot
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

// HasClaim reports whether the transaction proves the claim (verifier, key,
// msg), compared as whole 32-byte words with the claims of its proof frames.
func (fc *FrameContext) HasClaim(verifier, key, msg common.Hash) bool {
	_, ok := fc.Claims[types.Claim{Verifier: verifier, Key: key, Msg: msg}]
	return ok
}

// ProvesSecp256k1Signature reports whether addr signed the transaction's
// signature hash, as required by the default code.
func (fc *FrameContext) ProvesSecp256k1Signature(addr common.Address) bool {
	return fc.HasClaim(types.AddressClaimKey(params.Secp256k1VerifierAddress), types.AddressClaimKey(addr), fc.SigHash)
}

// FrameContextSnapshot records a journal position and a receipt count.
type FrameContextSnapshot struct {
	journal  int
	receipts int
}

// Snapshot captures the current frame context.
func (fc *FrameContext) Snapshot() FrameContextSnapshot {
	if fc == nil {
		return FrameContextSnapshot{}
	}
	return FrameContextSnapshot{journal: len(fc.journal), receipts: len(fc.Receipts)}
}

// RestoreSnapshot restores a previously captured frame context: the changes
// journaled since are undone, newest first, and the receipts appended since
// are dropped.
func (fc *FrameContext) RestoreSnapshot(s FrameContextSnapshot) {
	if fc == nil {
		return
	}
	for i := len(fc.journal) - 1; i >= s.journal; i-- {
		e := &fc.journal[i]
		switch e.kind {
		case frameJournalApproval:
			fc.SenderApproved = e.approved
			fc.Payer = e.payer
		case frameJournalRefund:
			fc.Receipts[e.owner].StateGasUsed += e.amount
		case frameJournalOwner:
			if e.owner < 0 {
				delete(fc.ChargeOwners, e.key)
			} else {
				fc.ChargeOwners[e.key] = e.owner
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
	fc.journal = append(fc.journal, frameJournalEntry{kind: frameJournalOwner, key: key, owner: prev})
	fc.ChargeOwners[key] = fc.CurrentFrame
}

// setApproval records the approval state, journaling the previous one.
func (fc *FrameContext) setApproval(approved bool, payer *common.Address) {
	fc.journal = append(fc.journal, frameJournalEntry{kind: frameJournalApproval, approved: fc.SenderApproved, payer: fc.Payer})
	fc.SenderApproved = approved
	fc.Payer = payer
}

// CreditStateRefund returns the refill for the executing frame's budget.
// A charge paid by an earlier frame reduces its receipt instead: the payer
// recovers it at settlement, but the current frame can't spend it.
func (fc *FrameContext) CreditStateRefund(key FrameChargeKey, amount uint64) uint64 {
	owner, ok := fc.ChargeOwners[key]
	if !ok {
		// Unreachable: every frame-transaction creation charge records its
		// owner. Default to the executing frame.
		owner = fc.CurrentFrame
	} else {
		fc.journal = append(fc.journal, frameJournalEntry{kind: frameJournalOwner, key: key, owner: owner})
		delete(fc.ChargeOwners, key)
	}
	if owner == fc.CurrentFrame {
		return amount
	}
	fc.journal = append(fc.journal, frameJournalEntry{kind: frameJournalRefund, owner: owner, amount: amount})
	fc.Receipts[owner].StateGasUsed -= amount
	return 0
}

// FrameApprove validates and performs an APPROVE of the given scope for the
// currently executing frame. Payment approval consumes the sender nonce and
// escrows the maximum cost. State growth is charged to budget.
func FrameApprove(statedb StateDB, fc *FrameContext, budget *GasBudget, scope uint64) error {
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
			if _, ok := budget.Charge(GasCosts{StateGas: params.AccountCreationSize * params.CostPerStateByte}); !ok {
				return ErrOutOfGas
			}
		}
		statedb.SetNonce(fc.Sender, nonce+1, tracing.NonceChangeEoACall)
		statedb.SubBalance(target, fc.MaxCost, tracing.BalanceDecreaseGasBuy)
		payer = &target
	}
	fc.setApproval(approved, payer)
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
	offset := scope.Stack.pop()
	length := scope.Stack.pop()
	scopeArg := scope.Stack.pop()

	if scope.Contract.Address() != fc.CurrentTarget() {
		return nil, ErrExecutionReverted
	}
	scopeVal, overflow := scopeArg.Uint64WithOverflow()
	if overflow {
		return nil, ErrExecutionReverted
	}
	if err := FrameApprove(evm.StateDB, fc, &scope.Contract.Gas, scopeVal); err != nil {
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

// readableFrameData forbids reads by or of a proof frame. Only the
// verifier sees its proof.
func readableFrameData(fc *FrameContext, index *uint256.Int) ([]byte, error) {
	if fc.InPureContext() {
		return nil, errInvalidTxParam
	}
	frame, err := frameByIndex(fc, index)
	if err != nil {
		return nil, err
	}
	if frame.Mode == types.ModeProof {
		return nil, errInvalidTxParam
	}
	return frame.Data, nil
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
	case 0x08:
		scope.Stack.get().SetBytes32(fc.SigHash[:])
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
	offset := scope.Stack.pop()
	frameIndex := scope.Stack.pop()

	data, err := readableFrameData(fc, &frameIndex)
	if err != nil {
		return nil, err
	}
	off, overflow := offset.Uint64WithOverflow()
	if overflow {
		off = stdmath.MaxUint64
	}
	scope.Stack.get().SetBytes(getData(data, off, 32))
	return nil, nil
}

// opFrameDataCopy implements the FRAMEDATACOPY instruction (EIP-8141),
// copying the chosen frame's data into memory with CALLDATACOPY semantics.
func opFrameDataCopy(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	fc := evm.TxContext.FrameContext
	if fc == nil {
		return nil, errNoFrameContext
	}
	memOffset := scope.Stack.pop()
	dataOffset := scope.Stack.pop()
	length := scope.Stack.pop()
	frameIndex := scope.Stack.pop()

	data, err := readableFrameData(fc, &frameIndex)
	if err != nil {
		return nil, err
	}
	off, overflow := dataOffset.Uint64WithOverflow()
	if overflow {
		off = stdmath.MaxUint64
	}
	scope.Memory.Set(memOffset.Uint64(), length.Uint64(), getData(data, off, length.Uint64()))
	return nil, nil
}

// opFrameParam implements the FRAMEPARAM instruction (EIP-8141).
func opFrameParam(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	fc := evm.TxContext.FrameContext
	if fc == nil {
		return nil, errNoFrameContext
	}
	frameIndex := scope.Stack.pop()
	param := scope.Stack.pop()

	frame, err := frameByIndex(fc, &frameIndex)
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

// opHasClaim implements the HASCLAIM instruction (EIP-8141), pushing 1 if
// the transaction proves the claim (verifier, key, msg) and 0 otherwise. The
// operands are compared as whole words: a verifier with any of its upper 12
// bytes set matches no claim, and a zero msg is the digest zero, not a
// stand-in for the canonical signature hash.
func opHasClaim(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	fc := evm.TxContext.FrameContext
	if fc == nil {
		return nil, errNoFrameContext
	}
	verifier := scope.Stack.pop()
	key := scope.Stack.pop()
	msg := scope.Stack.pop()
	if fc.HasClaim(verifier.Bytes32(), key.Bytes32(), msg.Bytes32()) {
		scope.Stack.get().SetOne()
	} else {
		scope.Stack.get().Clear()
	}
	return nil, nil
}
