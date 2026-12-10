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

	"github.com/ethereum/go-ethereum/common"
)

// ErrInvalidInPureContext halts an instruction the pure context of a PROOF
// frame's verifier does not admit (EIP-8141).
var ErrInvalidInPureContext = errors.New("instruction invalid in pure context")

// pureContextAdmitted lists the instruction ranges, inclusive, admitted in
// the pure context of a PROOF frame's verifier, which computes a function of
// its input and its gas limit alone. Any other instruction halts there:
// those that read the call's context, other accounts, the chain, the block,
// storage, or the transaction, calls to code other than a precompile, and
// any instruction a later EIP introduces without admitting it. State writes
// are admitted since they halt as in any static call. STATICCALL is admitted
// only to an active precompile.
var pureContextAdmitted = [][2]OpCode{
	{STOP, SIGNEXTEND},     // arithmetic
	{LT, CLZ},              // comparison and bitwise logic
	{KECCAK256, KECCAK256}, // hashing
	{CALLVALUE, CODECOPY},  // the verifier's input and its own code
	{RETURNDATASIZE, RETURNDATACOPY},
	{POP, MSTORE8}, // stack, memory and control flow
	{SSTORE, JUMPDEST},
	{TSTORE, SWAP16},
	{LOG0, LOG4},
	{DUPN, EXCHANGE},
	{CREATE, CREATE},
	{RETURN, RETURN},
	{CREATE2, CREATE2},
	{STATICCALL, STATICCALL},
	{REVERT, REVERT},
	{SELFDESTRUCT, SELFDESTRUCT},
}

func opInvalidInPureContext(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	return nil, ErrInvalidInPureContext
}

// newPureInstructionSet derives the instruction set of the pure context from
// a fork's instruction set: every instruction the pure context does not admit
// halts, and STATICCALL halts unless its target is an active precompile that
// reads no state (EIP-8151's ECRECOVER reads the signer's code), before any
// gas is charged or state accessed for it.
func newPureInstructionSet(base *JumpTable) *JumpTable {
	halt := &operation{execute: opInvalidInPureContext, maxStack: maxStack(0, 0)}
	jt := new(JumpTable)
	for i := range jt {
		jt[i] = halt
	}
	for _, r := range pureContextAdmitted {
		for op := int(r[0]); op <= int(r[1]); op++ {
			jt[op] = base[op]
		}
	}
	staticCall := *base[STATICCALL]
	callGas := staticCall.dynamicGas
	staticCall.dynamicGas = func(evm *EVM, contract *Contract, stack *Stack, mem *Memory, memorySize uint64) (GasCosts, error) {
		p, ok := evm.precompiles[common.Address(stack.back(1).Bytes20())]
		if !ok {
			return GasCosts{}, ErrInvalidInPureContext
		}
		if _, stateful := p.(statefulPrecompile); stateful {
			return GasCosts{}, ErrInvalidInPureContext
		}
		return callGas(evm, contract, stack, mem, memorySize)
	}
	jt[STATICCALL] = &staticCall
	return jt
}

// pureJumpTable returns the instruction set of the pure context, derived from
// the active one on first use.
func (evm *EVM) pureJumpTable() *JumpTable {
	if evm.pureTable == nil {
		evm.pureTable = newPureInstructionSet(evm.table)
	}
	return evm.pureTable
}
