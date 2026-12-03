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

// Tests for the generated interpreter dispatch (interpreter_gen.go): that it behaves
// identically to the table loop, that no stack call survives in the fast path, and
// that Run routes a traced execution away from it. The check that the committed file
// matches the generator output lives with the generator, in core/vm/gen.

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// Differential test comparing the table loop against the generated dispatch.
//
// These tests prove that the generated dispatch (execUntraced) is bit-identical
// to the table-walking loop (execTraced, run here without a tracer via
// EVM.forceTableLoop) for the observable surface of an EVM execution: return
// data, every gas dimension, error/halt, refund counter, emitted logs, and the
// resulting state root. It runs the same program through both interpreters over freshly
// built, identical state across several forks, plus a fuzz target over
// arbitrary bytecode.
//
// execTraced is also the production tracing path, and
// if it drifted from the generated dispatch then traced re-execution would
// disagree with what consensus executed. Hook emission itself is covered by
// the tracer test suites instead.

// diffForks is the set of fork configurations the diff test runs every program
// under. Spanning forks exercises the generated fork gates (e.g. SHL from
// Constantinople, PUSH0 from Shanghai, CLZ from Osaka) in both the active and
// the not-yet-activated states.
var diffForks = func() []struct {
	name   string
	cfg    *params.ChainConfig
	merged bool
} {
	// preConstantinople: Byzantium active, Constantinople and later not.
	preCon := *params.TestChainConfig
	preCon.ConstantinopleBlock = nil
	preCon.PetersburgBlock = nil
	preCon.IstanbulBlock = nil
	preCon.MuirGlacierBlock = nil
	preCon.BerlinBlock = nil
	preCon.LondonBlock = nil
	preCon.ArrowGlacierBlock = nil
	preCon.GrayGlacierBlock = nil

	// amsterdam: Merged plus the Amsterdam (EIP-8037) timestamp, so the diff test
	// exercises the multidimensional gas accounting (regular + state gas). Without
	// this lane a state-gas charging divergence between the two interpreters would
	// go unnoticed.
	ams := *params.MergedTestChainConfig
	amsTime := uint64(0)
	ams.AmsterdamTime = &amsTime

	return []struct {
		name   string
		cfg    *params.ChainConfig
		merged bool
	}{
		{"Frontier", params.NonActivatedConfig, false},
		{"Byzantium", &preCon, false},
		{"London", params.TestChainConfig, false},
		{"Merged", params.MergedTestChainConfig, true},
		{"Amsterdam", &ams, true},
	}
}()

var (
	diffContractAddr = common.HexToAddress("0x000000000000000000000000000000000000c0de")
	diffCalleeAddr   = common.HexToAddress("0x000000000000000000000000000000000000ca11")
	diffCaller       = common.HexToAddress("0x000000000000000000000000000000000000face")
)

// diffCalleeCode is deployed at diffCalleeAddr as a CALL/CREATE target: it
// writes a storage slot, logs, and returns 32 bytes of memory.
//
//	PUSH1 0x2a PUSH1 0x07 SSTORE          // sstore(7, 42)
//	PUSH1 0xbb PUSH1 0x00 MSTORE          // mem[0..32] = 0xbb
//	PUSH1 0x20 PUSH1 0x00 LOG0            // log0(mem[0:32])
//	PUSH1 0x20 PUSH1 0x00 RETURN          // return mem[0:32]
var diffCalleeCode = []byte{
	byte(PUSH1), 0x2a, byte(PUSH1), 0x07, byte(SSTORE),
	byte(PUSH1), 0xbb, byte(PUSH1), 0x00, byte(MSTORE),
	byte(PUSH1), 0x20, byte(PUSH1), 0x00, byte(LOG0),
	byte(PUSH1), 0x20, byte(PUSH1), 0x00, byte(RETURN),
}

// asm is a tiny helper to build bytecode from opcodes/immediates.
func asm(parts ...any) []byte {
	var b []byte
	for _, p := range parts {
		switch v := p.(type) {
		case OpCode:
			b = append(b, byte(v))
		case byte:
			b = append(b, v)
		case int:
			b = append(b, byte(v))
		case []byte:
			b = append(b, v...)
		default:
			panic("asm: bad part")
		}
	}
	return b
}

// diffPrograms is a curated set of bytecode snippets covering the opcodes with
// their own case, the volatile call-through opcodes, fork-gated opcodes, control
// flow, and the principal error paths.
var diffPrograms = []struct {
	name string
	code []byte
	gas  uint64
}{
	{"arith", asm(PUSH1, 0x07, PUSH1, 0x03, ADD, PUSH1, 0x02, MUL, PUSH1, 0x04, SUB, PUSH1, 0x03, DIV, PUSH1, 0x05, MOD, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 100000},
	{"signed-arith", asm(PUSH1, 0x07, PUSH1, 0xfd, SDIV, PUSH1, 0x03, SMOD, PUSH1, 0x02, SIGNEXTEND, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 100000},
	{"addmod-mulmod-exp", asm(PUSH1, 0x07, PUSH1, 0x05, PUSH1, 0x03, ADDMOD, PUSH1, 0x09, PUSH1, 0x04, PUSH1, 0x02, MULMOD, PUSH1, 0x03, PUSH1, 0x02, EXP, ADD, ADD, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 100000},
	{"cmp", asm(PUSH1, 0x07, PUSH1, 0x03, LT, PUSH1, 0x01, GT, PUSH1, 0x01, SLT, PUSH1, 0x01, SGT, PUSH1, 0x01, EQ, ISZERO, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 100000},
	{"bitwise", asm(PUSH1, 0xf0, PUSH1, 0x0f, AND, PUSH1, 0xaa, OR, PUSH1, 0x55, XOR, NOT, PUSH1, 0x01, BYTE, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 100000},
	{"shifts-clz", asm(PUSH1, 0xff, PUSH1, 0x04, SHL, PUSH1, 0x02, SHR, PUSH1, 0x01, SAR, CLZ, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 100000},
	{"dup-swap", asm(PUSH1, 0x01, PUSH1, 0x02, PUSH1, 0x03, DUP3, SWAP2, DUP1, SWAP1, POP, ADD, ADD, ADD, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 100000},
	{"push0-push32", asm(PUSH0, PUSH3, 0x01, 0x02, 0x03, ADD, PUSH5, 0x01, 0x02, 0x03, 0x04, 0x05, ADD, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 100000},
	{"keccak", asm(PUSH1, 0x20, PUSH1, 0x00, KECCAK256, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 100000},
	{"memory", asm(PUSH1, 0xab, PUSH1, 0x00, MSTORE8, PUSH1, 0xcd, PUSH2, 0x00, 0x40, MSTORE, MSIZE, PUSH1, 0x60, MSTORE, PUSH1, 0x80, PUSH1, 0x00, RETURN), 100000},
	// MLOAD and MSTORE skip the dynamic gas when memory already covers them. These
	// land exactly at the end of memory, where the skip is right, and one byte past
	// it, where memory must still grow. Memory gas is charged on the total size, so
	// a later expansion would hide a missed one. MSIZE is read right after instead.
	{"memory-edges", asm(
		PUSH1, 0x01, PUSH1, 0x20, MSTORE, // memory is 64 bytes
		PUSH1, 0x20, MLOAD, // ends at 64
		PUSH1, 0x21, MLOAD, MSIZE, // one byte past, grows to 96
		PUSH1, 0x02, PUSH1, 0x41, MSTORE, MSIZE, // one byte past, grows to 128
		PUSH1, 0x03, PUSH1, 0x60, MSTORE, // ends at 128
		ADD, ADD, ADD, PUSH1, 0x00, MSTORE,
		MSIZE, PUSH1, 0x00, RETURN), 100000},
	// An offset of 2^64 has a low word inside memory but must still fail.
	{"memory-offset-above-64-bits", asm(PUSH1, 0x01, PUSH1, 0x00, MSTORE, PUSH9, 0x01, 0, 0, 0, 0, 0, 0, 0, 0, MLOAD, STOP), 100000},
	{"mcopy", asm(PUSH1, 0xff, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, PUSH1, 0x20, MCOPY, PUSH1, 0x40, PUSH1, 0x00, RETURN), 100000},
	{"storage", asm(PUSH1, 0x63, PUSH1, 0x07, SSTORE, PUSH1, 0x07, SLOAD, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 100000},
	{"transient", asm(PUSH1, 0x63, PUSH1, 0x07, TSTORE, PUSH1, 0x07, TLOAD, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 100000},
	{"loop", asm(PUSH1, 0x00, JUMPDEST, PUSH1, 0x01, ADD, DUP1, PUSH1, 0x05, LT, PUSH1, 0x02, JUMPI, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 100000},
	{"jump", asm(PUSH1, 0x06, JUMP, INVALID, INVALID, JUMPDEST, PUSH1, 0x2a, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 100000},
	{"env", asm(ADDRESS, CALLER, CALLVALUE, ORIGIN, GASPRICE, CODESIZE, GAS, PC, ADD, ADD, ADD, ADD, ADD, ADD, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 100000},
	{"block", asm(NUMBER, TIMESTAMP, COINBASE, GASLIMIT, CHAINID, SELFBALANCE, BASEFEE, DIFFICULTY, ADD, ADD, ADD, ADD, ADD, ADD, ADD, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 100000},
	{"calldata", asm(PUSH1, 0x00, CALLDATALOAD, CALLDATASIZE, PUSH1, 0x00, PUSH1, 0x00, CALLDATACOPY, ADD, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 100000},
	{"codecopy", asm(PUSH1, 0x10, PUSH1, 0x00, PUSH1, 0x00, CODECOPY, PUSH1, 0x10, PUSH1, 0x00, RETURN), 100000},
	{"log", asm(PUSH1, 0x11, PUSH1, 0x00, MSTORE, PUSH1, 0x22, PUSH1, 0x33, PUSH1, 0x20, PUSH1, 0x00, LOG2, STOP), 100000},
	// Fuzz-found regression (the stale-res bug): a res-setting DELEGATECALL
	// followed by a halting op with its own case (JUMPI to an invalid
	// destination). The buggy build returned the DELEGATECALL output instead of nil.
	{"delegatecall-then-invalid-jumpi", asm(
		PUSH1, 0x30, PUSH1, 0x30, PUSH1, 0x30, PUSH1, 0x30,
		PUSH20, diffCalleeAddr.Bytes(),
		PUSH2, 0x30, 0x30, DELEGATECALL,
		PC, PC, JUMPI), 100000},
	{"extaccess", asm(PUSH20, diffCalleeAddr.Bytes(), EXTCODESIZE, PUSH20, diffCalleeAddr.Bytes(), BALANCE, ADD, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 100000},
	{"call", asm(
		PUSH1, 0x20, PUSH1, 0x00, PUSH1, 0x00, PUSH1, 0x00, PUSH1, 0x00,
		PUSH20, diffCalleeAddr.Bytes(), PUSH2, 0xff, 0xff, CALL,
		PUSH1, 0x20, PUSH1, 0x00, RETURN), 200000},
	{"staticcall", asm(
		PUSH1, 0x20, PUSH1, 0x00, PUSH1, 0x00, PUSH1, 0x00,
		PUSH20, diffCalleeAddr.Bytes(), PUSH2, 0xff, 0xff, STATICCALL,
		PUSH1, 0x20, PUSH1, 0x00, RETURN), 200000},
	{"delegatecall", asm(
		PUSH1, 0x20, PUSH1, 0x00, PUSH1, 0x00, PUSH1, 0x00,
		PUSH20, diffCalleeAddr.Bytes(), PUSH2, 0xff, 0xff, DELEGATECALL,
		PUSH1, 0x20, PUSH1, 0x00, RETURN), 200000},
	{"create", asm(
		// store init code that returns empty, then CREATE
		PUSH1, 0x00, PUSH1, 0x00, MSTORE,
		PUSH1, 0x00, PUSH1, 0x00, PUSH1, 0x00, CREATE,
		PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 200000},
	{"revert", asm(PUSH1, 0xaa, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, REVERT), 100000},
	{"selfdestruct", asm(PUSH20, diffCaller.Bytes(), SELFDESTRUCT), 100000},
	{"stop", asm(PUSH1, 0x01, STOP), 100000},
	{"invalid-opcode", asm(PUSH1, 0x01, INVALID), 100000},
	{"undefined-opcode", asm(PUSH1, 0x01, 0x0c), 100000},
	{"stack-underflow", asm(ADD), 100000},
	{"oog", asm(PUSH1, 0x07, PUSH1, 0x03, ADD, PUSH1, 0x00, MSTORE, PUSH1, 0x20, PUSH1, 0x00, RETURN), 7},
	{"invalid-jump", asm(PUSH1, 0x03, JUMP, STOP), 100000},
}

// diffResult captures the observable outcome of running a program.
type diffResult struct {
	ret []byte
	// The whole budget, not just gasLeft. State gas is a separate dimension since
	// EIP-8037, so a divergence that shifts cost between the two would otherwise
	// leave the regular figure untouched and go unseen.
	gas    GasBudget
	errStr string // "" if no error
	refund uint64
	root   common.Hash
	logs   []*types.Log
}

// gasSummary renders a budget for a divergence message, so the failure names which
// dimension moved rather than just showing one number.
func gasSummary(g GasBudget) string {
	return fmt.Sprintf("gas(regular=%d state=%d usedRegular=%d usedState=%d spilled=%d)",
		g.ExecutionGas, g.StateGas, g.UsedExecutionGas, g.UsedStateGas, g.Spilled)
}

func (r diffResult) equal(o diffResult) (string, bool) {
	if !bytes.Equal(r.ret, o.ret) {
		return "return data", false
	}
	if r.gas.ExecutionGas != o.gas.ExecutionGas {
		return "execution gas left", false
	}
	if r.gas.StateGas != o.gas.StateGas {
		return "state gas left", false
	}
	if r.gas.UsedExecutionGas != o.gas.UsedExecutionGas {
		return "execution gas used", false
	}
	if r.gas.UsedStateGas != o.gas.UsedStateGas {
		return "state gas used", false
	}
	if r.gas.Spilled != o.gas.Spilled {
		return "gas spilled", false
	}
	if r.errStr != o.errStr {
		return "error", false
	}
	if r.refund != o.refund {
		return "refund", false
	}
	if r.root != o.root {
		return "state root", false
	}
	if len(r.logs) != len(o.logs) {
		return "log count", false
	}
	for i := range r.logs {
		a, b := r.logs[i], o.logs[i]
		if a.Address != b.Address || !bytes.Equal(a.Data, b.Data) || len(a.Topics) != len(b.Topics) {
			return "log content", false
		}
		for j := range a.Topics {
			if a.Topics[j] != b.Topics[j] {
				return "log topic", false
			}
		}
	}
	return "", true
}

func newDiffState(t testing.TB) *state.StateDB {
	t.Helper()
	statedb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatalf("state.New: %v", err)
	}
	// Main contract: balance + a pre-set storage slot.
	statedb.CreateAccount(diffContractAddr)
	statedb.SetBalance(diffContractAddr, uint256.NewInt(1000), tracing.BalanceChangeUnspecified)
	statedb.SetState(diffContractAddr, common.Hash{31: 0x07}, common.Hash{31: 0x07})
	// Callee target for CALL/STATICCALL/DELEGATECALL.
	statedb.CreateAccount(diffCalleeAddr)
	statedb.SetBalance(diffCalleeAddr, uint256.NewInt(500), tracing.BalanceChangeUnspecified)
	statedb.SetCode(diffCalleeAddr, diffCalleeCode, tracing.CodeChangeUnspecified)
	// Caller EOA with a balance.
	statedb.CreateAccount(diffCaller)
	statedb.SetBalance(diffCaller, uint256.NewInt(1<<62), tracing.BalanceChangeUnspecified)
	statedb.Finalise(params.Rules{IsEIP158: true})
	return statedb
}

func diffBlockCtx(merged bool) BlockContext {
	ctx := BlockContext{
		CanTransfer: func(StateDB, common.Address, *uint256.Int) bool { return true },
		Transfer:    func(StateDB, common.Address, common.Address, *uint256.Int, *params.Rules) {},
		GetHash:     func(uint64) common.Hash { return common.Hash{0xde, 0xad} },
		Coinbase:    common.HexToAddress("0xc01ba5e"),
		BlockNumber: big.NewInt(8),
		Time:        1234,
		Difficulty:  big.NewInt(0x20000),
		GasLimit:    30_000_000,
		BaseFee:     big.NewInt(7),
		BlobBaseFee: big.NewInt(3),
		// Price state gas as mainnet does (see core.NewEVMBlockContext), so the
		// Amsterdam diff lane exercises the EIP-8037 state-gas charging path.
		CostPerStateByte: params.CostPerStateByte,
	}
	if merged {
		h := common.HexToHash("0x0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20")
		ctx.Random = &h
	}
	return ctx
}

// TestExtraEIPs checks that EIPs enabled via Config.ExtraEips take effect even
// when they touch opcodes the generated dispatch gives their own case. PUSH0 (EIP-3855) on
// a pre-Shanghai config is the canary: the runtime table has it enabled but
// the generated fork gate does not, so execution must route through the table loop.
func TestExtraEIPs(t *testing.T) {
	code := asm(PUSH0, STOP)
	statedb := newDiffState(t)
	statedb.SetCode(diffContractAddr, code, tracing.CodeChangeUnspecified)
	statedb.Finalise(params.Rules{IsEIP158: true})

	evm := NewEVM(diffBlockCtx(false), statedb, params.TestChainConfig, Config{ExtraEips: []int{3855}})
	evm.SetTxContext(TxContext{
		Origin:   diffCaller,
		GasPrice: uint256.NewInt(1),
	})
	_, _, err := evm.Call(diffCaller, diffContractAddr, nil, NewGasBudget(100000, 0), new(uint256.Int))
	if err != nil {
		t.Fatalf("PUSH0 enabled via ExtraEips failed: %v", err)
	}
}

// runOne executes code at diffContractAddr with the given interpreter selection
// and returns the observable result.
func runOne(t testing.TB, cfg *params.ChainConfig, merged, useTableLoop bool, code, input []byte, gas uint64) diffResult {
	t.Helper()
	statedb := newDiffState(t)
	statedb.SetCode(diffContractAddr, code, tracing.CodeChangeUnspecified)
	statedb.Finalise(params.Rules{IsEIP158: true})

	evm := NewEVM(diffBlockCtx(merged), statedb, cfg, Config{})
	evm.SetTxContext(TxContext{
		Origin:     diffCaller,
		GasPrice:   uint256.NewInt(1),
		BlobHashes: []common.Hash{{0xb1, 0x0b}},
	})
	evm.forceTableLoop = useTableLoop

	ret, leftOver, err := evm.Call(diffCaller, diffContractAddr, input, NewGasBudget(gas, 0), new(uint256.Int))
	errStr := ""
	if err != nil {
		errStr = err.Error()
	}
	return diffResult{
		ret:    ret,
		gas:    leftOver,
		errStr: errStr,
		refund: statedb.GetRefund(),
		root:   statedb.IntermediateRoot(params.Rules{IsEIP158: true}),
		logs:   statedb.Logs(),
	}
}

func TestInterpreterDiff(t *testing.T) {
	for _, fk := range diffForks {
		for _, prog := range diffPrograms {
			t.Run(fk.name+"/"+prog.name, func(t *testing.T) {
				input := common.FromHex("0xdeadbeef00000000000000000000000000000000000000000000000000000042")
				table := runOne(t, fk.cfg, fk.merged, true, prog.code, input, prog.gas)
				gen := runOne(t, fk.cfg, fk.merged, false, prog.code, input, prog.gas)
				if where, ok := gen.equal(table); !ok {
					t.Fatalf("divergence in %s:\n  table: ret=%x %s err=%q refund=%d root=%x logs=%d\n  gen:   ret=%x %s err=%q refund=%d root=%x logs=%d",
						where,
						table.ret, gasSummary(table.gas), table.errStr, table.refund, table.root, len(table.logs),
						gen.ret, gasSummary(gen.gas), gen.errStr, gen.refund, gen.root, len(gen.logs))
				}
			})
		}
	}
}

// FuzzInterpreterDiff fuzzes arbitrary bytecode + calldata + gas and asserts the
// generated dispatch matches the table-walking loop on every observable axis.
func FuzzInterpreterDiff(f *testing.F) {
	for _, prog := range diffPrograms {
		f.Add(prog.code, []byte{0x01, 0x02, 0x03, 0x04}, uint64(100000))
	}
	// A couple of structurally-interesting seeds.
	f.Add(asm(PUSH1, 0x00, JUMPDEST, PUSH1, 0x01, ADD, DUP1, PUSH1, 0xff, GT, PUSH1, 0x02, JUMPI, STOP), []byte{}, uint64(50000))
	f.Add(bytes.Repeat([]byte{byte(PUSH1), 0x01}, 64), []byte{}, uint64(100000))

	f.Fuzz(func(t *testing.T, code, input []byte, gas uint64) {
		if len(code) > 24576 { // max contract code size, keep cases realistic
			return
		}
		if gas > 5_000_000 {
			gas = 5_000_000 // bound execution time
		}
		for _, fk := range diffForks {
			table := runOne(t, fk.cfg, fk.merged, true, code, input, gas)
			gen := runOne(t, fk.cfg, fk.merged, false, code, input, gas)
			if where, ok := gen.equal(table); !ok {
				t.Fatalf("divergence in %s (fork %s): code=%x input=%x gas=%d\n  table: ret=%x %s err=%q refund=%d root=%x logs=%d\n  gen:   ret=%x %s err=%q refund=%d root=%x logs=%d",
					where, fk.name, code, input, gas,
					table.ret, gasSummary(table.gas), table.errStr, table.refund, table.root, len(table.logs),
					gen.ret, gasSummary(gen.gas), gen.errStr, gen.refund, gen.root, len(gen.logs))
			}
		}
	})
}

// TestInterpreterDiffBounds runs every opcode with its own case in the generated
// dispatch at the edges of its stack bounds and static gas, on every diff fork, and
// checks it against the table loop. The case constants are emitted at generate time,
// so a wrong bound or charge only shows up when execution lands exactly on it. A
// trailing run of POPs drains the stack to underflow, which catches a case that
// steps sp by the wrong delta.
func TestInterpreterDiffBounds(t *testing.T) {
	ops := generatedCaseOps(t)
	for _, fk := range diffForks {
		table := NewEVM(diffBlockCtx(fk.merged), newDiffState(t), fk.cfg, Config{}).table
		for _, op := range ops {
			t.Run(fk.name+"/"+op.String(), func(t *testing.T) {
				operation := table[op]
				withDepth := func(d int) []byte {
					return append(bytes.Repeat([]byte{byte(PUSH1), 0x00}, d), byte(op))
				}
				for _, d := range []int{operation.minStack - 1, operation.minStack, operation.maxStack, operation.maxStack + 1} {
					if d < 0 || d > int(params.StackLimit) {
						continue
					}
					code := withDepth(d)
					checkDiff(t, fk.cfg, fk.merged, code, 1_000_000)
					checkDiff(t, fk.cfg, fk.merged, append(code, bytes.Repeat([]byte{byte(POP)}, int(params.StackLimit)+1)...), 1_000_000)
				}
				// Each PUSH1 costs GasFastestStep, so this straddles the static charge.
				base := GasFastestStep * uint64(operation.minStack)
				for gas := base; gas <= base+operation.constantGas+2; gas++ {
					checkDiff(t, fk.cfg, fk.merged, withDepth(operation.minStack), gas)
				}
			})
		}
	}
}

// checkDiff runs code through both interpreters and fails on any divergence.
func checkDiff(t *testing.T, cfg *params.ChainConfig, merged bool, code []byte, gas uint64) {
	t.Helper()
	table := runOne(t, cfg, merged, true, code, nil, gas)
	gen := runOne(t, cfg, merged, false, code, nil, gas)
	if where, ok := gen.equal(table); !ok {
		t.Fatalf("divergence in %s: code=%x gas=%d\n  table: ret=%x %s err=%q\n  gen:   ret=%x %s err=%q",
			where, code, gas, table.ret, gasSummary(table.gas), table.errStr, gen.ret, gasSummary(gen.gas), gen.errStr)
	}
}

// generatedCaseOps returns every opcode named in a case of the generated dispatch.
func generatedCaseOps(t *testing.T) []OpCode {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "interpreter_gen.go", nil, 0)
	if err != nil {
		t.Fatalf("parsing interpreter_gen.go: %v", err)
	}
	var ops []OpCode
	ast.Inspect(f, func(n ast.Node) bool {
		if clause, ok := n.(*ast.CaseClause); ok {
			for _, expr := range clause.List {
				ops = append(ops, StringToOp(expr.(*ast.Ident).Name))
			}
		}
		return true
	})
	if len(ops) == 0 {
		t.Fatal("no cases found in interpreter_gen.go")
	}
	return ops
}

// TestGeneratedDispatchKeepsOffStackInternals asserts the generated dispatch reaches
// the stack only through its methods. The dispatch keeps its own depth counter in sp,
// and the tempting way to reconcile that with the real stack is to assign size or
// bottom directly, which is how the two get to disagree. sp is a mirror the handlers
// maintain through methods, never a value the loop writes back, so a direct read or
// write of the internals here is the bug this catches.
func TestGeneratedDispatchKeepsOffStackInternals(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "interpreter_gen.go", nil, 0)
	if err != nil {
		t.Fatalf("parsing interpreter_gen.go: %v", err)
	}
	internals := map[string]bool{"data": true, "size": true, "bottom": true, "parent": true, "inner": true}
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || !internals[sel.Sel.Name] || !isStackReceiver(sel.X) {
			return true
		}
		t.Errorf("%s: generated dispatch reads stack.%s directly, expected only method calls",
			fset.Position(sel.Pos()), sel.Sel.Name)
		return true
	})
}

// isStackReceiver reports whether x is the dispatch's stack local or scope.Stack.
func isStackReceiver(x ast.Expr) bool {
	switch r := x.(type) {
	case *ast.Ident:
		return r.Name == "stack"
	case *ast.SelectorExpr:
		return r.Sel.Name == "Stack"
	}
	return false
}

// TestTracerUsesTableLoop pins Run's selector: a configured tracer has to route to
// execTraced, the only loop that emits hooks. If that broke, tracing would silently
// produce nothing while the generated fast path ran. The tracer suites in other
// packages would eventually notice, but this fails where the selector lives.
func TestTracerUsesTableLoop(t *testing.T) {
	statedb := newDiffState(t)
	statedb.SetCode(diffContractAddr, asm(PUSH1, 0x01, PUSH1, 0x02, ADD, STOP), tracing.CodeChangeUnspecified)
	statedb.Finalise(params.Rules{IsEIP158: true})

	var seen []OpCode
	cfg := Config{Tracer: &tracing.Hooks{
		OnOpcode: func(pc uint64, op byte, gas, cost uint64, scope tracing.OpContext, rData []byte, depth int, err error) {
			seen = append(seen, OpCode(op))
		},
	}}
	evm := NewEVM(diffBlockCtx(true), statedb, params.MergedTestChainConfig, cfg)
	evm.SetTxContext(TxContext{Origin: diffCaller, GasPrice: uint256.NewInt(1)})
	if _, _, err := evm.Call(diffCaller, diffContractAddr, nil, NewGasBudget(100000, 0), new(uint256.Int)); err != nil {
		t.Fatalf("traced call failed: %v", err)
	}

	want := []OpCode{PUSH1, PUSH1, ADD, STOP}
	if len(seen) != len(want) {
		t.Fatalf("tracer saw %v, want %v. execUntraced emits no hooks, so Run has to pick execTraced when a tracer is set", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Errorf("hook %d saw %s, want %s", i, seen[i], want[i])
		}
	}
}
