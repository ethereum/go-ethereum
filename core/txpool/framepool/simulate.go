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
	"bytes"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
)

// ErrTraceViolation marks validation prefixes forbidden by public mempool policy.
var ErrTraceViolation = errors.New("frame validation trace violation")

// frameParamGasUsed is the FRAMEPARAM selector of a frame's execution gas usage.
const frameParamGasUsed = 0x0a

// simulate is the common pool execution path for admission and revalidation.
func (p *FramePool) simulate(head *types.Header, statedb *state.StateDB, tx *types.Transaction, prefix Prefix) error {
	p.simulations.Add(1)
	return simulate(p.chain.Config(), head, statedb, tx, prefix)
}

// simulate runs a classified prefix with verified proofs. The full transaction
// is needed for introspection and escrow. Discard statedb even on success:
// APPROVE increments the sender's nonce and charges its fee budget.
func simulate(config *params.ChainConfig, head *types.Header, statedb *state.StateDB, tx *types.Transaction, prefix Prefix) error {
	msg, err := core.TransactionToMessage(tx, types.MakeSigner(config, head.Number, head.Time), head.BaseFee)
	if err != nil {
		return err
	}
	if prefix.ExpiryFrame >= 0 && !bytes.Equal(statedb.GetCode(params.FrameTxExpiryVerifier), params.FrameTxExpiryVerifierCode) {
		return fmt.Errorf("%w: non-canonical expiry verifier", ErrTraceViolation)
	}
	// Only head number/time and merge status affect fork selection. Other block
	// reads are banned, but safe values let execution finish after a violation.
	ctx := vm.BlockContext{
		CanTransfer: core.CanTransfer, Transfer: core.Transfer,
		GetHash:     func(uint64) common.Hash { return common.Hash{} },
		Coinbase:    head.Coinbase,
		BlockNumber: new(big.Int).Set(head.Number), Time: head.Time,
		Difficulty: new(big.Int), BaseFee: new(big.Int), BlobBaseFee: new(big.Int),
		GasLimit: head.GasLimit, CostPerStateByte: params.CostPerStateByte,
	}
	if head.BaseFee != nil {
		ctx.BaseFee.Set(head.BaseFee)
	}
	if head.Difficulty != nil {
		ctx.Difficulty.Set(head.Difficulty)
	}
	if ctx.Difficulty.Sign() == 0 {
		ctx.Random = &head.MixDigest
	}
	var evm *vm.EVM
	var violation error
	hooks := &tracing.Hooks{
		OnOpcode: func(pc uint64, raw byte, gas, cost uint64, scope tracing.OpContext, data []byte, depth int, opcodeErr error) {
			// The only other code in the prefix is the canonical expiry
			// verifier checked above. It alone may read TIMESTAMP.
			if violation != nil || evm.TxContext.FrameContext.CurrentFrame != prefix.End {
				return
			}
			op := vm.OpCode(raw)
			switch op {
			case vm.GASPRICE, vm.BLOCKHASH, vm.COINBASE, vm.TIMESTAMP, vm.NUMBER, vm.PREVRANDAO, vm.GASLIMIT, vm.BASEFEE, vm.BLOBBASEFEE, vm.SLOTNUM,
				vm.BALANCE, vm.SELFBALANCE, vm.EXTCODESIZE, vm.EXTCODECOPY, vm.EXTCODEHASH, vm.CALL, vm.CALLCODE, vm.DELEGATECALL,
				vm.CREATE, vm.CREATE2, vm.SSTORE, vm.SELFDESTRUCT, vm.SETSELFDELEGATE, vm.INVALID:
				violation = fmt.Errorf("%w: banned opcode %s", ErrTraceViolation, op)
			case vm.STATICCALL:
				stack := scope.StackData()
				if len(stack) >= 2 && !evm.IsPurePrecompile(common.Address(stack[len(stack)-2].Bytes20())) {
					violation = fmt.Errorf("%w: STATICCALL outside pure precompiles", ErrTraceViolation)
				}
			case vm.GAS:
				code := scope.ContractCode()
				if pc+1 >= uint64(len(code)) || vm.OpCode(code[pc+1]) != vm.STATICCALL {
					violation = fmt.Errorf("%w: GAS not followed by STATICCALL", ErrTraceViolation)
				}
			case vm.FRAMEPARAM:
				stack := scope.StackData()
				if len(stack) >= 2 && stack[len(stack)-2].IsUint64() && stack[len(stack)-2].Uint64() == frameParamGasUsed {
					violation = fmt.Errorf("%w: frame gas usage read", ErrTraceViolation)
				}
			}
		},
	}
	evm = vm.NewEVM(ctx, statedb, config, vm.Config{Tracer: hooks})
	err = core.ApplyFramePrefix(evm, msg, prefix.End)
	if violation != nil {
		return violation
	}
	return err
}
