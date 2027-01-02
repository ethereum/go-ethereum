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
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
)

var eip8151Signer = common.HexToAddress("0x7e5f4552091a69125d5dfcb7b8c2659029395bdf")

// The signature of digest 0x254 with private key 1 ends in a zero byte,
// allowing its final byte to be supplied by ecRecover's implicit padding.
func eip8151Input() []byte {
	return common.FromHex("0000000000000000000000000000000000000000000000000000000000000254" +
		"000000000000000000000000000000000000000000000000000000000000001c" +
		"f5283bbe794691fe8281c175dfcbc65b3b94afe6085ef98d6ed0318eee231403" +
		"2adbb7427bf8ad6dc4d0f8dae97d487f571f21c70b4e241e6723a65f7d697400")
}

func newEIP8151EVM(db StateDB, active bool) *EVM {
	cfg := amsterdam8037Config()
	if active {
		cfg.Bogota2Time = new(uint64)
	}
	return NewEVM(diffBlockCtx(true), db, cfg, Config{})
}

func checkECRecover(t *testing.T, evm *EVM, input []byte, gas, wantUsed uint64, wantSigner bool, wantErr error) {
	t.Helper()

	result, budget, err := evm.StaticCall(common.Address{}, common.BytesToAddress([]byte{1}), input, NewGasBudget(gas, 0))
	var want []byte
	if wantSigner {
		want = common.LeftPadBytes(eip8151Signer.Bytes(), 32)
	}
	if err != wantErr || !bytes.Equal(result, want) || budget.UsedExecutionGas != wantUsed {
		t.Fatalf("got output %x, gas used %d, error %v; want output %x, gas used %d, error %v", result, budget.UsedExecutionGas, err, want, wantUsed, wantErr)
	}
}

func TestEIP8151RawCode(t *testing.T) {
	target := common.HexToAddress("0x42")
	delegation := types.AddressToEIP7702Delegation(target)

	for _, tc := range []struct {
		name      string
		code      []byte
		permitted bool
	}{
		{"absent", nil, true},
		{"empty", []byte{}, true},
		{"contract", []byte{byte(STOP)}, false},
		{"delegation", delegation, true},
		{"zero-delegate", types.AddressToEIP7702Delegation(common.Address{}), true},
		{"short-delegation", delegation[:22], false},
		{"long-delegation", append(bytes.Clone(delegation), 0), false},
		{"disabled-delegation", append([]byte{0xef, 0x01, 0x01}, target[:]...), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
			db.SetCode(target, []byte{byte(STOP)}, tracing.CodeChangeUnspecified)
			if tc.code != nil {
				db.SetCode(eip8151Signer, tc.code, tracing.CodeChangeUnspecified)
			}
			evm := newEIP8151EVM(db, true)

			// The first call warms the signer, so the second costs 3000 gas.
			checkECRecover(t, evm, eip8151Input(), 5900, 5900, tc.permitted, nil)
			checkECRecover(t, evm, eip8151Input(), 3000, 3000, tc.permitted, nil)
			if db.AddressInAccessList(target) {
				t.Fatal("delegation target was warmed")
			}
		})
	}
}

func TestEIP8151Gas(t *testing.T) {
	db, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	db.SetCode(eip8151Signer, []byte{byte(STOP)}, tracing.CodeChangeUnspecified)
	input := eip8151Input()

	// Before activation, recovery costs 3000 gas regardless of the signer's code.
	checkECRecover(t, newEIP8151EVM(db, false), input, 3000, 3000, true, nil)

	// The base fee must be paid even when the input is empty.
	evm := newEIP8151EVM(db, true)
	checkECRecover(t, evm, nil, 2799, 2799, false, ErrOutOfGas)
	checkECRecover(t, evm, nil, 2800, 2800, false, nil)

	// A valid signature needs 5900 gas for a cold signer.
	checkECRecover(t, evm, input, 3000, 3000, false, ErrOutOfGas)
	checkECRecover(t, evm, input, 5899, 5899, false, ErrOutOfGas)
	if db.AddressInAccessList(eip8151Signer) {
		t.Fatal("unpaid code check warmed the signer")
	}

	// A warm code check needs 3000 gas, even if the signer is rejected.
	db.AddAddressToAccessList(eip8151Signer)
	checkECRecover(t, evm, input, 2999, 2999, false, ErrOutOfGas)
	checkECRecover(t, evm, input, 3000, 3000, false, nil)
}

func TestEIP8151InvalidSignatureGas(t *testing.T) {
	db, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	evm := newEIP8151EVM(db, true)

	for _, tc := range []struct {
		name   string
		offset int
		word   [32]byte
	}{
		// A nonzero high byte makes v malformed.
		{name: "malformed v", offset: 32, word: [32]byte{0: 1, 31: 28}},

		// Zero r and zero s are outside the range for signature scalars.
		{name: "zero r", offset: 64},
		{name: "zero s", offset: 96},

		// An in-range r of 5 does not correspond to a secp256k1 point.
		{name: "recovery failure", offset: 64, word: [32]byte{31: 5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := eip8151Input()
			copy(input[tc.offset:], tc.word[:])
			checkECRecover(t, evm, input, 5900, 2800, false, nil)
		})
	}
}

func TestEIP8151Vouch(t *testing.T) {
	db, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	evm := newEIP8151EVM(db, true)

	precompile := common.Address{19: 1}
	db.Prepare(evm.chainRules, common.Address{}, evm.Context.Coinbase, &precompile, ActivePrecompiles(evm.chainRules), nil)
	input := eip8151Input()

	// The high-s form is a different signature over the same digest by the same signer.
	otherSig := bytes.Clone(input)
	otherSig[63] = 27
	copy(otherSig[96:], common.FromHex("d52448bd840752923b2f07251682b77f638fbb1fa3fa7c1d58aeb82d52cccd41"))

	// The cold signer has empty code, so recovery succeeds for 5900 gas.
	checkECRecover(t, evm, input, 5900, 5900, true, nil)

	// The alternate signature succeeds because the signer still has empty code
	// and needs no vouch. The signer is now warm, so the call costs 3000 gas.
	checkECRecover(t, evm, otherSig, 3000, 3000, true, nil)

	// Neither the old EIP-8151 transient slot nor TSTORE at the new key can vouch.
	var (
		key     = crypto.Keccak256Hash(input)
		oldSlot = crypto.Keccak256Hash(crypto.Keccak256([]byte("EIP-8151 vouch")), input)
	)
	db.SetCode(eip8151Signer, asm(PUSH1, 2, PUSH32, key[:], VOUCH, STOP), tracing.CodeChangeUnspecified)
	db.SetTransientState(eip8151Signer, oldSlot, common.Hash{1})
	db.SetTransientState(eip8151Signer, key, common.Hash{1})
	checkECRecover(t, evm, input, 3000, 3000, false, nil)

	// A vouch from the caller cannot authorize the signer.
	db.SetVouchState(common.Address{}, key, common.Hash{1})
	checkECRecover(t, evm, input, 3000, 3000, false, nil)

	// The signer executes VOUCH for this exact signature with a non-zero value.
	if _, _, err := evm.Call(common.Address{}, eip8151Signer, nil, NewGasBudget(1000, 0), new(uint256.Int)); err != nil {
		t.Fatal(err)
	}
	checkECRecover(t, evm, input, 3000, 3000, true, nil)

	// Right padding restores the omitted zero byte and preserves the vouch.
	checkECRecover(t, evm, input[:127], 3000, 3000, true, nil)

	// The appended byte is ignored, so the signature still matches the vouch.
	checkECRecover(t, evm, append(bytes.Clone(input), 0xff), 3000, 3000, true, nil)

	// The other signature uses a different key and returns empty output.
	checkECRecover(t, evm, otherSig, 3000, 3000, false, nil)

	// The next transaction starts cold and the previous vouch has expired.
	db.Finalise(evm.chainRules)
	db.Prepare(evm.chainRules, common.Address{}, evm.Context.Coinbase, &precompile, ActivePrecompiles(evm.chainRules), nil)
	checkECRecover(t, evm, input, 5900, 5900, false, nil)
}

func TestEIP8565DelegatedSigner(t *testing.T) {
	db, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatal(err)
	}
	var (
		evm      = newEIP8151EVM(db, true)
		delegate = common.BytesToAddress([]byte("delegate"))
		input    = eip8151Input()
		key      = crypto.Keccak256Hash(input)
	)
	// The delegate uses the calldata length as the vouch value. Empty calldata clears it.
	db.SetCode(eip8151Signer, types.AddressToEIP7851Delegation(delegate), tracing.CodeChangeUnspecified)
	db.SetCode(delegate, asm(CALLDATASIZE, PUSH32, key[:], VOUCH, STOP), tracing.CodeChangeUnspecified)
	db.Finalise(evm.chainRules)
	db.Prepare(evm.chainRules, common.Address{}, evm.Context.Coinbase, &eip8151Signer, ActivePrecompiles(evm.chainRules), nil)

	// EIP-7851 disables recovery until the signer vouches through its delegate.
	checkECRecover(t, evm, input, 3000, 3000, false, nil)
	if _, _, err := evm.Call(common.Address{}, eip8151Signer, []byte{1}, NewGasBudget(1000, 0), common.U2560); err != nil {
		t.Fatal(err)
	}
	checkECRecover(t, evm, input, 3000, 3000, true, nil)

	// Clearing the vouch immediately restores the code restriction.
	if _, _, err := evm.Call(common.Address{}, eip8151Signer, nil, NewGasBudget(1000, 0), common.U2560); err != nil {
		t.Fatal(err)
	}
	checkECRecover(t, evm, input, 3000, 3000, false, nil)

	// The vouch and its lookup neither warm a storage key nor add one to the BAL.
	if _, warm := db.SlotInAccessList(eip8151Signer, key); warm {
		t.Fatal("vouch key was warmed")
	}
	got := db.Finalise(evm.chainRules)
	for addr, account := range got.Accounts {
		if len(account.StorageReads) != 0 || len(account.StorageWrites) != 0 {
			t.Fatalf("unexpected storage access for %v: %s", addr, got.PrettyPrint())
		}
	}
}

func TestEIP8151BlockAccessList(t *testing.T) {
	var (
		wrapper    = common.BytesToAddress([]byte("wrapper"))
		delegate   = common.BytesToAddress([]byte("delegate"))
		precompile = common.Address{19: 1}
		input      = eip8151Input()
		contract   = asm(STOP)
	)
	for _, tc := range []struct {
		name       string
		input      []byte
		code       []byte
		gas        uint16
		prewarmed  bool
		exit       OpCode
		wantStatus byte
		wantRead   bool
	}{
		// A missing signer has empty code. The paid lookup still records a BAL read.
		{name: "absent", input: input, gas: 5900, exit: RETURN, wantStatus: 1, wantRead: true},

		// A valid delegation permits recovery. The delegation target stays out of the BAL.
		{name: "delegation", input: input, code: types.AddressToEIP7702Delegation(delegate), gas: 5900, exit: RETURN, wantStatus: 1, wantRead: true},

		// Unvouched contract code yields empty output with success and a paid BAL read.
		{name: "rejected", input: input, code: contract, gas: 5900, exit: RETURN, wantStatus: 1, wantRead: true},

		// An invalid signature returns empty output with success and skips the signer read.
		{name: "invalid signature", gas: 2800, exit: RETURN, wantStatus: 1},

		// A fixed 3000 gas STATICCALL can pay for the lookup only when the signer is warm.
		{name: "fixed gas cold", input: input, gas: 3000, exit: RETURN},
		{name: "fixed gas warm", input: input, gas: 3000, prewarmed: true, exit: RETURN, wantStatus: 1, wantRead: true},

		// One gas short of the cold fee causes OOG before the signer is read or warmed.
		{name: "unpaid cold read", input: input, gas: 5899, exit: RETURN},

		// One gas short of the warm fee also halts before the read. The signer stays prewarmed.
		{name: "unpaid warm read", input: input, gas: 2999, prewarmed: true, exit: RETURN},

		// The wrapper revert keeps the BAL read and makes the signer cold again.
		{name: "revert cold read", input: input, gas: 5900, exit: REVERT, wantStatus: 1, wantRead: true},

		// The wrapper revert preserves the paid read and the warmth that existed on entry.
		{name: "revert warm read", input: input, gas: 3000, prewarmed: true, exit: REVERT, wantStatus: 1, wantRead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
			if err != nil {
				t.Fatal(err)
			}
			evm := newEIP8151EVM(db, true)

			// Forward calldata to ecRecover, then return or revert with its success flag.
			code := asm(CALLDATASIZE, PUSH0, PUSH0, CALLDATACOPY,
				PUSH0, PUSH0, CALLDATASIZE, PUSH0, PUSH1, 1, PUSH2, byte(tc.gas>>8), byte(tc.gas), STATICCALL,
				PUSH0, MSTORE8, PUSH1, 1, PUSH0, tc.exit)
			db.SetCode(wrapper, code, tracing.CodeChangeUnspecified)
			if tc.code != nil {
				db.SetCode(eip8151Signer, tc.code, tracing.CodeChangeUnspecified)
			}
			db.Finalise(evm.chainRules)

			var prewarmed types.AccessList
			if tc.prewarmed {
				prewarmed = types.AccessList{{Address: eip8151Signer}}
			}
			db.Prepare(evm.chainRules, common.Address{}, evm.Context.Coinbase, &wrapper, ActivePrecompiles(evm.chainRules), prewarmed)

			ret, _, err := evm.StaticCall(common.Address{}, wrapper, tc.input, NewGasBudget(50_000, 0))
			var wantErr error
			if tc.exit == REVERT {
				wantErr = ErrExecutionReverted
			}
			if err != wantErr || !bytes.Equal(ret, []byte{tc.wantStatus}) {
				t.Fatalf("wrapper returned (%x, %v), want (%02x, %v)", ret, err, tc.wantStatus, wantErr)
			}
			wantWarm := tc.prewarmed || (tc.wantRead && tc.exit == RETURN)
			if warm := db.AddressInAccessList(eip8151Signer); warm != wantWarm {
				t.Errorf("signer warm = %t, want %t", warm, wantWarm)
			}
			if db.AddressInAccessList(delegate) {
				t.Error("delegation target was warmed")
			}
			want := bal.NewConstructionBlockAccessList()
			want.AccountRead(wrapper)
			want.AccountRead(precompile)
			if tc.wantRead {
				want.AccountRead(eip8151Signer)
			}
			got := db.Finalise(evm.chainRules)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("block access list:\n%s\nwant:\n%s", got.PrettyPrint(), want.PrettyPrint())
			}
		})
	}
}
