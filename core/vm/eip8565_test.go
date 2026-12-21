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
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

func TestEIP8565VouchBasics(t *testing.T) {
	input := eip8151Input()
	key := crypto.Keccak256Hash(input)
	val := common.Hash{31: 1}
	caller := common.HexToAddress("0xc001")

	for _, mode := range []struct {
		name   string
		tracer *tracing.Hooks
	}{
		{name: "untraced"},
		{name: "traced", tracer: &tracing.Hooks{}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			newEVM := func(active bool) (*state.StateDB, *EVM) {
				db, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
				cfg := amsterdam8037Config()
				if active {
					cfg.BogotaTime = new(uint64)
				}
				evm := NewEVM(diffBlockCtx(true), db, cfg, Config{Tracer: mode.tracer})
				db.Prepare(evm.chainRules, caller, evm.Context.Coinbase, &eip8151Signer, ActivePrecompiles(evm.chainRules), nil)
				return db, evm
			}

			t.Run("inactive before Bogota", func(t *testing.T) {
				db, evm := newEVM(false)
				db.SetCode(eip8151Signer, asm(PUSH1, 1, PUSH32, key[:], VOUCH, STOP), tracing.CodeChangeUnspecified)
				_, _, err := evm.Call(caller, eip8151Signer, nil, NewGasBudget(10_000, 0), new(uint256.Int))
				var invalidOp *ErrInvalidOpCode
				if !errors.As(err, &invalidOp) || invalidOp.opcode != VOUCH {
					t.Fatalf("got err %v, want ErrInvalidOpCode(VOUCH)", err)
				}
			})

			t.Run("gas and stack order", func(t *testing.T) {
				db, evm := newEVM(true)
				// Stack: push value (val), push key (key) -> top is key, second is value.
				db.SetCode(eip8151Signer, asm(PUSH32, val[:], PUSH32, key[:], VOUCH, STOP), tracing.CodeChangeUnspecified)
				// Exact gas: 2 * PUSH32 (3 each) + VOUCH (100) + STOP (0) = 106.
				const exactGas = 3 + 3 + params.VouchGas

				// One gas short halts with OOG and writes nothing.
				_, _, err := evm.Call(caller, eip8151Signer, nil, NewGasBudget(exactGas-1, 0), new(uint256.Int))
				if !errors.Is(err, ErrOutOfGas) {
					t.Fatalf("expected ErrOutOfGas, got %v", err)
				}
				if got := db.GetVouchState(eip8151Signer, key); got != (common.Hash{}) {
					t.Fatalf("vouch state written on OOG: %x", got)
				}

				// Exact gas succeeds and writes val at key (not key at val).
				_, left, err := evm.Call(caller, eip8151Signer, nil, NewGasBudget(exactGas, 0), new(uint256.Int))
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if left.ExecutionGas != 0 || left.UsedExecutionGas != exactGas {
					t.Fatalf("leftover gas = %d, used = %d; want 0 and %d", left.ExecutionGas, left.UsedExecutionGas, exactGas)
				}
				if got := db.GetVouchState(eip8151Signer, key); got != val {
					t.Fatalf("vouch state at key = %x, want %x", got, val)
				}
				if got := db.GetVouchState(eip8151Signer, val); got != (common.Hash{}) {
					t.Fatalf("vouch state at val = %x, want zero (stack order reversed?)", got)
				}
				// TLOAD does not read vouch storage.
				if got := db.GetTransientState(eip8151Signer, key); got != (common.Hash{}) {
					t.Fatalf("transient state polluted by VOUCH: %x", got)
				}
			})

			t.Run("stack underflow", func(t *testing.T) {
				for _, code := range [][]byte{
					asm(VOUCH),
					asm(PUSH1, 1, VOUCH),
				} {
					db, evm := newEVM(true)
					db.SetCode(eip8151Signer, code, tracing.CodeChangeUnspecified)
					_, _, err := evm.Call(caller, eip8151Signer, nil, NewGasBudget(10_000, 0), new(uint256.Int))
					var underflow *ErrStackUnderflow
					if !errors.As(err, &underflow) {
						t.Fatalf("got err %v, want ErrStackUnderflow", err)
					}
				}
			})

			t.Run("static context halts", func(t *testing.T) {
				db, evm := newEVM(true)
				// Even writing zero must halt in static context.
				db.SetCode(eip8151Signer, asm(PUSH0, PUSH32, key[:], VOUCH, STOP), tracing.CodeChangeUnspecified)
				_, _, err := evm.StaticCall(caller, eip8151Signer, nil, NewGasBudget(10_000, 0))
				if !errors.Is(err, ErrWriteProtection) {
					t.Fatalf("got err %v, want ErrWriteProtection", err)
				}
			})

			t.Run("pure context halts", func(t *testing.T) {
				db, evm := newEVM(true)
				db.SetCode(eip8151Signer, asm(PUSH1, 1, PUSH32, key[:], VOUCH, STOP), tracing.CodeChangeUnspecified)
				evm.TxContext.FrameContext = &FrameContext{Frames: []types.Frame{{Mode: types.ModeProof}}}
				_, _, err := evm.StaticCall(caller, eip8151Signer, nil, NewGasBudget(10_000, 0))
				if !errors.Is(err, ErrInvalidInPureContext) {
					t.Fatalf("got err %v, want ErrInvalidInPureContext", err)
				}
			})

			t.Run("clear vouch with zero and no refund", func(t *testing.T) {
				db, evm := newEVM(true)
				// Calldata byte 0 chooses value: non-zero sets, zero clears.
				db.SetCode(eip8151Signer, asm(PUSH0, CALLDATALOAD, PUSH32, key[:], VOUCH, STOP), tracing.CodeChangeUnspecified)

				// Set vouch.
				if _, _, err := evm.Call(caller, eip8151Signer, common.LeftPadBytes([]byte{1}, 32), NewGasBudget(10_000, 0), new(uint256.Int)); err != nil {
					t.Fatal(err)
				}
				checkECRecover(t, evm, input, 3000, 3000, true, nil)

				// Clear vouch with value 0.
				refundBefore := db.GetRefund()
				if _, _, err := evm.Call(caller, eip8151Signer, make([]byte, 32), NewGasBudget(10_000, 0), new(uint256.Int)); err != nil {
					t.Fatal(err)
				}
				if db.GetRefund() != refundBefore {
					t.Fatalf("clearing vouch added refund: %d -> %d", refundBefore, db.GetRefund())
				}
				checkECRecover(t, evm, input, 3000, 3000, false, nil)
			})

			t.Run("revert restores previous vouch", func(t *testing.T) {
				db, evm := newEVM(true)
				// Calldata word 0 = value, word 1 = revert flag.
				db.SetCode(eip8151Signer, asm(
					PUSH0, CALLDATALOAD, PUSH32, key[:], VOUCH,
					PUSH1, 32, CALLDATALOAD, ISZERO, PUSH1, 46, JUMPI,
					PUSH0, PUSH0, REVERT,
					JUMPDEST, STOP,
				), tracing.CodeChangeUnspecified)

				// Vouch in a reverting call -> rolled back.
				revertData := append(common.LeftPadBytes([]byte{1}, 32), common.LeftPadBytes([]byte{1}, 32)...)
				if _, _, err := evm.Call(caller, eip8151Signer, revertData, NewGasBudget(10_000, 0), new(uint256.Int)); !errors.Is(err, ErrExecutionReverted) {
					t.Fatalf("expected revert, got %v", err)
				}
				checkECRecover(t, evm, input, 3000, 3000, false, nil)

				// Vouch in a succeeding call -> persists.
				okData := append(common.LeftPadBytes([]byte{1}, 32), make([]byte, 32)...)
				if _, _, err := evm.Call(caller, eip8151Signer, okData, NewGasBudget(10_000, 0), new(uint256.Int)); err != nil {
					t.Fatal(err)
				}
				checkECRecover(t, evm, input, 3000, 3000, true, nil)

				// Clear vouch in a reverting call -> original vouch restored.
				clearRevertData := append(make([]byte, 32), common.LeftPadBytes([]byte{1}, 32)...)
				if _, _, err := evm.Call(caller, eip8151Signer, clearRevertData, NewGasBudget(10_000, 0), new(uint256.Int)); !errors.Is(err, ErrExecutionReverted) {
					t.Fatalf("expected revert, got %v", err)
				}
				checkECRecover(t, evm, input, 3000, 3000, true, nil)
			})
		})
	}
}

func TestEIP8565VouchContexts(t *testing.T) {
	input := eip8151Input()
	key := crypto.Keccak256Hash(input)
	caller := common.HexToAddress("0xc001")
	helper := common.HexToAddress("0xbeef")

	t.Run("DELEGATECALL and CALLCODE write caller vouch storage", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			op   OpCode
		}{
			{name: "DELEGATECALL", op: DELEGATECALL},
			{name: "CALLCODE", op: CALLCODE},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
				evm := newEIP8151EVM(db, true)
				db.Prepare(evm.chainRules, caller, evm.Context.Coinbase, &eip8151Signer, ActivePrecompiles(evm.chainRules), nil)

				db.SetCode(helper, asm(PUSH1, 1, PUSH32, key[:], VOUCH, STOP), tracing.CodeChangeUnspecified)
				var callCode []byte
				if tc.op == DELEGATECALL {
					callCode = asm(PUSH0, PUSH0, PUSH0, PUSH0, PUSH20, helper[:], GAS, DELEGATECALL, POP, STOP)
				} else {
					callCode = asm(PUSH0, PUSH0, PUSH0, PUSH0, PUSH0, PUSH20, helper[:], GAS, CALLCODE, POP, STOP)
				}
				db.SetCode(eip8151Signer, callCode, tracing.CodeChangeUnspecified)

				if _, _, err := evm.Call(caller, eip8151Signer, nil, NewGasBudget(50_000, 0), new(uint256.Int)); err != nil {
					t.Fatal(err)
				}
				if db.GetVouchState(helper, key) != (common.Hash{}) {
					t.Fatal("helper vouch storage should be empty")
				}
				checkECRecover(t, evm, input, 3000, 3000, true, nil)
			})
		}
	})

	t.Run("EIP-7851 delegated account writes delegating account vouch storage", func(t *testing.T) {
		db, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		evm := newEIP8151EVM(db, true)
		db.Prepare(evm.chainRules, caller, evm.Context.Coinbase, &eip8151Signer, ActivePrecompiles(evm.chainRules), nil)

		db.SetCode(helper, asm(PUSH1, 1, PUSH32, key[:], VOUCH, STOP), tracing.CodeChangeUnspecified)
		db.SetCode(eip8151Signer, types.AddressToEIP7851Delegation(helper), tracing.CodeChangeUnspecified)

		// Without a vouch, EIP-7851 delegation fails EIP-8151 code check.
		checkECRecover(t, evm, input, 3000, 3000, false, nil)

		// Executing through the delegation vouches for eip8151Signer.
		if _, _, err := evm.Call(caller, eip8151Signer, nil, NewGasBudget(50_000, 0), new(uint256.Int)); err != nil {
			t.Fatal(err)
		}
		if db.GetVouchState(helper, key) != (common.Hash{}) {
			t.Fatal("delegate implementation vouch storage should be empty")
		}
		checkECRecover(t, evm, input, 3000, 3000, true, nil)
	})

	t.Run("TSTORE does not vouch", func(t *testing.T) {
		db, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		evm := newEIP8151EVM(db, true)
		db.Prepare(evm.chainRules, caller, evm.Context.Coinbase, &eip8151Signer, ActivePrecompiles(evm.chainRules), nil)

		oldPrefixedSlot := crypto.Keccak256Hash(crypto.Keccak256([]byte("EIP-8151 vouch")), input)
		db.SetCode(eip8151Signer, asm(
			PUSH1, 1, PUSH32, key[:], TSTORE,
			PUSH1, 1, PUSH32, oldPrefixedSlot[:], TSTORE,
			STOP,
		), tracing.CodeChangeUnspecified)
		if _, _, err := evm.Call(caller, eip8151Signer, nil, NewGasBudget(50_000, 0), new(uint256.Int)); err != nil {
			t.Fatal(err)
		}
		checkECRecover(t, evm, input, 3000, 3000, false, nil)
	})

	t.Run("ClearTransientStorage preserves vouch storage and Copy clones it", func(t *testing.T) {
		db, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		evm := newEIP8151EVM(db, true)
		db.Prepare(evm.chainRules, caller, evm.Context.Coinbase, &eip8151Signer, ActivePrecompiles(evm.chainRules), nil)

		db.SetCode(eip8151Signer, asm(
			PUSH1, 1, PUSH32, key[:], TSTORE,
			PUSH1, 1, PUSH32, key[:], VOUCH,
			STOP,
		), tracing.CodeChangeUnspecified)
		if _, _, err := evm.Call(caller, eip8151Signer, nil, NewGasBudget(50_000, 0), new(uint256.Int)); err != nil {
			t.Fatal(err)
		}

		// Copy preserves vouch storage independently.
		copied := db.Copy()
		if copied.GetVouchState(eip8151Signer, key) != (common.Hash{31: 1}) {
			t.Fatal("Copy did not preserve vouch storage")
		}
		copied.SetVouchState(eip8151Signer, key, common.Hash{})
		if db.GetVouchState(eip8151Signer, key) != (common.Hash{31: 1}) {
			t.Fatal("mutating copied vouch storage affected original")
		}

		// ClearTransientStorage (between EIP-8141 frames) clears TSTORE but keeps VOUCH.
		db.ClearTransientStorage()
		if db.GetTransientState(eip8151Signer, key) != (common.Hash{}) {
			t.Fatal("ClearTransientStorage did not clear transient storage")
		}
		checkECRecover(t, evm, input, 3000, 3000, true, nil)

		// Prepare (start of next tx or system call) clears vouch storage.
		db.Prepare(evm.chainRules, caller, evm.Context.Coinbase, &eip8151Signer, ActivePrecompiles(evm.chainRules), nil)
		checkECRecover(t, evm, input, 3000, 3000, false, nil)
	})

	t.Run("VOUCH does not add to access list or BAL", func(t *testing.T) {
		db, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		evm := newEIP8151EVM(db, true)
		db.SetCode(eip8151Signer, asm(PUSH1, 1, PUSH32, key[:], VOUCH, STOP), tracing.CodeChangeUnspecified)
		db.Finalise(evm.chainRules)

		db.Prepare(evm.chainRules, caller, evm.Context.Coinbase, &eip8151Signer, ActivePrecompiles(evm.chainRules), nil)
		if _, _, err := evm.Call(caller, eip8151Signer, nil, NewGasBudget(50_000, 0), new(uint256.Int)); err != nil {
			t.Fatal(err)
		}
		// Neither key nor any storage slot is added to access list or BAL.
		_, slotOk := db.SlotInAccessList(eip8151Signer, key)
		if slotOk {
			t.Fatal("VOUCH added key to access list")
		}
		bal := db.Finalise(evm.chainRules)
		if acc, ok := bal.Accounts[eip8151Signer]; ok {
			if len(acc.StorageReads) != 0 || len(acc.StorageWrites) != 0 {
				t.Fatalf("VOUCH created BAL storage entries: reads=%v writes=%v", acc.StorageReads, acc.StorageWrites)
			}
		}
	})

	t.Run("initcode VOUCH writes to created account", func(t *testing.T) {
		db, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		evm := newEIP8151EVM(db, true)
		db.Prepare(evm.chainRules, caller, evm.Context.Coinbase, nil, ActivePrecompiles(evm.chainRules), nil)

		initcode := asm(PUSH1, 1, PUSH32, key[:], VOUCH, STOP)
		_, created, _, err := evm.Create(caller, initcode, NewGasBudget(100_000, 500_000), new(uint256.Int))
		if err != nil {
			t.Fatal(err)
		}
		if got := db.GetVouchState(created, key); got != (common.Hash{31: 1}) {
			t.Fatalf("created account vouch state = %x, want 1", got)
		}
		if db.GetVouchState(caller, key) != (common.Hash{}) {
			t.Fatal("caller vouch storage should be empty")
		}
	})

	t.Run("short input zero-padded and trailing bytes ignored", func(t *testing.T) {
		db, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		evm := newEIP8151EVM(db, true)
		db.Prepare(evm.chainRules, caller, evm.Context.Coinbase, &eip8151Signer, ActivePrecompiles(evm.chainRules), nil)

		db.SetCode(eip8151Signer, asm(PUSH1, 42, PUSH32, key[:], VOUCH, STOP), tracing.CodeChangeUnspecified)
		if _, _, err := evm.Call(caller, eip8151Signer, nil, NewGasBudget(50_000, 0), new(uint256.Int)); err != nil {
			t.Fatal(err)
		}
		// Exact 128 bytes.
		checkECRecover(t, evm, input, 3000, 3000, true, nil)
		// 127 bytes (trailing zero byte omitted, right-padded).
		checkECRecover(t, evm, input[:127], 3000, 3000, true, nil)
		// 160 bytes (trailing 32 non-zero bytes ignored).
		extra := append(bytes.Clone(input), bytes.Repeat([]byte{0xab}, 32)...)
		checkECRecover(t, evm, extra, 3000, 3000, true, nil)
	})
}
