// Copyright 2019 The go-ethereum Authors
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
	"bytes"
	"fmt"
	"sort"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

var activators = map[int]func(*JumpTable){
	5656: enable5656,
	6780: enable6780,
	3855: enable3855,
	3860: enable3860,
	3529: enable3529,
	3198: enable3198,
	2929: enable2929,
	2200: enable2200,
	1884: enable1884,
	1344: enable1344,
	1153: enable1153,
	4758: enable4758,
	7702: enable7702,
	7939: enable7939,
	8024: enable8024,
	7843: enable7843,
	8037: enable8037And8038,
	8141: enable8141,
	8038: enable8037And8038,
	7851: enable7851,
	8565: enable8565,
}

// EnableEIP enables the given EIP on the config.
// This operation writes in-place, and callers need to ensure that the globally
// defined jump tables are not polluted.
func EnableEIP(eipNum int, jt *JumpTable) error {
	enablerFn, ok := activators[eipNum]
	if !ok {
		return fmt.Errorf("undefined eip %d", eipNum)
	}
	enablerFn(jt)
	return nil
}

func ValidEip(eipNum int) bool {
	_, ok := activators[eipNum]
	return ok
}
func ActivateableEips() []string {
	var nums []string
	for k := range activators {
		nums = append(nums, fmt.Sprintf("%d", k))
	}
	sort.Strings(nums)
	return nums
}

// enable1884 applies EIP-1884 to the given jump table:
// - Increase cost of BALANCE to 700
// - Increase cost of EXTCODEHASH to 700
// - Increase cost of SLOAD to 800
// - Define SELFBALANCE, with cost GasFastStep (5)
func enable1884(jt *JumpTable) {
	// Gas cost changes
	jt[SLOAD].constantGas = params.SloadGasEIP1884
	jt[BALANCE].constantGas = params.BalanceGasEIP1884
	jt[EXTCODEHASH].constantGas = params.ExtcodeHashGasEIP1884

	// New opcode
	jt[SELFBALANCE] = &operation{
		execute:     opSelfBalance,
		constantGas: GasFastStep,
		minStack:    minStack(0, 1),
		maxStack:    maxStack(0, 1),
	}
}

func opSelfBalance(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().Set(evm.StateDB.GetBalance(scope.Contract.Address()))
	return nil, nil
}

// enable1344 applies EIP-1344 (ChainID Opcode)
// - Adds an opcode that returns the current chain’s EIP-155 unique identifier
func enable1344(jt *JumpTable) {
	// New opcode
	jt[CHAINID] = &operation{
		execute:     opChainID,
		constantGas: GasQuickStep,
		minStack:    minStack(0, 1),
		maxStack:    maxStack(0, 1),
	}
}

// opChainID implements CHAINID opcode
func opChainID(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().SetFromBig(evm.chainConfig.ChainID)
	return nil, nil
}

// enable2200 applies EIP-2200 (Rebalance net-metered SSTORE)
func enable2200(jt *JumpTable) {
	jt[SLOAD].constantGas = params.SloadGasEIP2200
	jt[SSTORE].dynamicGas = gasSStoreEIP2200
}

// enable2929 enables "EIP-2929: Gas cost increases for state access opcodes"
// https://eips.ethereum.org/EIPS/eip-2929
func enable2929(jt *JumpTable) {
	jt[SSTORE].dynamicGas = gasSStoreEIP2929

	jt[SLOAD].constantGas = 0
	jt[SLOAD].dynamicGas = gasSLoadEIP2929

	jt[EXTCODECOPY].constantGas = params.WarmStorageReadCostEIP2929
	jt[EXTCODECOPY].dynamicGas = gasExtCodeCopyEIP2929

	jt[EXTCODESIZE].constantGas = params.WarmStorageReadCostEIP2929
	jt[EXTCODESIZE].dynamicGas = gasEip2929AccountCheck

	jt[EXTCODEHASH].constantGas = params.WarmStorageReadCostEIP2929
	jt[EXTCODEHASH].dynamicGas = gasEip2929AccountCheck

	jt[BALANCE].constantGas = params.WarmStorageReadCostEIP2929
	jt[BALANCE].dynamicGas = gasEip2929AccountCheck

	jt[CALL].constantGas = params.WarmStorageReadCostEIP2929
	jt[CALL].dynamicGas = gasCallEIP2929

	jt[CALLCODE].constantGas = params.WarmStorageReadCostEIP2929
	jt[CALLCODE].dynamicGas = gasCallCodeEIP2929

	jt[STATICCALL].constantGas = params.WarmStorageReadCostEIP2929
	jt[STATICCALL].dynamicGas = gasStaticCallEIP2929

	jt[DELEGATECALL].constantGas = params.WarmStorageReadCostEIP2929
	jt[DELEGATECALL].dynamicGas = gasDelegateCallEIP2929

	// This was previously part of the dynamic cost, but we're using it as a constantGas
	// factor here
	jt[SELFDESTRUCT].constantGas = params.SelfdestructGasEIP150
	jt[SELFDESTRUCT].dynamicGas = gasSelfdestructEIP2929
}

// enable3529 enabled "EIP-3529: Reduction in refunds":
// - Removes refunds for selfdestructs
// - Reduces refunds for SSTORE
// - Reduces max refunds to 20% gas
func enable3529(jt *JumpTable) {
	jt[SSTORE].dynamicGas = gasSStoreEIP3529
	jt[SELFDESTRUCT].dynamicGas = gasSelfdestructEIP3529
}

// enable3198 applies EIP-3198 (BASEFEE Opcode)
// - Adds an opcode that returns the current block's base fee.
func enable3198(jt *JumpTable) {
	// New opcode
	jt[BASEFEE] = &operation{
		execute:     opBaseFee,
		constantGas: GasQuickStep,
		minStack:    minStack(0, 1),
		maxStack:    maxStack(0, 1),
	}
}

// enable1153 applies EIP-1153 "Transient Storage"
// - Adds TLOAD that reads from transient storage
// - Adds TSTORE that writes to transient storage
func enable1153(jt *JumpTable) {
	jt[TLOAD] = &operation{
		execute:     opTload,
		constantGas: params.WarmStorageReadCostEIP2929,
		minStack:    minStack(1, 1),
		maxStack:    maxStack(1, 1),
	}

	jt[TSTORE] = &operation{
		execute:     opTstore,
		constantGas: params.WarmStorageReadCostEIP2929,
		minStack:    minStack(2, 0),
		maxStack:    maxStack(2, 0),
	}
}

// opTload implements TLOAD opcode
func opTload(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	loc := scope.Stack.peek()
	hash := common.Hash(loc.Bytes32())
	val := evm.StateDB.GetTransientState(scope.Contract.Address(), hash)
	loc.SetBytes(val.Bytes())
	return nil, nil
}

// opTstore implements TSTORE opcode
func opTstore(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	if evm.readOnly {
		return nil, ErrWriteProtection
	}
	loc, val := scope.Stack.pop2()
	evm.StateDB.SetTransientState(scope.Contract.Address(), loc.Bytes32(), val.Bytes32())
	return nil, nil
}

// opBaseFee implements BASEFEE opcode
func opBaseFee(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().SetFromBig(evm.Context.BaseFee)
	return nil, nil
}

// enable3855 applies EIP-3855 (PUSH0 opcode)
func enable3855(jt *JumpTable) {
	// New opcode
	jt[PUSH0] = &operation{
		execute:     opPush0,
		constantGas: GasQuickStep,
		minStack:    minStack(0, 1),
		maxStack:    maxStack(0, 1),
	}
}

// opPush0 implements the PUSH0 opcode
func opPush0(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().Clear()
	return nil, nil
}

// enable3860 enables "EIP-3860: Limit and meter initcode"
// https://eips.ethereum.org/EIPS/eip-3860
func enable3860(jt *JumpTable) {
	jt[CREATE].dynamicGas = gasCreateEip3860
	jt[CREATE2].dynamicGas = gasCreate2Eip3860
}

// enable5656 enables EIP-5656 (MCOPY opcode)
// https://eips.ethereum.org/EIPS/eip-5656
func enable5656(jt *JumpTable) {
	jt[MCOPY] = &operation{
		execute:     opMcopy,
		constantGas: GasFastestStep,
		dynamicGas:  gasMcopy,
		minStack:    minStack(3, 0),
		maxStack:    maxStack(3, 0),
		memorySize:  memoryMcopy,
	}
}

// opMcopy implements the MCOPY opcode (https://eips.ethereum.org/EIPS/eip-5656)
func opMcopy(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	dst, src, length := scope.Stack.pop3()
	// These values are checked for overflow during memory expansion calculation
	// (the memorySize function on the opcode).
	scope.Memory.Copy(dst.Uint64(), src.Uint64(), length.Uint64())
	return nil, nil
}

// opBlobHash implements the BLOBHASH opcode
func opBlobHash(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	index := scope.Stack.peek()
	if index.LtUint64(uint64(len(evm.TxContext.BlobHashes))) {
		blobHash := evm.TxContext.BlobHashes[index.Uint64()]
		index.SetBytes32(blobHash[:])
	} else {
		index.Clear()
	}
	return nil, nil
}

// opBlobBaseFee implements BLOBBASEFEE opcode
func opBlobBaseFee(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().SetFromBig(evm.Context.BlobBaseFee)
	return nil, nil
}

// opCLZ implements the CLZ opcode (count leading zero bits)
func opCLZ(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	x := scope.Stack.peek()
	x.SetUint64(256 - uint64(x.BitLen()))
	return nil, nil
}

// enable4844 applies EIP-4844 (BLOBHASH opcode)
func enable4844(jt *JumpTable) {
	jt[BLOBHASH] = &operation{
		execute:     opBlobHash,
		constantGas: GasFastestStep,
		minStack:    minStack(1, 1),
		maxStack:    maxStack(1, 1),
	}
}

// enable7939 enables EIP-7939 (CLZ opcode)
func enable7939(jt *JumpTable) {
	jt[CLZ] = &operation{
		execute:     opCLZ,
		constantGas: GasFastStep,
		minStack:    minStack(1, 1),
		maxStack:    maxStack(1, 1),
	}
}

// enable7516 applies EIP-7516 (BLOBBASEFEE opcode)
func enable7516(jt *JumpTable) {
	jt[BLOBBASEFEE] = &operation{
		execute:     opBlobBaseFee,
		constantGas: GasQuickStep,
		minStack:    minStack(0, 1),
		maxStack:    maxStack(0, 1),
	}
}

// enable6780 applies EIP-6780 (deactivate SELFDESTRUCT)
func enable6780(jt *JumpTable) {
	jt[SELFDESTRUCT] = &operation{
		execute:     opSelfdestruct6780,
		dynamicGas:  gasSelfdestructEIP3529,
		constantGas: params.SelfdestructGasEIP150,
		minStack:    minStack(1, 0),
		maxStack:    maxStack(1, 0),
	}
}

// enable8024 applies EIP-8024 (DUPN, SWAPN, EXCHANGE)
func enable8024(jt *JumpTable) {
	jt[DUPN] = &operation{
		execute:     opDupN,
		constantGas: GasFastestStep,
		minStack:    minStack(1, 0),
		maxStack:    maxStack(0, 1),
	}
	jt[SWAPN] = &operation{
		execute:     opSwapN,
		constantGas: GasFastestStep,
		minStack:    minStack(2, 0),
		maxStack:    maxStack(0, 0),
	}
	jt[EXCHANGE] = &operation{
		execute:     opExchange,
		constantGas: GasFastestStep,
		minStack:    minStack(2, 0),
		maxStack:    maxStack(0, 0),
	}
}

// enable7702 the EIP-7702 changes to support delegation designators.
func enable7702(jt *JumpTable) {
	jt[CALL].dynamicGas = gasCallEIP7702
	jt[CALLCODE].dynamicGas = gasCallCodeEIP7702
	jt[STATICCALL].dynamicGas = gasStaticCallEIP7702
	jt[DELEGATECALL].dynamicGas = gasDelegateCallEIP7702
}

// opSlotNum enables the SLOTNUM opcode
func opSlotNum(pc *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	scope.Stack.get().SetUint64(evm.Context.SlotNum)
	return nil, nil
}

// enable7843 enables the SLOTNUM opcode as specified in EIP-7843.
func enable7843(jt *JumpTable) {
	jt[SLOTNUM] = &operation{
		execute:     opSlotNum,
		constantGas: GasQuickStep,
		minStack:    minStack(0, 1),
		maxStack:    maxStack(0, 1),
	}
}

// enable8037And8038 enables EIP-8037 (multidimensional state-gas metering)
// together with EIP-8038 (state-access gas cost update).
func enable8037And8038(jt *JumpTable) {
	jt[CREATE].constantGas = params.CreateAccessAmsterdam
	jt[CREATE].dynamicGas = gasCreateEip8037
	jt[CREATE2].constantGas = params.CreateAccessAmsterdam
	jt[CREATE2].dynamicGas = gasCreate2Eip8037

	// Storage-access opcodes
	jt[SLOAD].dynamicGas = gasSLoad8038
	jt[SSTORE].dynamicGas = gasSStore8037And8038

	// Account-access opcodes
	jt[BALANCE].dynamicGas = gasEip8038AccountCheck
	jt[EXTCODEHASH].dynamicGas = gasEip8038AccountCheck
	jt[EXTCODESIZE].dynamicGas = gasExtCodeSize8038
	jt[EXTCODECOPY].dynamicGas = gasExtCodeCopy8038

	// Call family
	jt[CALL].dynamicGas = gasCall8038
	jt[CALLCODE].dynamicGas = gasCallCode8038
	jt[STATICCALL].dynamicGas = gasStaticCall8038
	jt[DELEGATECALL].dynamicGas = gasDelegateCall8038

	// SELFDESTRUCT
	jt[SELFDESTRUCT].dynamicGas = gasSelfdestruct8037And8038
}

// enable4758 applies EIP-4758: SENDALL replaces SELFDESTRUCT, keeping its
// EIP-8037/8038 pricing.
func enable4758(jt *JumpTable) {
	jt[SELFDESTRUCT] = &operation{
		execute:     opSendall,
		constantGas: params.SelfdestructGasEIP150,
		dynamicGas:  gasSelfdestruct8037And8038,
		minStack:    minStack(1, 0),
		maxStack:    maxStack(1, 0),
	}
}

// checkSelfDelegate returns the current account's stored code if it may
// schedule a delegation to target.
func checkSelfDelegate(evm *EVM, addr, target common.Address) ([]byte, error) {
	// Executed in a static context => exceptional halt
	if evm.readOnly {
		return nil, ErrWriteProtection
	}
	var code []byte
	if !evm.isCreating(addr) {
		// Code is not a 23-byte delegation indicator starting with 0xef0100 or 0xef0101,
		// exceptional halt.
		//
		// Let code be the raw account code stored in state for authority, not the code
		// obtained by following the delegation indicator for the current frame.
		code = evm.StateDB.GetCode(addr)
		if _, ok := types.ParseDelegation(code); !ok {
			return nil, ErrSelfDelegateNoDelegation
		}
	}
	// delegate_address == address(0) => exceptional halt
	if target == (common.Address{}) {
		return nil, ErrSelfDelegateZeroTarget
	}
	return code, nil
}

func gasSetSelfDelegate(evm *EVM, contract *Contract, stack *Stack, _ *Memory, _ uint64) (GasCosts, error) {
	var (
		addr   = contract.Address()
		target = common.Address(stack.peek().Bytes20())
	)
	// When the account is being created, SETSELFDELEGATE charges only the
	// access gas; code deposit gas is charged when creation completes.
	if evm.isCreating(addr) {
		return GasCosts{}, nil
	}
	code, err := checkSelfDelegate(evm, addr, target)
	if err != nil {
		return GasCosts{}, nil
	}
	// If indicator differs from the pending delegation indicator of authority,
	// or from code if none is pending, charge SETSELFDELEGATE_WRITE_GAS.
	if pending := evm.StateDB.GetPendingDelegation(addr); pending != (common.Address{}) {
		if pending == target {
			return GasCosts{}, nil
		}
	} else if bytes.Equal(code, types.AddressToEIP7851Delegation(target)) {
		return GasCosts{}, nil
	}
	return GasCosts{ExecutionGas: params.SetSelfDelegateWriteGas}, nil
}

// opSetSelfDelegate schedules an EIP-7851 delegation and exits the frame
// successfully with empty return data. The write is deferred to the end of
// the top-level frame.
func opSetSelfDelegate(_ *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	addr := scope.Contract.Address()
	target := common.Address(scope.Stack.peek().Bytes20())
	if _, err := checkSelfDelegate(evm, addr, target); err != nil {
		return nil, err
	}
	scope.Stack.pop()
	evm.StateDB.SetPendingDelegation(addr, target)
	return nil, errStopToken
}

// enable7851 enables the SETSELFDELEGATE opcode as specified in EIP-7851.
func enable7851(jt *JumpTable) {
	jt[SETSELFDELEGATE] = &operation{
		execute:     opSetSelfDelegate,
		constantGas: params.WarmAccountAccessAmsterdam,
		dynamicGas:  gasSetSelfDelegate,
		minStack:    minStack(1, 0),
		maxStack:    maxStack(1, 0),
	}
}

// opVouch implements the VOUCH opcode (EIP-8565).
func opVouch(_ *uint64, evm *EVM, scope *ScopeContext) ([]byte, error) {
	if evm.readOnly {
		return nil, ErrWriteProtection
	}
	key, val := scope.Stack.pop2()
	evm.StateDB.SetVouchState(scope.Contract.Address(), key.Bytes32(), val.Bytes32())
	return nil, nil
}

// enable8565 enables the VOUCH opcode as specified in EIP-8565.
func enable8565(jt *JumpTable) {
	jt[VOUCH] = &operation{
		execute:     opVouch,
		constantGas: params.VouchGas,
		minStack:    minStack(2, 0),
		maxStack:    maxStack(2, 0),
	}
}

// enable8141 enables the EIP-8141 frame transaction instructions.
func enable8141(jt *JumpTable) {
	jt[APPROVE] = &operation{
		execute:     opApprove,
		constantGas: 0,
		dynamicGas:  gasReturn,
		minStack:    minStack(3, 0),
		maxStack:    maxStack(3, 0),
		memorySize:  memoryReturn,
	}
	jt[TXPARAM] = &operation{
		execute:     opTxParam,
		constantGas: GasQuickStep,
		minStack:    minStack(1, 1),
		maxStack:    maxStack(1, 1),
	}
	jt[FRAMEDATALOAD] = &operation{
		execute:     opFrameDataLoad,
		constantGas: GasFastestStep,
		minStack:    minStack(2, 1),
		maxStack:    maxStack(2, 1),
	}
	jt[FRAMEDATACOPY] = &operation{
		execute:     opFrameDataCopy,
		constantGas: GasFastestStep,
		dynamicGas:  gasCallDataCopy,
		minStack:    minStack(4, 0),
		maxStack:    maxStack(4, 0),
		memorySize:  memoryCallDataCopy,
	}
	jt[FRAMEPARAM] = &operation{
		execute:     opFrameParam,
		constantGas: GasQuickStep,
		minStack:    minStack(2, 1),
		maxStack:    maxStack(2, 1),
	}
	jt[HASCLAIM] = &operation{
		execute:     opHasClaim,
		constantGas: GasFastestStep,
		dynamicGas:  gasHasClaim,
		minStack:    minStack(3, 1),
		maxStack:    maxStack(3, 1),
		memorySize:  memoryHasClaim,
	}
}
