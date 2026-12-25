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

package native_test

import (
	"errors"
	"math/big"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"
)

// TestTracerStopRace exercises the concurrent Stop / GetResult path that the
// trace RPC handler uses: a timeout watchdog goroutine calls Stop while the
// main goroutine is still running the trace and will eventually call
// GetResult. Under -race, writes to the interruption reason field must not
// race with reads, for every tracer that implements it.
//
// callTracer, flatCallTracer and erc7562Tracer's GetResult short-circuits on
// an empty callstack ("incorrect number of top-level calls") before loading
// the reason. For those tracers the test pushes a single top-level call frame
// via OnEnter so GetResult reaches the reason.Load() path where the race can
// be observed under -race.
func TestTracerStopRace(t *testing.T) {
	type setup struct {
		name       string
		needsFrame bool // whether GetResult requires a top-level call frame
	}
	cases := []setup{
		{"callTracer", true},
		{"flatCallTracer", true},
		{"4byteTracer", false},
		{"prestateTracer", false},
		{"erc7562Tracer", true},
	}
	for _, s := range cases {
		t.Run(s.name, func(t *testing.T) {
			tr, err := tracers.DefaultDirectory.New(s.name, &tracers.Context{}, nil, params.MainnetChainConfig)
			require.NoError(t, err)

			if s.needsFrame {
				// Push a single top-level call frame so GetResult doesn't
				// short-circuit before reading the interruption reason.
				tr.EmitEnter(0, byte(vm.CALL), common.Address{}, common.Address{}, nil, tracing.Gas{}, big.NewInt(0))
			}

			stopErr := errors.New("execution timeout")
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				tr.Stop(stopErr)
			}()
			go func() {
				defer wg.Done()
				_, _ = tr.GetResult()
			}()
			wg.Wait()
		})
	}
}

// TestErc7562TracerStackUnderflow checks that the erc7562Tracer does not panic
// when an opcode whose operands it inspects fails on a stack underflow. The
// opcode hook also runs for such a failing opcode.
func TestErc7562TracerStackUnderflow(t *testing.T) {
	var (
		contract = common.HexToAddress("0xc0de")
		callee   = common.HexToAddress("0xca11ee")
	)
	// Call the callee, then run one more opcode in the caller.
	caller := []byte{
		byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.PUSH0),
		byte(vm.PUSH3), 0xca, 0x11, 0xee, byte(vm.GAS), byte(vm.CALL), byte(vm.POP),
	}
	for _, code := range [][]byte{
		{byte(vm.SLOAD)},
		{byte(vm.PUSH0), byte(vm.KECCAK256)},
		{byte(vm.EXTCODESIZE)}, // the caller's next opcode also reads the stack of this one
		{byte(vm.PUSH0), byte(vm.CALL)},
	} {
		t.Run(common.Bytes2Hex(code), func(t *testing.T) {
			tracer, err := tracers.DefaultDirectory.New("erc7562Tracer", &tracers.Context{}, nil, params.MergedTestChainConfig)
			require.NoError(t, err)

			statedb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
			statedb.SetCode(contract, caller, tracing.CodeChangeUnspecified)
			statedb.SetCode(callee, code, tracing.CodeChangeUnspecified)
			_, _, err = runtime.Call(contract, nil, &runtime.Config{
				ChainConfig: params.MergedTestChainConfig,
				GasLimit:    100000,
				State:       statedb,
				EVMConfig:   vm.Config{Tracer: tracer.Hooks},
			})
			require.NoError(t, err)

			res, err := tracer.GetResult()
			require.NoError(t, err)
			require.Contains(t, string(res), "stack underflow")
		})
	}
}
