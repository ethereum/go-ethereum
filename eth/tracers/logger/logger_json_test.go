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

package logger

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/ethereum/go-ethereum/params"
)

// Tests that the JSON logger reports the same refund counter as the struct
// logger on an SSTORE that clears a slot. The refund of a clearing SSTORE is
// credited while its dynamic gas is metered, which happens before the opcode
// hook fires, so a tracer reading StateDB.GetRefund from the hook already sees
// this opcode's refund.
func TestJSONLoggerRefundBeforeOpcode(t *testing.T) {
	var (
		addr = common.HexToAddress("0xc0de")
		// Clear slot 0, which holds a non-zero value, then stop.
		code = []byte{
			byte(vm.PUSH1), 0, byte(vm.PUSH1), 0, byte(vm.SSTORE),
			byte(vm.STOP),
		}
	)
	run := func(t *testing.T, hooks *tracing.Hooks) {
		statedb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		if err != nil {
			t.Fatal(err)
		}
		statedb.SetCode(addr, code, tracing.CodeChangeUnspecified)
		statedb.SetState(addr, common.Hash{}, common.Hash{31: 1})
		statedb.Finalise(params.Rules{})

		if _, _, err := runtime.Call(addr, nil, &runtime.Config{
			State:     statedb,
			GasLimit:  100_000,
			EVMConfig: vm.Config{Tracer: hooks},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// The struct logger takes the refund from the opcode context.
	structLogger := NewStructLogger(nil)
	run(t, structLogger.Hooks())

	var structSSTORE structLogLegacy
	for _, entry := range structLogger.logs {
		var step structLogLegacy
		if err := json.Unmarshal(entry, &step); err != nil {
			t.Fatal(err)
		}
		if step.Op == vm.SSTORE.String() {
			structSSTORE = step
		}
	}
	if structSSTORE.Op != vm.SSTORE.String() {
		t.Fatalf("no SSTORE step in struct logs: %s", structLogger.logs)
	}

	// The JSON logger takes the refund from the opcode context.
	var out bytes.Buffer
	run(t, NewJSONLogger(nil, &out))

	var jsonSSTORE StructLog
	for _, line := range bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n")) {
		var raw json.RawMessage
		if err := json.Unmarshal(line, &raw); err != nil {
			continue
		}
		var step StructLog
		if err := json.Unmarshal(raw, &step); err != nil {
			continue
		}
		if step.Op == vm.SSTORE {
			jsonSSTORE = step
		}
	}
	if jsonSSTORE.Op != vm.SSTORE {
		t.Fatalf("no SSTORE step in json logs: %s", out.String())
	}

	want := uint64(0) // nothing has been refunded before this SSTORE
	if structSSTORE.RefundCounter != want {
		t.Errorf("struct logger refund on SSTORE: have %d, want %d", structSSTORE.RefundCounter, want)
	}
	if jsonSSTORE.RefundCounter != want {
		t.Errorf("json logger refund on SSTORE: have %d, want %d", jsonSSTORE.RefundCounter, want)
	}
	if structSSTORE.RefundCounter != jsonSSTORE.RefundCounter {
		t.Errorf("tracers disagree on the refund of the same SSTORE: struct logger %d, json logger %d",
			structSSTORE.RefundCounter, jsonSSTORE.RefundCounter)
	}
}

// Tests that the markdown logger reports the refund counter from before the
// opcode. A clearing SSTORE is credited during gas metering, before the hook.
func TestMarkdownLoggerRefundBeforeOpcode(t *testing.T) {
	var (
		addr = common.HexToAddress("0xc0de")
		code = []byte{
			byte(vm.PUSH1), 0, byte(vm.PUSH1), 0, byte(vm.SSTORE),
			byte(vm.STOP),
		}
	)
	statedb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatal(err)
	}
	statedb.SetCode(addr, code, tracing.CodeChangeUnspecified)
	statedb.SetState(addr, common.Hash{}, common.Hash{31: 1})
	statedb.Finalise(params.Rules{})

	var out bytes.Buffer
	if _, _, err := runtime.Call(addr, nil, &runtime.Config{
		State:     statedb,
		GasLimit:  100_000,
		EVMConfig: vm.Config{Tracer: NewMarkdownLogger(nil, &out).Hooks()},
	}); err != nil {
		t.Fatal(err)
	}

	refunds := map[string]uint64{}
	for _, line := range strings.Split(out.String(), "\n") {
		fields := strings.Split(line, "|")
		// | pc | op | cost | refund | stack | error |
		if len(fields) < 6 {
			continue
		}
		op := strings.TrimSpace(fields[2])
		if op != "SSTORE" && op != "STOP" {
			continue
		}
		refund, err := strconv.ParseUint(strings.TrimSpace(fields[4]), 10, 64)
		if err != nil {
			t.Fatalf("refund column %q on %s: %v\n%s", fields[4], op, err, out.String())
		}
		refunds[op] = refund
	}
	if _, ok := refunds["SSTORE"]; !ok {
		t.Fatalf("no SSTORE row in markdown log:\n%s", out.String())
	}
	if refunds["SSTORE"] != 0 {
		t.Errorf("markdown logger refund on SSTORE: have %d, want 0", refunds["SSTORE"])
	}
	if refunds["STOP"] != params.SstoreClearsScheduleRefundEIP3529 {
		t.Errorf("markdown logger refund on STOP: have %d, want %d", refunds["STOP"], params.SstoreClearsScheduleRefundEIP3529)
	}
}
