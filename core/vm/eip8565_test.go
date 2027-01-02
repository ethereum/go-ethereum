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
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func TestEIP8565Vouch(t *testing.T) {
	db, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	require.NoError(t, err)

	var (
		caller  = common.Address{1}
		account = common.Address{2}
		key     = common.Hash{31: 1}
		value   = common.Hash{31: 42}
		code    = asm(PUSH1, 42, PUSH1, 1, 0xa5)
	)
	db.SetCode(account, code, tracing.CodeChangeUnspecified)

	// Before Bogota, 0xa5 is undefined.
	_, _, err = newEIP8151EVM(db, false).Call(caller, account, nil, NewGasBudget(1000, 0), common.U2560)
	var invalid *ErrInvalidOpCode
	require.ErrorAs(t, err, &invalid)
	require.Equal(t, VOUCH, invalid.opcode)

	// Two PUSH1s and VOUCH need exactly 3 + 3 + 100 gas.
	evm := newEIP8151EVM(db, true)
	_, _, err = evm.Call(caller, account, nil, NewGasBudget(105, 0), common.U2560)
	require.ErrorIs(t, err, ErrOutOfGas)
	require.Zero(t, db.GetVouchState(account, key))

	_, left, err := evm.Call(caller, account, nil, NewGasBudget(106, 0), common.U2560)
	require.NoError(t, err)
	require.Zero(t, left.ExecutionGas)
	require.Equal(t, value, db.GetVouchState(account, key))

	// Even clearing a vouch is forbidden in a static call.
	clearCode := asm(PUSH0, PUSH1, 1, VOUCH)
	db.SetCode(account, clearCode, tracing.CodeChangeUnspecified)
	_, _, err = evm.StaticCall(caller, account, nil, NewGasBudget(1000, 0))
	require.ErrorIs(t, err, ErrWriteProtection)
	require.Equal(t, value, db.GetVouchState(account, key))

	// Reverting a clear restores the previous vouch.
	db.SetCode(account, asm(clearCode, PUSH0, PUSH0, REVERT), tracing.CodeChangeUnspecified)
	_, _, err = evm.Call(caller, account, nil, NewGasBudget(1000, 0), common.U2560)
	require.ErrorIs(t, err, ErrExecutionReverted)
	require.Equal(t, value, db.GetVouchState(account, key))

	// A successful clear yields no refund.
	db.SetCode(account, clearCode, tracing.CodeChangeUnspecified)
	_, _, err = evm.Call(caller, account, nil, NewGasBudget(1000, 0), common.U2560)
	require.NoError(t, err)
	require.Zero(t, db.GetVouchState(account, key))
	require.Zero(t, db.GetRefund())

	// VOUCH requires two stack items and leaves nothing for a subsequent POP.
	for _, program := range [][]byte{asm(VOUCH), asm(PUSH0, VOUCH), asm(code, POP)} {
		db.SetCode(account, program, tracing.CodeChangeUnspecified)
		_, _, err := evm.Call(caller, account, nil, NewGasBudget(1000, 0), common.U2560)
		var underflow *ErrStackUnderflow
		require.ErrorAs(t, err, &underflow, "program %x", program)
		require.Zero(t, db.GetVouchState(account, key))
	}
}

func TestEIP8565VouchAccesses(t *testing.T) {
	db, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	require.NoError(t, err)

	var (
		evm     = newEIP8151EVM(db, true)
		caller  = common.Address{1}
		account = common.Address{2}
		key     = common.Hash{31: 1}
	)
	db.Prepare(evm.chainRules, caller, evm.Context.Coinbase, nil, nil, nil)

	// TLOAD must return the value written by TSTORE even after VOUCH writes
	// a different value at the same key. Run directly to avoid warming the
	// account via CALL and exercise the traced interpreter too.
	evm.Config.Tracer = &tracing.Hooks{}
	contract := NewContract(caller, account, common.U2560, NewGasBudget(1000, 0), nil)
	contract.SetCallCode(common.Hash{}, asm(
		PUSH1, 7, PUSH1, 1, TSTORE,
		PUSH1, 42, PUSH1, 1, VOUCH,
		PUSH1, 1, TLOAD, PUSH0, MSTORE8, PUSH1, 1, PUSH0, RETURN,
	))
	ret, err := evm.Run(contract, nil, false)
	require.NoError(t, err)
	require.Equal(t, []byte{7}, ret)
	require.Equal(t, common.Hash{31: 42}, db.GetVouchState(account, key))

	// None of these instructions should warm state or add BAL entries.
	addr, slot := db.SlotInAccessList(account, key)
	require.False(t, addr)
	require.False(t, slot)
	require.Empty(t, db.Finalise(evm.chainRules).Accounts)
}

func TestEIP8565VouchContext(t *testing.T) {
	db, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	require.NoError(t, err)

	var (
		evm    = newEIP8151EVM(db, true)
		caller = common.Address{1}
		helper = common.Address{2}
		key    = common.Hash{31: 1}
		value  = common.Hash{31: 42}
		code   = asm(PUSH1, 42, PUSH1, 1, VOUCH)
	)
	db.SetCode(helper, code, tracing.CodeChangeUnspecified)

	// All three paths execute the helper's code in the delegating account.
	for _, tc := range []struct {
		name string
		code []byte
	}{
		{"DELEGATECALL", asm(PUSH0, PUSH0, PUSH0, PUSH0, PUSH20, helper[:], GAS, DELEGATECALL)},
		{"CALLCODE", asm(PUSH0, PUSH0, PUSH0, PUSH0, PUSH0, PUSH20, helper[:], GAS, CALLCODE)},
		{"EIP-7702", types.AddressToEIP7702Delegation(helper)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := common.BytesToAddress([]byte(tc.name))
			db.SetCode(account, tc.code, tracing.CodeChangeUnspecified)
			_, _, err := evm.Call(caller, account, nil, NewGasBudget(50_000, 0), common.U2560)
			require.NoError(t, err)
			require.Equal(t, value, db.GetVouchState(account, key))
			require.Zero(t, db.GetVouchState(helper, key))
		})
	}

	// Initcode vouches for the newly created account.
	_, created, _, err := evm.Create(caller, code, NewGasBudget(100_000, 500_000), common.U2560)
	require.NoError(t, err)
	require.Equal(t, value, db.GetVouchState(created, key))
	require.Zero(t, db.GetVouchState(caller, key))
}
