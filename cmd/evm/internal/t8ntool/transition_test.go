// Copyright 2026 The go-ethereum Authors
// This file is part of go-ethereum.
//
// go-ethereum is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// go-ethereum is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with go-ethereum. If not, see <http://www.gnu.org/licenses/>.

package t8ntool

import (
	"encoding/json"
	"testing"

	"github.com/ethereum/go-ethereum/tests"
)

// TestShanghaiNullWithdrawal decodes the smallest Shanghai env whose
// withdrawals field is a one-element array containing null. Such an entry
// decodes as a nil *types.Withdrawal, which used to reach core.ProcessWithdrawals
// and panic. applyShanghaiChecks must reject it instead.
func TestShanghaiNullWithdrawal(t *testing.T) {
	const envJSON = `{"currentCoinbase":"0x0000000000000000000000000000000000000000","currentGasLimit":"0x0","currentNumber":"0x1","currentTimestamp":"0x1","currentRandom":"0x0","currentBaseFee":"0x0","withdrawals":[null]}`

	var env stEnv
	if err := json.Unmarshal([]byte(envJSON), &env); err != nil {
		t.Fatalf("unmarshal env: %v", err)
	}
	if len(env.Withdrawals) != 1 || env.Withdrawals[0] != nil {
		t.Fatalf("decoded withdrawals = %#v, want one nil entry", env.Withdrawals)
	}

	chainConfig, _, err := tests.GetChainConfig("Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	if err := applyShanghaiChecks(&env, chainConfig); err == nil {
		t.Fatal("applyShanghaiChecks accepted a null withdrawal")
	} else {
		t.Logf("rejected as expected: %v", err)
	}
}
