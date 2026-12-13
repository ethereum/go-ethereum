// Copyright 2015 The go-ethereum Authors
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
	"encoding/binary"
	"math"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

func opAdd(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x, y := scope.Stack.pop1Peek1()
	y.Add(x, y)
	return nil, nil
}

func opSub(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x, y := scope.Stack.pop1Peek1()
	y.Sub(x, y)
	return nil, nil
}

func opMul(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x, y := scope.Stack.pop1Peek1()
	y.Mul(x, y)
	return nil, nil
}

func opDiv(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x, y := scope.Stack.pop1Peek1()
	y.Div(x, y)
	return nil, nil
}

func opSdiv(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x, y := scope.Stack.pop1Peek1()
	y.SDiv(x, y)
	return nil, nil
}

func opMod(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x, y := scope.Stack.pop1Peek1()
	y.Mod(x, y)
	return nil, nil
}

func opSmod(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x, y := scope.Stack.pop1Peek1()
	y.SMod(x, y)
	return nil, nil
}

func opExp(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	base, exponent := scope.Stack.pop1Peek1()
	exponent.Exp(base, exponent)
	return nil, nil
}

func opSignExtend(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	back, num := scope.Stack.pop1Peek1()
	num.ExtendSign(num, back)
	return nil, nil
}

func opNot(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x := scope.Stack.peek()
	x.Not(x)
	return nil, nil
}

func opLt(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x, y := scope.Stack.pop1Peek1()
	if x.Lt(y) {
		y.SetOne()
	} else {
		y.Clear()
	}
	return nil, nil
}

func opGt(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x, y := scope.Stack.pop1Peek1()
	if x.Gt(y) {
		y.SetOne()
	} else {
		y.Clear()
	}
	return nil, nil
}

func opSlt(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x, y := scope.Stack.pop1Peek1()
	if x.Slt(y) {
		y.SetOne()
	} else {
		y.Clear()
	}
	return nil, nil
}

func opSgt(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x, y := scope.Stack.pop1Peek1()
	if x.Sgt(y) {
		y.SetOne()
	} else {
		y.Clear()
	}
	return nil, nil
}

func opEq(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x, y := scope.Stack.pop1Peek1()
	if x.Eq(y) {
		y.SetOne()
	} else {
		y.Clear()
	}
	return nil, nil
}

func opIszero(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x := scope.Stack.peek()
	if x.IsZero() {
		x.SetOne()
	} else {
		x.Clear()
	}
	return nil, nil
}

func opAnd(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x, y := scope.Stack.pop1Peek1()
	y.And(x, y)
	return nil, nil
}

func opOr(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x, y := scope.Stack.pop1Peek1()
	y.Or(x, y)
	return nil, nil
}

func opXor(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x, y := scope.Stack.pop1Peek1()
	y.Xor(x, y)
	return nil, nil
}

func opByte(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	th, val := scope.Stack.pop1Peek1()
	val.Byte(th)
	return nil, nil
}

func opAddmod(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x, y, z := scope.Stack.pop2Peek1()
	z.AddMod(x, y, z)
	return nil, nil
}

func opMulmod(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x, y, z := scope.Stack.pop2Peek1()
	z.MulMod(x, y, z)
	return nil, nil
}

// opSHL implements Shift Left
// The SHL instruction (shift left) pops 2 values from the stack, first arg1 and then arg2,
// and pushes on the stack arg2 shifted to the left by arg1 number of bits.
func opSHL(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	// Note, second operand is left in the stack; accumulate result into it, and no need to push it afterwards
	shift, value := scope.Stack.pop1Peek1()
	if shift.LtUint64(256) {
		value.Lsh(value, uint(shift.Uint64()))
	} else {
		value.Clear()
	}
	return nil, nil
}

// opSHR implements Logical Shift Right
// The SHR instruction (logical shift right) pops 2 values from the stack, first arg1 and then arg2,
// and pushes on the stack arg2 shifted to the right by arg1 number of bits with zero fill.
func opSHR(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	// Note, second operand is left in the stack; accumulate result into it, and no need to push it afterwards
	shift, value := scope.Stack.pop1Peek1()
	if shift.LtUint64(256) {
		value.Rsh(value, uint(shift.Uint64()))
	} else {
		value.Clear()
	}
	return nil, nil
}

// opSAR implements Arithmetic Shift Right
// The SAR instruction (arithmetic shift right) pops 2 values from the stack, first arg1 and then arg2,
// and pushes on the stack arg2 shifted to the right by arg1 number of bits with sign extension.
func opSAR(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	shift, value := scope.Stack.pop1Peek1()
	if shift.GtUint64(256) {
		if value.Sign() >= 0 {
			value.Clear()
		} else {
			// Max negative shift: all bits set
			value.SetAllOne()
		}
		return nil, nil
	}
	n := uint(shift.Uint64())
	value.SRsh(value, n)
	return nil, nil
}

func opKeccak256(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	offset, size := scope.Stack.pop1Peek1()
	data := scope.Memory.GetPtr(offset.Uint64(), size.Uint64())

	hash := crypto.Keccak256Hash(data)

	if evm.Config.EnablePreimageRecording {
		evm.StateDB.AddPreimage(hash, data)
	}
	size.SetBytes(hash[:])
	return nil, nil
}

func opAddress(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().SetBytes(scope.Contract.Address().Bytes())
	return nil, nil
}

func opBalance(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	slot := scope.Stack.peek()
	address := common.Address(slot.Bytes20())
	slot.Set(evm.StateDB.GetBalance(address))
	return nil, nil
}

func opOrigin(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().SetBytes(evm.Origin.Bytes())
	return nil, nil
}

func opCaller(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().SetBytes(scope.Contract.Caller().Bytes())
	return nil, nil
}

func opCallValue(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().Set(scope.Contract.value)
	return nil, nil
}

func opCallDataLoad(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x := scope.Stack.peek()
	if offset, overflow := x.Uint64WithOverflow(); !overflow {
		data := getData(scope.Contract.Input, offset, 32)
		x.SetBytes(data)
	} else {
		x.Clear()
	}
	return nil, nil
}

func opCallDataSize(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().SetUint64(uint64(len(scope.Contract.Input)))
	return nil, nil
}

func opCallDataCopy(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	memOffset, dataOffset, length := scope.Stack.pop3()
	dataOffset64, overflow := dataOffset.Uint64WithOverflow()
	if overflow {
		dataOffset64 = math.MaxUint64
	}
	// These values are checked for overflow during gas cost calculation
	memOffset64 := memOffset.Uint64()
	length64 := length.Uint64()
	scope.Memory.Set(memOffset64, length64, getData(scope.Contract.Input, dataOffset64, length64))

	return nil, nil
}

func opReturnDataSize(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().SetUint64(uint64(len(evm.returnData)))
	return nil, nil
}

func opReturnDataCopy(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	memOffset, dataOffset, length := scope.Stack.pop3()

	offset64, overflow := dataOffset.Uint64WithOverflow()
	if overflow {
		return nil, ErrReturnDataOutOfBounds
	}
	// we can reuse dataOffset now (aliasing it for clarity)
	var end = dataOffset
	end.Add(dataOffset, length)
	end64, overflow := end.Uint64WithOverflow()
	if overflow || uint64(len(evm.returnData)) < end64 {
		return nil, ErrReturnDataOutOfBounds
	}
	scope.Memory.Set(memOffset.Uint64(), length.Uint64(), evm.returnData[offset64:end64])
	return nil, nil
}

func opExtCodeSize(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	slot := scope.Stack.peek()
	slot.SetUint64(uint64(evm.StateDB.GetCodeSize(slot.Bytes20())))
	return nil, nil
}

func opCodeSize(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().SetUint64(uint64(len(scope.Contract.Code)))
	return nil, nil
}

func opCodeCopy(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	memOffset, codeOffset, length := scope.Stack.pop3()
	uint64CodeOffset, overflow := codeOffset.Uint64WithOverflow()
	if overflow {
		uint64CodeOffset = math.MaxUint64
	}

	codeCopy := getData(scope.Contract.Code, uint64CodeOffset, length.Uint64())
	scope.Memory.Set(memOffset.Uint64(), length.Uint64(), codeCopy)
	return nil, nil
}

func opExtCodeCopy(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		stack                            = scope.Stack
		a, memOffset, codeOffset, length = stack.pop4()
	)
	uint64CodeOffset, overflow := codeOffset.Uint64WithOverflow()
	if overflow {
		uint64CodeOffset = math.MaxUint64
	}
	addr := common.Address(a.Bytes20())
	code := evm.StateDB.GetCode(addr)
	codeCopy := getData(code, uint64CodeOffset, length.Uint64())
	scope.Memory.Set(memOffset.Uint64(), length.Uint64(), codeCopy)

	return nil, nil
}

// opExtCodeHash returns the code hash of a specified account.
// There are several cases when the function is called, while we can relay everything
// to `state.GetCodeHash` function to ensure the correctness.
//
//  1. Caller tries to get the code hash of a normal contract account, state
//     should return the relative code hash and set it as the result.
//
//  2. Caller tries to get the code hash of a non-existent account, state should
//     return common.Hash{} and zero will be set as the result.
//
//  3. Caller tries to get the code hash for an account without contract code, state
//     should return emptyCodeHash(0xc5d246...) as the result.
//
//  4. Caller tries to get the code hash of a precompiled account, the result should be
//     zero or emptyCodeHash.
//
// It is worth noting that in order to avoid unnecessary create and clean, all precompile
// accounts on mainnet have been transferred 1 wei, so the return here should be
// emptyCodeHash. If the precompile account is not transferred any amount on a private or
// customized chain, the return value will be zero.
//
//  5. Caller tries to get the code hash for an account which is marked as self-destructed
//     in the current transaction, the code hash of this account should be returned.
//
//  6. Caller tries to get the code hash for an account which is marked as deleted, this
//     account should be regarded as a non-existent account and zero should be returned.
func opExtCodeHash(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	slot := scope.Stack.peek()
	address := common.Address(slot.Bytes20())
	if evm.StateDB.Empty(address) {
		slot.Clear()
	} else {
		slot.SetBytes(evm.StateDB.GetCodeHash(address).Bytes())
	}
	return nil, nil
}

func opGasprice(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().Set(evm.GasPrice)
	return nil, nil
}

func opBlockhash(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	num := scope.Stack.peek()
	num64, valid := blockHashNumber(evm, num)
	if !valid {
		num.Clear()
		return nil, nil
	}
	res := evm.Context.GetHash(num64)
	if witness := evm.StateDB.Witness(); witness != nil {
		witness.AddBlockHash(num64)
	}
	traceBlockHashRead(evm, num64, res)
	num.SetBytes(res[:])
	return nil, nil
}

// opBlockhashEIP7709 resolves BLOCKHASH from the EIP-2935 history storage.
func opBlockhashEIP7709(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	num := scope.Stack.peek()
	num64, valid := blockHashNumber(evm, num)
	if !valid {
		num.Clear()
		return nil, nil
	}
	res := evm.StateDB.GetState(params.HistoryStorageAddress, historyStorageSlot(num64))
	traceBlockHashRead(evm, num64, res)
	num.SetBytes(res[:])
	return nil, nil
}

// blockHashNumber checks whether `num` is in the range that the
// BLOCKHASH opcode is allowed to query.
// This is anywhere from the parent block to 256 blocks in the past.
// Explicitly, this covers [currentBlock-256, currentBlock-1]
func blockHashNumber(evm *EVM, num *uint256.Int) (uint64, bool) {
	num64, overflow := num.Uint64WithOverflow()
	if overflow {
		return 0, false
	}
	upper := evm.Context.BlockNumber.Uint64()
	var lower uint64
	if upper >= 257 {
		lower = upper - 256
	}
	return num64, num64 >= lower && num64 < upper
}

func historyStorageSlot(number uint64) common.Hash {
	var slot common.Hash
	binary.BigEndian.PutUint64(slot[24:], number%params.HistoryServeWindow)
	return slot
}

func traceBlockHashRead(evm *EVM, number uint64, hash common.Hash) {
	if tracer := evm.Config.Tracer; tracer != nil && tracer.OnBlockHashRead != nil {
		tracer.OnBlockHashRead(number, hash)
	}
}

func opCoinbase(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().SetBytes(evm.Context.Coinbase.Bytes())
	return nil, nil
}

func opTimestamp(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().SetUint64(evm.Context.Time)
	return nil, nil
}

func opNumber(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().SetFromBig(evm.Context.BlockNumber)
	return nil, nil
}

func opDifficulty(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().SetFromBig(evm.Context.Difficulty)
	return nil, nil
}

func opRandom(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().SetBytes(evm.Context.Random.Bytes())
	return nil, nil
}

func opGasLimit(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().SetUint64(evm.Context.GasLimit)
	return nil, nil
}

func opPop(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.drop()
	return nil, nil
}

func opMload(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	v := scope.Stack.peek()
	offset := v.Uint64()
	v.SetBytes(scope.Memory.GetPtr(offset, 32))
	return nil, nil
}

func opMstore(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	mStart, val := scope.Stack.pop2()
	scope.Memory.Set32(mStart.Uint64(), val)
	return nil, nil
}

func opMstore8(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	off, val := scope.Stack.pop2()
	scope.Memory.store[off.Uint64()] = byte(val.Uint64())
	return nil, nil
}

func opSload(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	loc := scope.Stack.peek()
	hash := common.Hash(loc.Bytes32())
	val := evm.StateDB.GetState(scope.Contract.Address(), hash)
	loc.SetBytes(val.Bytes())
	return nil, nil
}

func opSstore(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	if evm.readOnly {
		return nil, ErrWriteProtection
	}
	loc, val := scope.Stack.pop2()
	evm.StateDB.SetState(scope.Contract.Address(), loc.Bytes32(), val.Bytes32())
	return nil, nil
}

func opJump(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	if evm.abort.Load() {
		return nil, errStopToken
	}
	pos := scope.Stack.pop1()
	if !scope.Contract.validJumpdest(pos) {
		return nil, ErrInvalidJump
	}
	*pc = pos.Uint64() - 1 // pc will be increased by the interpreter loop
	return nil, nil
}

func opJumpi(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	if evm.abort.Load() {
		return nil, errStopToken
	}
	pos, cond := scope.Stack.pop2()
	if !cond.IsZero() {
		if !scope.Contract.validJumpdest(pos) {
			return nil, ErrInvalidJump
		}
		*pc = pos.Uint64() - 1 // pc will be increased by the interpreter loop
	}
	return nil, nil
}

func opJumpdest(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	return nil, nil
}

func opPc(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	elem := scope.Stack.get()
	elem.SetUint64(*pc)
	return nil, nil
}

func opMsize(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	elem := scope.Stack.get()
	elem.SetUint64(uint64(scope.Memory.Len()))
	return nil, nil
}

func opGas(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().SetUint64(scope.Contract.Gas.ExecutionGas)
	return nil, nil
}

func opSwap1(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.swap1()
	return nil, nil
}

func opSwap2(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.swap2()
	return nil, nil
}

func opSwap3(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.swap3()
	return nil, nil
}

func opSwap4(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.swap4()
	return nil, nil
}

func opSwap5(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.swap5()
	return nil, nil
}

func opSwap6(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.swap6()
	return nil, nil
}

func opSwap7(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.swap7()
	return nil, nil
}

func opSwap8(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.swap8()
	return nil, nil
}

func opSwap9(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.swap9()
	return nil, nil
}

func opSwap10(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.swap10()
	return nil, nil
}

func opSwap11(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.swap11()
	return nil, nil
}

func opSwap12(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.swap12()
	return nil, nil
}

func opSwap13(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.swap13()
	return nil, nil
}

func opSwap14(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.swap14()
	return nil, nil
}

func opSwap15(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.swap15()
	return nil, nil
}

func opSwap16(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.swap16()
	return nil, nil
}

func opCreate(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		value        = scope.Stack.pop()
		offset, size = scope.Stack.pop(), scope.Stack.pop()
		input        = scope.Memory.GetCopy(offset.Uint64(), size.Uint64())
		contractAddr = crypto.CreateAddress(scope.Contract.Address(), evm.StateDB.GetNonce(scope.Contract.Address()))
	)
	creationCharged, halt, err := evm.chargeAccountCreation(scope, contractAddr, &value)
	if halt {
		return nil, err
	}
	// Apply EIP-150 to the execution gas left after the state charge.
	forward := scope.Contract.Gas.ExecutionGas
	if evm.chainRules.IsEIP150 {
		forward -= forward / 64
	}

	// reuse size int for stackvalue
	stackvalue := size

	child := scope.Contract.forwardGas(forward, evm.Config.Tracer, tracing.GasChangeCallContractCreation)
	res, addr, result, suberr := evm.create(scope.Contract.Address(), input, child, &value, contractAddr, CREATE)

	// Push item on the stack based on the returned error. If the ruleset is
	// homestead we must check for CodeStoreOutOfGasError (homestead only
	// rule) and treat as an error, if the ruleset is frontier we must
	// ignore this error and pretend the operation was successful.
	if evm.chainRules.IsHomestead && suberr == ErrCodeStoreOutOfGas {
		stackvalue.Clear()
	} else if suberr != nil && suberr != ErrCodeStoreOutOfGas {
		stackvalue.Clear()
	} else {
		stackvalue.SetBytes(addr.Bytes())
	}
	scope.Stack.push(&stackvalue)

	// Refund the leftover gas back to current frame
	scope.Contract.refundGas(result, evm.Config.Tracer)

	// Refill the account-creation charge if the create frame failed (reverted,
	// halted exceptionally, or collided); a successful creation consumes it.
	// This rule is only applied since the Amsterdam, therefore all non-nil vm
	// error can be interpreted as deployment failure.
	if creationCharged && suberr != nil {
		scope.Contract.refundState(params.AccountCreationSize*evm.Context.CostPerStateByte, evm.Config.Tracer, tracing.GasChangeRefundAccountCreation)
	}
	if suberr == ErrExecutionReverted {
		evm.returnData = res // set REVERT data to return data buffer
		return res, nil
	}
	evm.returnData = nil // clear dirty return data buffer
	return nil, nil
}

func opCreate2(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		endowment    = scope.Stack.pop()
		offset, size = scope.Stack.pop(), scope.Stack.pop()
		salt         = scope.Stack.pop()
		input        = scope.Memory.GetCopy(offset.Uint64(), size.Uint64())
		inithash     = crypto.Keccak256Hash(input)
		contractAddr = crypto.CreateAddress2(scope.Contract.Address(), salt.Bytes32(), inithash[:])
	)
	creationCharged, halt, err := evm.chargeAccountCreation(scope, contractAddr, &endowment)
	if halt {
		return nil, err
	}
	// Apply EIP-150 to the execution gas left after the state charge.
	forward := scope.Contract.Gas.ExecutionGas
	forward -= forward / 64

	// reuse size int for stackvalue
	stackvalue := size
	child := scope.Contract.forwardGas(forward, evm.Config.Tracer, tracing.GasChangeCallContractCreation2)
	res, addr, result, suberr := evm.create(scope.Contract.Address(), input, child, &endowment, contractAddr, CREATE2)
	// Push item on the stack based on the returned error.
	if suberr != nil {
		stackvalue.Clear()
	} else {
		stackvalue.SetBytes(addr.Bytes())
	}
	scope.Stack.push(&stackvalue)

	// Refund the leftover gas back to current frame
	scope.Contract.refundGas(result, evm.Config.Tracer)

	// Refill the account-creation charge if the create frame failed (reverted,
	// halted exceptionally, or collided); a successful creation consumes it.
	// This rule is only applied since the Amsterdam, therefore all non-nil vm
	// error can be interpreted as deployment failure.
	if creationCharged && suberr != nil {
		scope.Contract.refundState(params.AccountCreationSize*evm.Context.CostPerStateByte, evm.Config.Tracer, tracing.GasChangeRefundAccountCreation)
	}
	if suberr == ErrExecutionReverted {
		evm.returnData = res // set REVERT data to return data buffer
		return res, nil
	}
	evm.returnData = nil // clear dirty return data buffer
	return nil, nil
}

func opCall(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	stack := scope.Stack
	// Pop gas. The actual gas in evm.callGasTemp.
	// We can use this as a temporary value
	temp := stack.pop()
	gas := evm.callGasTemp
	// Pop other call parameters.
	addr, value, inOffset, inSize, retOffset, retSize := stack.pop(), stack.pop(), stack.pop(), stack.pop(), stack.pop(), stack.pop()
	toAddr := common.Address(addr.Bytes20())
	// Get the arguments from the memory.
	args := scope.Memory.GetPtr(inOffset.Uint64(), inSize.Uint64())

	if evm.readOnly && !value.IsZero() {
		return nil, ErrWriteProtection
	}
	if !value.IsZero() {
		gas += params.CallStipend
	}

	// Execution gas for the forward was already pre-deducted by the dynamic
	// gas table (see makeCallVariantGasCallEIP*); only the state reservoir
	// needs to be handed off to the child here.
	childBudget := NewGasBudget(gas, scope.Contract.Gas.StateGas)
	ret, result, err := evm.Call(scope.Contract.Address(), toAddr, args, childBudget, &value)

	if err != nil {
		temp.Clear()
	} else {
		temp.SetOne()
	}
	stack.push(&temp)

	if err == nil || err == ErrExecutionReverted {
		scope.Memory.Set(retOffset.Uint64(), retSize.Uint64(), ret)
	}
	scope.Contract.refundGas(result, evm.Config.Tracer)

	// If the call frame reverts or halts exceptionally, the charged state-gas
	// is refilled back to the state reservoir in Amsterdam.
	if evm.chainRules.IsAmsterdam && err != nil && !value.IsZero() && evm.StateDB.Empty(toAddr) {
		scope.Contract.refundState(params.AccountCreationSize*evm.Context.CostPerStateByte, evm.Config.Tracer, tracing.GasChangeRefundAccountCreation)
	}
	evm.returnData = ret
	return ret, nil
}

func opCallCode(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	// Pop gas. The actual gas is in evm.callGasTemp.
	stack := scope.Stack
	// We use it as a temporary value
	temp := stack.pop()
	gas := evm.callGasTemp
	// Pop other call parameters.
	addr, value, inOffset, inSize, retOffset, retSize := stack.pop(), stack.pop(), stack.pop(), stack.pop(), stack.pop(), stack.pop()
	toAddr := common.Address(addr.Bytes20())
	// Get arguments from the memory.
	args := scope.Memory.GetPtr(inOffset.Uint64(), inSize.Uint64())

	if !value.IsZero() {
		gas += params.CallStipend
	}
	// Execution gas for the forward was already pre-deducted by the dynamic
	// gas table, only the state reservoir needs to be handed off to the
	// child here.
	childBudget := NewGasBudget(gas, scope.Contract.Gas.StateGas)
	ret, result, err := evm.CallCode(scope.Contract.Address(), toAddr, args, childBudget, &value)
	if err != nil {
		temp.Clear()
	} else {
		temp.SetOne()
	}
	stack.push(&temp)
	if err == nil || err == ErrExecutionReverted {
		scope.Memory.Set(retOffset.Uint64(), retSize.Uint64(), ret)
	}

	scope.Contract.refundGas(result, evm.Config.Tracer)

	evm.returnData = ret
	return ret, nil
}

func opDelegateCall(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	stack := scope.Stack
	// Pop gas. The actual gas is in evm.callGasTemp.
	// We use it as a temporary value
	temp := stack.pop()
	gas := evm.callGasTemp
	// Pop other call parameters.
	addr, inOffset, inSize, retOffset, retSize := stack.pop(), stack.pop(), stack.pop(), stack.pop(), stack.pop()
	toAddr := common.Address(addr.Bytes20())
	// Get arguments from the memory.
	args := scope.Memory.GetPtr(inOffset.Uint64(), inSize.Uint64())

	// Execution gas for the forward was already pre-deducted by the dynamic
	// gas table, only the state reservoir needs to be handed off to the
	// child here.
	childBudget := NewGasBudget(gas, scope.Contract.Gas.StateGas)
	ret, result, err := evm.DelegateCall(scope.Contract.Caller(), scope.Contract.Address(), toAddr, args, childBudget, scope.Contract.value)
	if err != nil {
		temp.Clear()
	} else {
		temp.SetOne()
	}
	stack.push(&temp)
	if err == nil || err == ErrExecutionReverted {
		scope.Memory.Set(retOffset.Uint64(), retSize.Uint64(), ret)
	}
	scope.Contract.refundGas(result, evm.Config.Tracer)

	evm.returnData = ret
	return ret, nil
}

func opStaticCall(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	// Pop gas. The actual gas is in evm.callGasTemp.
	stack := scope.Stack
	// We use it as a temporary value
	temp := stack.pop()
	gas := evm.callGasTemp
	// Pop other call parameters.
	addr, inOffset, inSize, retOffset, retSize := stack.pop(), stack.pop(), stack.pop(), stack.pop(), stack.pop()
	toAddr := common.Address(addr.Bytes20())
	// Get arguments from the memory.
	args := scope.Memory.GetPtr(inOffset.Uint64(), inSize.Uint64())

	// Execution gas for the forward was already pre-deducted by the dynamic
	// gas table, only the state reservoir needs to be handed off to the
	// child here.
	childBudget := NewGasBudget(gas, scope.Contract.Gas.StateGas)
	ret, result, err := evm.StaticCall(scope.Contract.Address(), toAddr, args, childBudget)
	if err != nil {
		temp.Clear()
	} else {
		temp.SetOne()
	}
	stack.push(&temp)
	if err == nil || err == ErrExecutionReverted {
		scope.Memory.Set(retOffset.Uint64(), retSize.Uint64(), ret)
	}

	scope.Contract.refundGas(result, evm.Config.Tracer)

	evm.returnData = ret
	return ret, nil
}

func opReturn(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	offset, size := scope.Stack.pop2()
	ret := scope.Memory.GetCopy(offset.Uint64(), size.Uint64())

	return ret, errStopToken
}

func opRevert(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	offset, size := scope.Stack.pop2()
	ret := scope.Memory.GetCopy(offset.Uint64(), size.Uint64())

	evm.returnData = ret
	return ret, ErrExecutionReverted
}

func opUndefined(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	return nil, &ErrInvalidOpCode{opcode: OpCode(scope.Contract.Code[*pc])}
}

func opStop(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	return nil, errStopToken
}

func opSelfdestruct(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	if evm.readOnly {
		return nil, ErrWriteProtection
	}
	var (
		this        = scope.Contract.Address()
		balance     = evm.StateDB.GetBalance(this)
		top         = scope.Stack.pop1()
		beneficiary = common.Address(top.Bytes20())
	)
	// The funds are burned immediately if the beneficiary is the caller itself,
	// in this case, the beneficiary's balance is not increased.
	if this != beneficiary {
		evm.StateDB.AddBalance(beneficiary, balance, tracing.BalanceIncreaseSelfdestruct)
	}
	// Clear any leftover funds for the account being destructed.
	evm.StateDB.SubBalance(this, balance, tracing.BalanceDecreaseSelfdestruct)
	evm.StateDB.SelfDestruct(this)

	if tracer := evm.Config.Tracer; tracer != nil {
		tracer.EmitEnter(evm.depth, byte(SELFDESTRUCT), this, beneficiary, []byte{}, tracing.Gas{}, balance.ToBig())
		tracer.EmitExit(evm.depth, []byte{}, tracing.Gas{}, tracing.Gas{}, tracing.FrameGasUsage{}, nil, false)
	}
	return nil, errStopToken
}

func opSelfdestruct6780(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	if evm.readOnly {
		return nil, ErrWriteProtection
	}
	var (
		this        = scope.Contract.Address()
		balance     = evm.StateDB.GetBalance(this)
		top         = scope.Stack.pop1()
		beneficiary = common.Address(top.Bytes20())
		newContract = evm.StateDB.IsNewContract(this)
	)
	// Contract is new and will actually be deleted.
	if newContract {
		if this != beneficiary { // Skip no-op transfer when self-destructing to self.
			evm.StateDB.AddBalance(beneficiary, balance, tracing.BalanceIncreaseSelfdestruct)
			evm.StateDB.SubBalance(this, balance, tracing.BalanceDecreaseSelfdestruct)
		} else if !evm.chainRules.IsAmsterdam {
			// Self-destructing to self burns the balance prior to EIP-8246.
			// EIP-8246 (Amsterdam) removes this burn: the balance is left
			// untouched and the account is preserved as a balance-only account
			// at transaction finalization (unless its balance is zero, in which
			// case EIP-161 deletes it).
			evm.StateDB.SubBalance(this, balance, tracing.BalanceDecreaseSelfdestruct)
		}
		evm.StateDB.SelfDestruct(this)
	}

	// Contract already exists, only do transfer if beneficiary is not self.
	if !newContract && this != beneficiary {
		evm.StateDB.SubBalance(this, balance, tracing.BalanceDecreaseSelfdestruct)
		evm.StateDB.AddBalance(beneficiary, balance, tracing.BalanceIncreaseSelfdestruct)
	}
	// EIP-7708: emit a transfer log for the moved balance. EIP-8246 removes the
	// SELFDESTRUCT burn entirely, so there is no longer a burn to log.
	if evm.chainRules.IsAmsterdam && !balance.IsZero() && this != beneficiary {
		evm.StateDB.AddLog(types.EthTransferLog(this, beneficiary, balance))
	}

	if tracer := evm.Config.Tracer; tracer != nil {
		tracer.EmitEnter(evm.depth, byte(SELFDESTRUCT), this, beneficiary, []byte{}, tracing.Gas{}, balance.ToBig())
		tracer.EmitExit(evm.depth, []byte{}, tracing.Gas{}, tracing.Gas{}, tracing.FrameGasUsage{}, nil, false)
	}
	return nil, errStopToken
}

// DecodeSingle decodes the immediate operand of a backward-compatible DUPN or SWAPN instruction (EIP-8024)
// into its stack depth. Immediates in the forbidden range [91, 127] have no depth.
// https://eips.ethereum.org/EIPS/eip-8024
func DecodeSingle(x byte) int {
	// Depths 1-16 are already covered by the legacy opcodes. The forbidden byte range [91, 127] removes
	// 37 values from the 256 possible immediates, leaving 219 usable values, so this encoding covers depths
	// 17 through 235. The immediate is encoded as (x + 111) % 256, where 111 is chosen so that these values
	// avoid the forbidden range. Decoding is simply the modular inverse (i.e. 111+145=256).
	return (int(x) + 145) % 256
}

// DecodePair decodes the immediate operand of a backward-compatible EXCHANGE
// instruction (EIP-8024) into stack indices (n, m) where 1 <= n < m
// and n + m <= 30. The forbidden byte range [82, 127] removes 46 values from
// the 256 possible immediates, leaving exactly 210 usable bytes. Immediates in
// the forbidden range have no stack indices.
// https://eips.ethereum.org/EIPS/eip-8024
func DecodePair(x byte) (int, int) {
	// XOR with 143 remaps the forbidden bytes [82, 127] to an unused corner
	// of the 16x16 grid below.
	k := int(x ^ 143)
	// Split into row q and column r of a 16x16 grid. The 210 valid pairs
	// occupy two triangles within this grid.
	q, r := k/16, k%16
	// Upper triangle (q < r): pairs where m <= 16, encoded directly as
	// (q+1, r+1).
	if q < r {
		return q + 1, r + 1
	}
	// Lower triangle: pairs where m > 16, recovered as (r+1, 29-q).
	return r + 1, 29 - q
}

func opDupN(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	code := scope.Contract.Code
	i := *pc + 1

	// If the immediate byte is missing, treat as 0x00 (same convention as PUSHn).
	var x byte
	if i < uint64(len(code)) {
		x = code[i]
	}

	// This range is excluded to preserve compatibility with existing opcodes.
	if x > 90 && x < 128 {
		operand := x
		return nil, &ErrInvalidOpCode{opcode: DUPN, operand: &operand}
	}
	n := DecodeSingle(x)

	// DUPN duplicates the n'th stack item, so the stack must contain at least n elements.
	if scope.Stack.len() < n {
		return nil, &ErrStackUnderflow{stackLen: scope.Stack.len(), required: n}
	}

	//The n‘th stack item is duplicated at the top of the stack.
	scope.Stack.push(scope.Stack.back(n - 1))
	*pc += 1
	return nil, nil
}

func opSwapN(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	code := scope.Contract.Code
	i := *pc + 1

	// If the immediate byte is missing, treat as 0x00 (same convention as PUSHn).
	var x byte
	if i < uint64(len(code)) {
		x = code[i]
	}

	// This range is excluded to preserve compatibility with existing opcodes.
	if x > 90 && x < 128 {
		operand := x
		return nil, &ErrInvalidOpCode{opcode: SWAPN, operand: &operand}
	}
	n := DecodeSingle(x)

	// SWAPN operates on the top and n+1 stack items, so the stack must contain at least n+1 elements.
	if scope.Stack.len() < n+1 {
		return nil, &ErrStackUnderflow{stackLen: scope.Stack.len(), required: n + 1}
	}

	// The (n+1)’th stack item is swapped with the top of the stack.
	top := scope.Stack.peek()
	nth := scope.Stack.back(n)
	*top, *nth = *nth, *top
	*pc += 1
	return nil, nil
}

func opExchange(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	code := scope.Contract.Code
	i := *pc + 1

	// If the immediate byte is missing, treat as 0x00 (same convention as PUSHn).
	var x byte
	if i < uint64(len(code)) {
		x = code[i]
	}

	// This range is excluded both to preserve compatibility with existing opcodes
	// and to keep decode_pair’s 16-aligned arithmetic mapping valid (0–81, 128–255).
	if x > 81 && x < 128 {
		operand := x
		return nil, &ErrInvalidOpCode{opcode: EXCHANGE, operand: &operand}
	}
	n, m := DecodePair(x)
	need := max(n, m) + 1

	// EXCHANGE operates on the (n+1)'th and (m+1)'th stack items,
	// so the stack must contain at least max(n, m)+1 elements.
	if scope.Stack.len() < need {
		return nil, &ErrStackUnderflow{stackLen: scope.Stack.len(), required: need}
	}

	// The (n+1)’th stack item is swapped with the (m+1)’th stack item.
	nth := scope.Stack.back(n)
	mth := scope.Stack.back(m)
	*nth, *mth = *mth, *nth
	*pc += 1
	return nil, nil
}

// following functions are used by the instruction jump  table

// make log instruction function
func makeLog(size int) executionFunc {
	return func(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
		if evm.readOnly {
			return nil, ErrWriteProtection
		}
		topics := make([]common.Hash, size)
		stack := scope.Stack
		mStart, mSize := stack.pop2()
		for i := 0; i < size; i++ {
			addr := stack.pop1()
			topics[i] = addr.Bytes32()
		}

		d := scope.Memory.GetCopy(mStart.Uint64(), mSize.Uint64())
		evm.StateDB.AddLog(&types.Log{
			Address: scope.Contract.Address(),
			Topics:  topics,
			Data:    d,
		})

		return nil, nil
	}
}

// opPush1 is a specialized version of pushN
func opPush1(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	codeLen := uint64(len(scope.Contract.Code))
	elem := scope.Stack.get()
	*pc += 1
	if *pc < codeLen {
		elem.SetUint64(uint64(scope.Contract.Code[*pc]))
	} else {
		elem.Clear()
	}
	return nil, nil
}

// opPush2 is a specialized version of pushN
func opPush2(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	codeLen := uint64(len(scope.Contract.Code))
	elem := scope.Stack.get()
	if *pc+2 < codeLen {
		elem.SetBytes2(scope.Contract.Code[*pc+1 : *pc+3])
	} else if *pc+1 < codeLen {
		elem.SetUint64(uint64(scope.Contract.Code[*pc+1]) << 8)
	} else {
		elem.Clear()
	}
	*pc += 2
	return nil, nil
}

func opPush3(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+3)
	)
	elem := scope.Stack.get()
	if end-start == 3 {
		elem.SetBytes3(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 3 - len(pushData)
		if missing := 3 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 3
	return nil, nil
}

func opPush4(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+4)
	)
	elem := scope.Stack.get()
	if end-start == 4 {
		elem.SetBytes4(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 4 - len(pushData)
		if missing := 4 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 4
	return nil, nil
}

func opPush5(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+5)
	)
	elem := scope.Stack.get()
	if end-start == 5 {
		elem.SetBytes5(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 5 - len(pushData)
		if missing := 5 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 5
	return nil, nil
}

func opPush6(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+6)
	)
	elem := scope.Stack.get()
	if end-start == 6 {
		elem.SetBytes6(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 6 - len(pushData)
		if missing := 6 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 6
	return nil, nil
}

func opPush7(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+7)
	)
	elem := scope.Stack.get()
	if end-start == 7 {
		elem.SetBytes7(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 7 - len(pushData)
		if missing := 7 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 7
	return nil, nil
}

func opPush8(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+8)
	)
	elem := scope.Stack.get()
	if end-start == 8 {
		elem.SetBytes8(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 8 - len(pushData)
		if missing := 8 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 8
	return nil, nil
}

func opPush9(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+9)
	)
	elem := scope.Stack.get()
	if end-start == 9 {
		elem.SetBytes9(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 9 - len(pushData)
		if missing := 9 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 9
	return nil, nil
}

func opPush10(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+10)
	)
	elem := scope.Stack.get()
	if end-start == 10 {
		elem.SetBytes10(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 10 - len(pushData)
		if missing := 10 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 10
	return nil, nil
}

func opPush11(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+11)
	)
	elem := scope.Stack.get()
	if end-start == 11 {
		elem.SetBytes11(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 11 - len(pushData)
		if missing := 11 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 11
	return nil, nil
}

func opPush12(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+12)
	)
	elem := scope.Stack.get()
	if end-start == 12 {
		elem.SetBytes12(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 12 - len(pushData)
		if missing := 12 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 12
	return nil, nil
}

func opPush13(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+13)
	)
	elem := scope.Stack.get()
	if end-start == 13 {
		elem.SetBytes13(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 13 - len(pushData)
		if missing := 13 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 13
	return nil, nil
}

func opPush14(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+14)
	)
	elem := scope.Stack.get()
	if end-start == 14 {
		elem.SetBytes14(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 14 - len(pushData)
		if missing := 14 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 14
	return nil, nil
}

func opPush15(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+15)
	)
	elem := scope.Stack.get()
	if end-start == 15 {
		elem.SetBytes15(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 15 - len(pushData)
		if missing := 15 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 15
	return nil, nil
}

func opPush16(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+16)
	)
	elem := scope.Stack.get()
	if end-start == 16 {
		elem.SetBytes16(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 16 - len(pushData)
		if missing := 16 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 16
	return nil, nil
}

func opPush17(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+17)
	)
	elem := scope.Stack.get()
	if end-start == 17 {
		elem.SetBytes17(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 17 - len(pushData)
		if missing := 17 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 17
	return nil, nil
}

func opPush18(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+18)
	)
	elem := scope.Stack.get()
	if end-start == 18 {
		elem.SetBytes18(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 18 - len(pushData)
		if missing := 18 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 18
	return nil, nil
}

func opPush19(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+19)
	)
	elem := scope.Stack.get()
	if end-start == 19 {
		elem.SetBytes19(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 19 - len(pushData)
		if missing := 19 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 19
	return nil, nil
}

func opPush20(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+20)
	)
	elem := scope.Stack.get()
	if end-start == 20 {
		elem.SetBytes20(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 20 - len(pushData)
		if missing := 20 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 20
	return nil, nil
}

func opPush21(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+21)
	)
	elem := scope.Stack.get()
	if end-start == 21 {
		elem.SetBytes21(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 21 - len(pushData)
		if missing := 21 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 21
	return nil, nil
}

func opPush22(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+22)
	)
	elem := scope.Stack.get()
	if end-start == 22 {
		elem.SetBytes22(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 22 - len(pushData)
		if missing := 22 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 22
	return nil, nil
}

func opPush23(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+23)
	)
	elem := scope.Stack.get()
	if end-start == 23 {
		elem.SetBytes23(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 23 - len(pushData)
		if missing := 23 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 23
	return nil, nil
}

func opPush24(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+24)
	)
	elem := scope.Stack.get()
	if end-start == 24 {
		elem.SetBytes24(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 24 - len(pushData)
		if missing := 24 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 24
	return nil, nil
}

func opPush25(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+25)
	)
	elem := scope.Stack.get()
	if end-start == 25 {
		elem.SetBytes25(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 25 - len(pushData)
		if missing := 25 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 25
	return nil, nil
}

func opPush26(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+26)
	)
	elem := scope.Stack.get()
	if end-start == 26 {
		elem.SetBytes26(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 26 - len(pushData)
		if missing := 26 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 26
	return nil, nil
}

func opPush27(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+27)
	)
	elem := scope.Stack.get()
	if end-start == 27 {
		elem.SetBytes27(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 27 - len(pushData)
		if missing := 27 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 27
	return nil, nil
}

func opPush28(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+28)
	)
	elem := scope.Stack.get()
	if end-start == 28 {
		elem.SetBytes28(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 28 - len(pushData)
		if missing := 28 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 28
	return nil, nil
}

func opPush29(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+29)
	)
	elem := scope.Stack.get()
	if end-start == 29 {
		elem.SetBytes29(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 29 - len(pushData)
		if missing := 29 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 29
	return nil, nil
}

func opPush30(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+30)
	)
	elem := scope.Stack.get()
	if end-start == 30 {
		elem.SetBytes30(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 30 - len(pushData)
		if missing := 30 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 30
	return nil, nil
}

func opPush31(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+31)
	)
	elem := scope.Stack.get()
	if end-start == 31 {
		elem.SetBytes31(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 31 - len(pushData)
		if missing := 31 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 31
	return nil, nil
}

func opPush32(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	var (
		codeLen = len(scope.Contract.Code)
		start   = min(codeLen, int(*pc+1))
		end     = min(codeLen, start+32)
	)
	elem := scope.Stack.get()
	if end-start == 32 {
		elem.SetBytes32(scope.Contract.Code[start:end])
	} else {
		elem.SetBytes(scope.Contract.Code[start:end])

		// Missing bytes: 32 - len(pushData)
		if missing := 32 - (end - start); missing > 0 {
			elem.Lsh(elem, uint(8*missing))
		}
	}
	*pc += 32
	return nil, nil
}

func opDup1(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.dup(1)
	return nil, nil
}

func opDup2(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.dup(2)
	return nil, nil
}

func opDup3(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.dup(3)
	return nil, nil
}

func opDup4(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.dup(4)
	return nil, nil
}

func opDup5(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.dup(5)
	return nil, nil
}

func opDup6(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.dup(6)
	return nil, nil
}

func opDup7(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.dup(7)
	return nil, nil
}

func opDup8(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.dup(8)
	return nil, nil
}

func opDup9(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.dup(9)
	return nil, nil
}

func opDup10(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.dup(10)
	return nil, nil
}

func opDup11(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.dup(11)
	return nil, nil
}

func opDup12(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.dup(12)
	return nil, nil
}

func opDup13(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.dup(13)
	return nil, nil
}

func opDup14(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.dup(14)
	return nil, nil
}

func opDup15(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.dup(15)
	return nil, nil
}

func opDup16(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.dup(16)
	return nil, nil
}
