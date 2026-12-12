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

	// Claims holds the claims the transaction's proof frames prove, as
	// HASCLAIM tests them. The proof frames run before any other frame, so
	// the set is fixed once execution reaches code that can read it.
	Claims map[types.Claim]struct{}

	CurrentFrame int

	// Receipts holds the live receipts of the completed frames, growing as
	// frames complete. Entries are not final until the transaction ends: a
	// later frame's refill of a state charge lowers the owning frame's
	// state gas, and an atomic batch unroll zeroes the state gas of the
	// unrolled frames' receipts. Logs are materialized by the frame loop
	// once the transaction has finished.
	Receipts []types.FrameReceipt

	SenderApproved bool
	Payer          *common.Address

	// ChargeOwners records, for each storage slot whose creation charge is
	// outstanding, the frame that paid it. A refill of the slot lowers the
	// owner's attributed state gas — the executing frame's pool when the
	// owner is still executing, its receipt entry otherwise — and clears
	// the entry either way. Entries are written through SetChargeOwner and
	// CreditStateRefund, which journal them.
	ChargeOwners map[FrameChargeKey]int

	// journal records every change to the fields above that a failing call
	// takes back, so a snapshot is a journal position and a revert replays
	// the entries past it. Nothing is copied on a call.
	journal []frameJournalEntry
}

// frameJournalKind names the change a frameJournalEntry undoes.
type frameJournalKind uint8

const (
	// frameJournalApproval restores SenderApproved and Payer.
	frameJournalApproval frameJournalKind = iota
	// frameJournalRefund restores the state gas a refill took off a
	// completed frame's receipt.
	frameJournalRefund
	// frameJournalOwner restores a ChargeOwners entry.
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

// InPureContext reports whether the executing code runs in the pure context
// of a PROOF frame's verifier. The pure context lasts for the whole proof
// frame: its verifier can call nothing but the active precompiles, so every
// call depth within the frame belongs to it.
func (fc *FrameContext) InPureContext() bool {
	return fc != nil && fc.Frames[fc.CurrentFrame].Mode == types.ModeProof
}

// HasClaim reports whether the transaction proves the claim (verifier, key,
// msg), compared as whole 32-byte words with the claims of its proof frames.
func (fc *FrameContext) HasClaim(verifier, key, msg common.Hash) bool {
	_, ok := fc.Claims[types.Claim{Verifier: verifier, Key: key, Msg: msg}]
	return ok
}

// ProvesSecp256k1Signature reports whether the transaction proves the
// secp256k1 signature of addr over its signature hash: the claim
// (SECP256K1_VERIFIER, addr, sig_hash) of one of its proof frames, as the
// default code tests it.
func (fc *FrameContext) ProvesSecp256k1Signature(addr common.Address) bool {
	return fc.HasClaim(types.AddressClaimKey(params.Secp256k1VerifierAddress), types.AddressClaimKey(addr), fc.SigHash)
}

// FrameContextSnapshot marks a point of the frame context's history to which
// it can be restored when the call that changed it fails. The context
// follows the same journaling scope as state: an approval granted, a receipt
// edited by a cross-frame refill, or an ownership change made in a child call
// is discarded together with that call's state changes. Taking a snapshot
// costs nothing: it is a journal position and a receipt count.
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

// CreditStateRefund attributes a state-gas refill of a slot creation charge
// to the frame that paid it. It returns the share the executing frame's
// budget is refilled with: the full amount when it owns the charge, zero
// otherwise, in which case the refill lowers the owner's receipt instead and
// returns to the payer at settlement without granting the executing frame
// budget it never declared.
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
	if scope&types.ApproveExecution != 0 {
		if fc.SenderApproved {
			return ErrExecutionReverted
		}
		if target != fc.Sender {
			return ErrExecutionReverted
		}
	}
	if scope&types.ApprovePayment != 0 {
		if fc.Payer != nil {
			return ErrExecutionReverted
		}
		if scope&types.ApproveExecution == 0 && !fc.SenderApproved {
			return ErrExecutionReverted
		}
		if statedb.GetBalance(target).Cmp(fc.MaxCost) < 0 {
			return ErrExecutionReverted
		}
	}
	approved, payer := fc.SenderApproved, fc.Payer
	if scope&types.ApproveExecution != 0 {
		approved = true
	}
	if scope&types.ApprovePayment != 0 {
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

// readableFrameData returns the data of the chosen frame, or an exceptional
// halt when the executing frame may not read it: a proof frame reads no
// frame's data, and no frame reads the data of a proof frame. Only its
// verifier receives the proof, so a proof never reaches the execution of
// another frame.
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

func pushWord(scope *ScopeContext, word []byte) {
	scope.Stack.push(new(uint256.Int).SetBytes(word))
}

func pushUint(scope *ScopeContext, v uint64) {
	scope.Stack.push(new(uint256.Int).SetUint64(v))
}

func pushAddress(scope *ScopeContext, addr common.Address) {
	scope.Stack.push(new(uint256.Int).SetBytes(addr[:]))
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
		pushUint(scope, types.FrameTxType)
	case 0x01:
		pushUint(scope, fc.Nonce)
	case 0x02:
		pushAddress(scope, fc.Sender)
	case 0x03:
		scope.Stack.push(new(uint256.Int).Set(fc.MaxPriorityFeePerGas))
	case 0x04:
		scope.Stack.push(new(uint256.Int).Set(fc.MaxFee))
	case 0x07:
		pushUint(scope, uint64(len(evm.TxContext.BlobHashes)))
	case 0x08:
		pushWord(scope, fc.SigHash[:])
	case 0x09:
		pushUint(scope, uint64(len(fc.Frames)))
	case 0x0a:
		pushUint(scope, uint64(fc.CurrentFrame))
	case 0x0b:
		// State gas remaining in the executing frame's pool.
		pushUint(scope, scope.Contract.Gas.StateGas)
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
	pushWord(scope, getData(data, off, 32))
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

// opFrameParam implements the FRAMEPARAM instruction (EIP-8141), giving
// access to frame-scoped information. A frame's status and gas usage are
// read from its live receipt, which exists only once the frame has
// completed: requesting them for the current or a future frame results in
// an exceptional halt.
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
	// completedReceipt returns the receipt of a completed frame, or an
	// exceptional halt for the current or a future frame.
	completedReceipt := func() (*types.FrameReceipt, error) {
		index := frameIndex.Uint64()
		if index >= uint64(fc.CurrentFrame) || index >= uint64(len(fc.Receipts)) {
			return nil, errInvalidTxParam
		}
		return &fc.Receipts[index], nil
	}
	selector, overflow := param.Uint64WithOverflow()
	if overflow {
		return nil, errInvalidTxParam
	}
	switch selector {
	case 0x00:
		pushAddress(scope, frame.ResolvedTarget(fc.Sender))
	case 0x01:
		pushUint(scope, frame.GasLimits.Execution)
	case 0x02:
		pushUint(scope, frame.Mode)
	case 0x03:
		pushUint(scope, frame.Flags)
	case 0x04:
		pushUint(scope, uint64(len(frame.Data)))
	case 0x05:
		receipt, err := completedReceipt()
		if err != nil {
			return nil, err
		}
		pushUint(scope, receipt.Status)
	case 0x06:
		pushUint(scope, frame.Flags&types.ApproveScopeMask)
	case 0x07:
		pushUint(scope, (frame.Flags&types.AtomicBatchFlag)>>2)
	case 0x08:
		value := new(uint256.Int)
		if frame.Value != nil {
			value.Set(frame.Value)
		}
		scope.Stack.push(value)
	case 0x09:
		pushUint(scope, frame.GasLimits.State)
	case 0x0a:
		receipt, err := completedReceipt()
		if err != nil {
			return nil, err
		}
		pushUint(scope, receipt.GasUsed)
	case 0x0b:
		receipt, err := completedReceipt()
		if err != nil {
			return nil, err
		}
		pushUint(scope, receipt.StateGasUsed)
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
		pushUint(scope, 1)
	} else {
		pushUint(scope, 0)
	}
	return nil, nil
}

// memoryApprove returns the memory size required by APPROVE.
func memoryApprove(stack *Stack) (uint64, bool) {
	return calcMemSize64(stack.back(0), stack.back(1))
}

// memoryFrameDataCopy returns the memory size required by FRAMEDATACOPY.
func memoryFrameDataCopy(stack *Stack) (uint64, bool) {
	return calcMemSize64(stack.back(0), stack.back(2))
}
