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
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

func newEIP4758TestEVM(t *testing.T, chain *params.ChainConfig, timestamp uint64) (*EVM, *state.StateDB) {
	t.Helper()
	db, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatal(err)
	}
	ctx := diffBlockCtx(true)
	ctx.Time = timestamp
	ctx.Transfer = func(db StateDB, from, to common.Address, value *uint256.Int, rules *params.Rules) {
		db.SubBalance(from, value, tracing.BalanceChangeTransfer)
		db.AddBalance(to, value, tracing.BalanceChangeTransfer)
		if rules.IsAmsterdam && !value.IsZero() && from != to {
			db.AddLog(types.EthTransferLog(from, to, value))
		}
	}
	return NewEVM(ctx, db, chain, Config{}), db
}

func TestEIP4758SendAll(t *testing.T) {
	var (
		chain       = amsterdam8037Config()
		forkTime    = uint64(15_000)
		contract    = common.Address{0: 1}
		beneficiary = common.Address{0: 2}
		caller      = common.Address{0: 3}
		slot        = common.Hash{31: 1}
		value       = common.Hash{31: 2}
	)
	chain.BogotaTime = &forkTime

	for _, tc := range []struct {
		name            string
		timestamp       uint64
		target          common.Address
		static          bool
		wantErr         error
		wantBalance     uint64
		wantBeneficiary uint64
		wantDeleted     bool
	}{
		// Amsterdam still deletes a contract created in the same transaction.
		{
			name:            "before-bogota",
			timestamp:       forkTime - 1,
			target:          beneficiary,
			wantBeneficiary: 18,
			wantDeleted:     true,
		},
		// The stack selects the recipient even when the caller is different.
		{
			name:            "at-bogota",
			timestamp:       forkTime,
			target:          beneficiary,
			wantBeneficiary: 18,
		},
		// A same-transaction contract can send to itself without burning ETH.
		{
			name:            "self",
			timestamp:       forkTime,
			target:          contract,
			wantBalance:     13,
			wantBeneficiary: 5,
		},
		// Static execution rejects the opcode without changing either balance.
		{
			name:            "static",
			timestamp:       forkTime,
			target:          beneficiary,
			static:          true,
			wantErr:         ErrOutOfGas,
			wantBalance:     13,
			wantBeneficiary: 5,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evm, db := newEIP4758TestEVM(t, chain, tc.timestamp)
			db.Prepare(evm.chainRules, caller, evm.Context.Coinbase, &contract, ActivePrecompiles(evm.chainRules), nil)
			db.CreateAccount(contract)
			db.CreateContract(contract)

			code := asm(PUSH20, tc.target.Bytes(), SENDALL, INVALID) // Execution must stop at SENDALL.
			db.SetCode(contract, code, tracing.CodeChangeContractCreation)
			db.SetNonce(contract, 1, tracing.NonceChangeNewContract)
			db.SetState(contract, slot, value)
			db.SetBalance(contract, uint256.NewInt(13), tracing.BalanceChangeUnspecified)
			db.SetBalance(beneficiary, uint256.NewInt(5), tracing.BalanceChangeUnspecified)

			var err error
			if tc.static {
				_, _, err = evm.StaticCall(caller, contract, nil, hugeBudget())
			} else {
				_, _, err = evm.Call(caller, contract, nil, hugeBudget(), new(uint256.Int))
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("execution error = %v, want %v", err, tc.wantErr)
			}
			if tc.static && !strings.Contains(err.Error(), ErrWriteProtection.Error()) {
				t.Fatalf("execution error = %v, want write protection", err)
			}
			db.Finalise(evm.chainRules)

			if got := db.GetBalance(contract); !got.Eq(uint256.NewInt(tc.wantBalance)) {
				t.Errorf("contract balance = %s, want %d", got, tc.wantBalance)
			}
			if got := db.GetBalance(beneficiary); !got.Eq(uint256.NewInt(tc.wantBeneficiary)) {
				t.Errorf("beneficiary balance = %s, want %d", got, tc.wantBeneficiary)
			}
			if tc.wantDeleted {
				if db.Exist(contract) {
					t.Error("contract survived SELFDESTRUCT before Bogota")
				}
				return
			}
			if got := db.GetCode(contract); !bytes.Equal(got, code) {
				t.Errorf("contract code = %x, want %x", got, code)
			}
			if got := db.GetNonce(contract); got != 1 {
				t.Errorf("contract nonce = %d, want 1", got)
			}
			if got := db.GetState(contract, slot); got != value {
				t.Errorf("storage value = %x, want %x", got, value)
			}
		})
	}
}

func TestEIP4758BogotaGas(t *testing.T) {
	const priorRefund = uint64(17)
	var (
		chain       = amsterdam8037Config()
		contract    = common.Address{0: 1}
		beneficiary = common.Address{0: 2}
		caller      = common.Address{0: 3}
		balance     = uint256.NewInt(13)
	)
	chain.BogotaTime = new(uint64)
	evm, db := newEIP4758TestEVM(t, chain, 0)
	db.Prepare(evm.chainRules, caller, evm.Context.Coinbase, &contract, ActivePrecompiles(evm.chainRules), nil)
	db.SetCode(contract, asm(PUSH20, beneficiary.Bytes(), SENDALL), tracing.CodeChangeUnspecified)
	db.SetBalance(contract, balance, tracing.BalanceChangeUnspecified)
	db.AddRefund(priorRefund)

	_, budget, err := evm.Call(caller, contract, nil, hugeBudget(), new(uint256.Int))
	if err != nil {
		t.Fatal(err)
	}
	if want := GasFastestStep + params.SelfdestructGasEIP150 + params.ColdAccountAccessAmsterdam + params.AccountWriteAmsterdam; budget.UsedExecutionGas != want {
		t.Errorf("execution gas = %d, want %d", budget.UsedExecutionGas, want)
	}
	if budget.UsedStateGas != stateGasNewAccount {
		t.Errorf("state gas = %d, want %d", budget.UsedStateGas, stateGasNewAccount)
	}
	if got := db.GetRefund(); got != priorRefund {
		t.Errorf("refund = %d, want %d", got, priorRefund)
	}
	if got, want := db.Logs(), []*types.Log{types.EthTransferLog(contract, beneficiary, balance)}; !reflect.DeepEqual(got, want) {
		t.Errorf("transfer logs = %+v, want %+v", got, want)
	}
}
