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

// Transaction- and block-level tests for EIP-7851 (SETSELFDELEGATE).

package core

import (
	"bytes"
	"errors"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// bogotaConfig returns the Amsterdam test config with Bogota active from genesis.
func bogotaConfig() *params.ChainConfig {
	cfg := balChainConfig()
	cfg.BogotaTime = new(uint64)
	return cfg
}

// apply7851 applies tx on a Bogota EVM with fees disabled. Tracing hooks see the
// state through the hooked StateDB, like block processing does.
func apply7851(t *testing.T, sdb *state.StateDB, tx *types.Transaction, hooks *tracing.Hooks) (*ExecutionResult, error) {
	t.Helper()
	cfg := bogotaConfig()

	ctx := vm.BlockContext{
		CanTransfer:      CanTransfer,
		Transfer:         Transfer,
		GetHash:          func(uint64) common.Hash { return common.Hash{} },
		BlockNumber:      big.NewInt(0),
		Random:           &common.Hash{},
		Difficulty:       big.NewInt(0),
		BaseFee:          big.NewInt(0),
		BlobBaseFee:      big.NewInt(0),
		GasLimit:         60_000_000,
		CostPerStateByte: params.CostPerStateByte,
	}
	var db vm.StateDB = sdb
	if hooks != nil {
		db = state.NewHookedState(sdb, hooks)
	}
	evm := vm.NewEVM(ctx, db, cfg, vm.Config{NoBaseFee: true, Tracer: hooks})
	msg, err := TransactionToMessage(tx, types.LatestSigner(cfg), ctx.BaseFee)
	if err != nil {
		t.Fatalf("to message: %v", err)
	}
	evm.SetTxContext(NewEVMTxContext(msg))
	return ApplyMessage(evm, msg, NewGasPool(ctx.GasLimit))
}

// pad7851 left-pads an address to a 32 byte word.
func pad7851(addr common.Address) []byte {
	return common.LeftPadBytes(addr.Bytes(), 32)
}

// TestEIP7851DisabledKey checks that an account holding an EIP-7851 delegation
// can't use its ECDSA key, either to send a transaction or to sign an EIP-7702
// authorization.
func TestEIP7851DisabledKey(t *testing.T) {
	disabled := types.AddressToEIP7851Delegation(common.HexToAddress("0xc0de"))

	sdb := mkState(types.GenesisAlloc{senderAddr: {Balance: big.NewInt(1e18), Code: disabled}})
	_, err := apply7851(t, sdb, callTx(0, common.HexToAddress("0xbeef"), 0, 100_000, nil), nil)
	if !errors.Is(err, ErrSenderNoEOA) {
		t.Errorf("transaction from a disabled key: error %v, want %v", err, ErrSenderNoEOA)
	}

	auth, authority := signAuth(t, authKeyA, delegate8037, 0)
	sdb = mkState(senderAlloc(types.GenesisAlloc{authority: {Code: disabled}}))
	if _, err := apply7851(t, sdb, setCodeTxGas(0, authority, 0, 500_000, []types.SetCodeAuthorization{auth}), nil); err != nil {
		t.Fatalf("authorization from a disabled key: %v", err)
	}
	if code := sdb.GetCode(authority); !bytes.Equal(code, disabled) {
		t.Errorf("authorization from a disabled key: authority code %x, want %x", code, disabled)
	}
}

func TestEIP7851DelegationFork(t *testing.T) {
	const (
		forkTime = 15
		gasLimit = 100_000
	)
	var (
		account = common.HexToAddress("0x1001")
		target  = common.HexToAddress("0xc0de")
	)
	for _, tc := range []struct {
		name      string
		timestamp uint64
		code      []byte
		delegated bool
	}{
		{"EIP-7851 before Bogota", forkTime - 1, types.AddressToEIP7851Delegation(target), false},
		{"EIP-7851 at Bogota", forkTime, types.AddressToEIP7851Delegation(target), true},
		{"EIP-7702 before Bogota", forkTime - 1, types.AddressToEIP7702Delegation(target), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newBALTestEnv(types.GenesisAlloc{
				account: {Code: tc.code},
				target:  {Code: []byte{byte(vm.STOP)}},
			})
			env.cfg.BogotaTime = new(uint64)
			*env.cfg.BogotaTime = forkTime

			accessList, receipts := env.run(t, func(g *BlockGen) {
				g.OffsetTime(int64(tc.timestamp) - int64(g.Timestamp()))
				g.AddTx(env.tx(0, &account, common.Big0, gasLimit, 0, nil))
			})
			// The raw 0xef byte halts exceptionally. A delegation executes STOP
			// after paying for both the recipient and cold target accesses.
			wantStatus, wantGas := types.ReceiptStatusFailed, uint64(gasLimit)
			if tc.delegated {
				wantStatus = types.ReceiptStatusSuccessful
				wantGas = params.TxBaseCost2780 + 2*params.ColdAccountAccessAmsterdam
			}
			if got := receipts[0]; got.Status != wantStatus || got.GasUsed != wantGas {
				t.Errorf("receipt status %d and gas used %d, want %d and %d", got.Status, got.GasUsed, wantStatus, wantGas)
			}
			if got := findAccount(accessList, target) != nil; got != tc.delegated {
				t.Errorf("delegation target present in BAL = %t, want %t", got, tc.delegated)
			}
		})
	}
}

// TestEIP7851SetSelfDelegate checks when SETSELFDELEGATE ends up writing the
// account's code.
func TestEIP7851SetSelfDelegate(t *testing.T) {
	var (
		x = common.HexToAddress("0xc0de")
		y = common.HexToAddress("0xbeef")

		set             = common.HexToAddress("0xa1")
		setInSubcall    = common.HexToAddress("0xa2")
		overwriteRevert = common.HexToAddress("0xa3")
		setter          = common.HexToAddress("0x1001")
		nester          = common.HexToAddress("0x1002")
		disabled        = common.HexToAddress("0x1003")
		observer        = common.HexToAddress("0xb1")
		staticCaller    = common.HexToAddress("0xb2")
		revertCaller    = common.HexToAddress("0xb3")
		catcher         = common.HexToAddress("0xb4")

		ind7702 = types.AddressToEIP7702Delegation
		ind7851 = types.AddressToEIP7851Delegation
	)
	// The explicit return is reachable only if SETSELFDELEGATE fails to end the frame.
	setCode := program.New().Push0().Op(vm.CALLDATALOAD, vm.SETSELFDELEGATE).ReturnData([]byte{1}).Bytes()
	callSetter := func() *program.Program {
		return program.New().Mstore(pad7851(x), 0).Call(nil, setter, 0, 0, 32, 0, 0)
	}
	alloc := senderAlloc(types.GenesisAlloc{
		// set runs SETSELFDELEGATE with the target supplied in calldata.
		set: {Code: setCode},

		// setInSubcall records x, then calls overwriteRevert in the same account
		// context and returns its revert data.
		setInSubcall: {Code: program.New().Mstore(pad7851(x), 0).
			DelegateCall(nil, set, 0, 32, 0, 0).Op(vm.POP).
			DelegateCall(nil, overwriteRevert, 0, 0, 0, 32).Return(0, 32).Bytes()},

		// overwriteRevert records y in a subcall, then rolls it back. The revert
		// data contains the subcall's success bit to prove it ran.
		overwriteRevert: {Code: program.New().Mstore(pad7851(y), 0).
			DelegateCall(nil, set, 0, 32, 0, 0).Push0().Op(vm.MSTORE).Push(32).Push0().Op(vm.REVERT).Bytes()},

		// setter starts with an EIP-7702 delegation to set.
		setter: {Code: ind7702(set)},

		// nester runs the nested rollback and should keep x as its new delegate.
		nester: {Code: ind7702(setInSubcall)},

		// disabled starts with an EIP-7851 delegation and exercises redelegation.
		disabled: {Code: ind7851(set)},

		// observer reads setter's code hash after the call, while the write is pending.
		observer: {Code: callSetter().Push(setter).Op(vm.EXTCODEHASH).Push0().Op(vm.MSTORE).Return(0, 32).Bytes()},

		// staticCaller returns the success bit from calling setter in a static context.
		staticCaller: {Code: program.New().Mstore(pad7851(x), 0).StaticCall(nil, setter, 0, 32, 0, 0).
			Push0().Op(vm.MSTORE).Return(0, 32).Bytes()},

		// revertCaller calls setter, then reverts with the call's success bit.
		revertCaller: {Code: callSetter().Push0().Op(vm.MSTORE).Push(32).Push0().Op(vm.REVERT).Bytes()},

		// catcher returns that revert data from a successful top-level frame.
		catcher: {Code: program.New().Call(nil, revertCaller, 0, 0, 0, 0, 32).Return(0, 32).Bytes()},
	})
	callSucceeded := common.LeftPadBytes([]byte{1}, 32)

	for _, tc := range []struct {
		name    string
		tx      *types.Transaction
		account common.Address
		code    []byte // account code after the transaction
		output  []byte
		err     error
	}{
		{
			name:    "exits the frame with empty return data",
			tx:      callTx(0, setter, 0, 300_000, pad7851(x)),
			account: setter,
			code:    ind7851(x),
		},
		{
			name:    "caller observes old code until the top-level frame ends",
			tx:      callTx(0, observer, 0, 300_000, nil),
			account: setter,
			code:    ind7851(x),
			output:  crypto.Keccak256(ind7702(set)),
		},
		{
			name:    "halts on a zero delegate",
			tx:      callTx(0, setter, 0, 300_000, pad7851(common.Address{})),
			account: setter,
			code:    ind7702(set),
			err:     vm.ErrSelfDelegateZeroTarget,
		},
		{
			name:    "halts without a delegation",
			tx:      callTx(0, set, 0, 300_000, pad7851(x)),
			account: set,
			code:    setCode,
			err:     vm.ErrSelfDelegateNoDelegation,
		},
		{
			name:    "disabled account delegates again",
			tx:      callTx(0, disabled, 0, 300_000, pad7851(x)),
			account: disabled,
			code:    ind7851(x),
		},
		{
			name:    "halts in a static call",
			tx:      callTx(0, staticCaller, 0, 300_000, nil),
			account: setter,
			code:    ind7702(set),
			output:  make([]byte, 32),
		},
		{
			name:    "reverted call drops it",
			tx:      callTx(0, catcher, 0, 300_000, nil),
			account: setter,
			code:    ind7702(set),
			output:  callSucceeded,
		},
		{
			name:    "revert restores the earlier delegate",
			tx:      callTx(0, nester, 0, 300_000, nil),
			account: nester,
			code:    ind7851(x),
			output:  callSucceeded,
		},
		{
			name:    "written by a creation transaction",
			tx:      createTx(0, 500_000, callSetter().Bytes()),
			account: setter,
			code:    ind7851(x),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sdb := mkState(alloc)
			res, err := apply7851(t, sdb, tc.tx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !errors.Is(res.Err, tc.err) {
				t.Errorf("execution error %v, want %v", res.Err, tc.err)
			}
			if !bytes.Equal(res.ReturnData, tc.output) {
				t.Errorf("return data %x, want %x", res.ReturnData, tc.output)
			}
			if code := sdb.GetCode(tc.account); !bytes.Equal(code, tc.code) {
				t.Errorf("code %x, want %x", code, tc.code)
			}
		})
	}
}

// TestEIP7851TracedWrite checks that tracers see the write as a code change with
// its own reason.
func TestEIP7851TracedWrite(t *testing.T) {
	var (
		x       = common.HexToAddress("0xc0de")
		set     = common.HexToAddress("0xa1")
		account = common.HexToAddress("0x1001")
	)
	sdb := mkState(senderAlloc(types.GenesisAlloc{
		set:     {Code: program.New().Push(0).Op(vm.CALLDATALOAD, vm.SETSELFDELEGATE).Bytes()},
		account: {Code: types.AddressToEIP7702Delegation(set)},
	}))
	var (
		addrs   []common.Address
		codes   [][]byte
		reasons []tracing.CodeChangeReason
	)
	hooks := &tracing.Hooks{
		OnCodeChangeV2: func(addr common.Address, _ common.Hash, _ []byte, _ common.Hash, code []byte, reason tracing.CodeChangeReason) {
			addrs, codes, reasons = append(addrs, addr), append(codes, code), append(reasons, reason)
		},
	}
	if _, err := apply7851(t, sdb, callTx(0, account, 0, 300_000, pad7851(x)), hooks); err != nil {
		t.Fatal(err)
	}
	if len(addrs) != 1 || addrs[0] != account || !bytes.Equal(codes[0], types.AddressToEIP7851Delegation(x)) || reasons[0] != tracing.CodeChangeSetSelfDelegate {
		t.Fatalf("code changes: accounts %x, codes %x, reasons %v, want one to %x with reason %v",
			addrs, codes, reasons, types.AddressToEIP7851Delegation(x), tracing.CodeChangeSetSelfDelegate)
	}
}

// TestEIP7851BlockAccessList checks that the write is in the block access list
// at its transaction's index, so the parallel processor runs the new delegate
// in later transactions of the block.
func TestEIP7851BlockAccessList(t *testing.T) {
	var (
		x       = common.HexToAddress("0xc0de")
		set     = common.HexToAddress("0xa1")
		account = common.HexToAddress("0x1001")
	)
	env := newBALTestEnv(types.GenesisAlloc{
		x:       {Code: program.New().Sstore(2, 0x42).Bytes()},
		set:     {Code: program.New().Push(0).Op(vm.CALLDATALOAD, vm.SETSELFDELEGATE).Bytes()},
		account: {Code: types.AddressToEIP7702Delegation(set)},
	})
	env.cfg.BogotaTime = new(uint64)

	b, _ := env.run(t, func(g *BlockGen) {
		g.AddTx(env.tx(0, &account, big.NewInt(0), 300_000, 0, pad7851(x)))
		g.AddTx(env.tx(1, &account, big.NewInt(0), 300_000, 0, nil))
	})
	aa := findAccount(b, account)
	if aa == nil {
		t.Fatal("account missing from the block access list")
	}
	if len(aa.CodeChanges) != 1 || aa.CodeChanges[0].BlockAccessIndex != 1 || !bytes.Equal(aa.CodeChanges[0].NewCode, types.AddressToEIP7851Delegation(x)) {
		t.Fatalf("code changes %+v, want the EIP-7851 delegation to %x at index 1", aa.CodeChanges, x)
	}
	if len(aa.StorageChanges) != 1 {
		t.Fatalf("storage changes %+v, want the slot written by the new delegate", aa.StorageChanges)
	}
}

// TestEIP7851FrameTx checks the write at the end of each frame of a frame
// transaction (the sender's proof frame leads every one): the frames that
// follow run the new delegate, an unrolled atomic batch takes the write back,
// and the set-delegate operation of the default code gives a codeless sender
// its first delegation, unless the data is malformed or names no delegate.
func TestEIP7851FrameTx(t *testing.T) {
	var (
		x       = common.HexToAddress("0xc0de") // stores 7 at slot 7
		set     = common.HexToAddress("0xa1")   // sets delegate from calldata
		account = common.HexToAddress("0x1001") // delegates to set

		slot     = common.BigToHash(big.NewInt(7))
		limits   = types.Limits{Execution: 100_000, State: 500_000}
		code     = types.AddressToEIP7851Delegation(x)
		success  = []uint64{frameStatusSuccess, frameStatusSuccess, frameStatusSuccess, frameStatusSuccess}
		rollback = []uint64{frameStatusSuccess, frameStatusSuccess, frameStatusSuccess, frameStatusFailed}
		reverted = []uint64{frameStatusSuccess, frameStatusSuccess, frameStatusFailed, frameStatusSuccess}
	)
	alloc := senderAlloc(types.GenesisAlloc{
		x:       {Code: program.New().Sstore(7, 7).Bytes()},
		set:     {Code: program.New().Push(0).Op(vm.CALLDATALOAD, vm.SETSELFDELEGATE).Bytes()},
		account: {Code: types.AddressToEIP7702Delegation(set)},
	})
	selector := []byte{params.FrameTxSetDelegateSelector}
	for _, tc := range []struct {
		name     string
		target   *common.Address
		data     []byte
		batch    bool
		code     []byte
		statuses []uint64
		written  bool // slot 7 of the called account holds 7
	}{
		{"new delegate", &account, pad7851(x), false, code, success, true},
		{"batch rollback", &account, pad7851(x), true, alloc[account].Code, rollback, false},
		{"default code", nil, slices.Concat(selector, x[:]), false, code, success, true},
		{"malformed data", nil, slices.Concat(selector, pad7851(x)), false, nil, reverted, false},
		{"zero delegate", nil, slices.Concat(selector, common.Address{}.Bytes()), false, nil, reverted, false},
	} {
		frames := []types.Frame{
			frameTestVerify(),
			{Mode: types.ModeSender, Target: tc.target, GasLimits: limits, Value: new(uint256.Int), Data: tc.data},
			{Mode: types.ModeSender, Target: tc.target, GasLimits: limits, Value: new(uint256.Int)},
		}
		if tc.batch {
			frames[1].Flags = types.AtomicBatchFlag
			frames[2].GasLimits = types.Limits{Execution: 100} // Force rollback.
		}
		sdb := mkState(alloc)
		evm := frameTestEVM(sdb, 5, 0)
		result, err := ApplyMessage(evm, frameTestMessage(t, evm, frameTestTx(t, frames, 10, 2)), nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		for i, want := range tc.statuses {
			if have := result.FrameReceipts[i].Status; have != want {
				t.Errorf("%s: frame %d status %d, want %d", tc.name, i, have, want)
			}
		}
		target := senderAddr
		if tc.target != nil {
			target = *tc.target
		}
		if code := sdb.GetCode(target); !bytes.Equal(code, tc.code) {
			t.Errorf("%s: code %x, want %x", tc.name, code, tc.code)
		}
		if written := sdb.GetState(target, slot) == slot; written != tc.written {
			t.Errorf("%s: delegate ran %v, want %v", tc.name, written, tc.written)
		}
	}
}

// TestEIP7851Initcode covers SETSELFDELEGATE executed while an account is being
// created: CREATE, CREATE2 counterfactual deploy + immediate call & redelegation,
// contract-creation transactions, DELEGATECALL/CALLCODE helpers, subcall rollback,
// non-empty return halt, zero delegate halt, and EIP-3541 preservation.
func TestEIP7851Initcode(t *testing.T) {
	var (
		x       = common.HexToAddress("0xc0de")
		y       = common.HexToAddress("0xbeef")
		helperX = common.HexToAddress("0xa1")
		helperY = common.HexToAddress("0xa2")
		helper0 = common.HexToAddress("0xa3")
		set     = common.HexToAddress("0xa4")
		extAcc  = common.HexToAddress("0x1001")
		factory = common.HexToAddress("0xf001")

		slot1   = common.BigToHash(big.NewInt(1))
		slot2   = common.BigToHash(big.NewInt(2))
		slot3   = common.BigToHash(big.NewInt(3))
		ind7851 = types.AddressToEIP7851Delegation
		ind7702 = types.AddressToEIP7702Delegation
	)

	// Delegate x reads slot 1, adds 1, stores at slot 2; if calldata != 0, redelegates to calldata word 0.
	delegateXPrefix := program.New().
		Push(1).Op(vm.SLOAD).Push(1).Op(vm.ADD).Push(2).Op(vm.SSTORE).
		Op(vm.CALLDATASIZE, vm.ISZERO).Bytes()
	delegateXBody := program.New().Push0().Op(vm.CALLDATALOAD, vm.SETSELFDELEGATE).Bytes()
	delegateXJumpDest := len(delegateXPrefix) + 3 + len(delegateXBody) // PUSH1(2) + JUMPI(1)
	delegateXCode := slices.Concat(
		delegateXPrefix,
		program.New().Push(delegateXJumpDest).Op(vm.JUMPI).Bytes(),
		delegateXBody,
		[]byte{byte(vm.JUMPDEST), byte(vm.STOP)},
	)

	// Base alloc with helpers and delegates.
	baseAlloc := senderAlloc(types.GenesisAlloc{
		x:       {Code: delegateXCode},
		y:       {Code: program.New().Sstore(2, 0x99).Bytes()},
		helperX: {Code: program.New().Push(x).Op(vm.SETSELFDELEGATE).ReturnData([]byte{1}).Bytes()},
		helperY: {Code: program.New().Push(y).Op(vm.SETSELFDELEGATE).Bytes()},
		helper0: {Code: program.New().Push0().Op(vm.SETSELFDELEGATE).Bytes()},
		set:     {Code: program.New().Push0().Op(vm.CALLDATALOAD, vm.SETSELFDELEGATE).Bytes()},
		extAcc:  {Code: ind7702(set)},
	})

	t.Run("contract-creation tx deposits indicator directly and emits CodeChangeContractCreation", func(t *testing.T) {
		// Initcode also checks EXTCODESIZE(ADDRESS) is 0 during creation, then runs SETSELFDELEGATE(x).
		// Trailing RETURN data must not execute because SETSELFDELEGATE exits the initcode frame.
		initcode := program.New().
			Op(vm.ADDRESS, vm.EXTCODESIZE).Push(3).Op(vm.SSTORE). // should stay 0
			Sstore(1, 0x10).
			Push(x).Op(vm.SETSELFDELEGATE).
			ReturnData([]byte{0x60, 0x00}).Bytes()

		sdb := mkState(baseAlloc)
		var (
			addrs   []common.Address
			codes   [][]byte
			reasons []tracing.CodeChangeReason
		)
		hooks := &tracing.Hooks{
			OnCodeChangeV2: func(addr common.Address, _ common.Hash, _ []byte, _ common.Hash, code []byte, reason tracing.CodeChangeReason) {
				addrs, codes, reasons = append(addrs, addr), append(codes, code), append(reasons, reason)
			},
		}
		res, err := apply7851(t, sdb, createTx(0, 500_000, initcode), hooks)
		if err != nil {
			t.Fatal(err)
		}
		if res.Err != nil {
			t.Fatalf("unexpected execution error: %v", res.Err)
		}
		created := crypto.CreateAddress(senderAddr, 0)
		if got := sdb.GetCode(created); !bytes.Equal(got, ind7851(x)) {
			t.Fatalf("created code = %x, want %x", got, ind7851(x))
		}
		if got := sdb.GetPendingDelegation(created); got != (common.Address{}) {
			t.Fatalf("pending delegation not cleared: %x", got)
		}
		if got := sdb.GetState(created, slot1); got != common.BigToHash(big.NewInt(0x10)) {
			t.Fatalf("storage slot 1 = %x, want 0x10", got)
		}
		if got := sdb.GetState(created, slot3); got != (common.Hash{}) {
			t.Fatalf("EXTCODESIZE(self) during initcode = %x, want 0", got)
		}
		if len(addrs) != 1 || addrs[0] != created || !bytes.Equal(codes[0], ind7851(x)) || reasons[0] != tracing.CodeChangeContractCreation {
			t.Fatalf("code changes: addrs=%x codes=%x reasons=%v; want one for %x with CodeChangeContractCreation", addrs, codes, reasons, created)
		}
	})

	t.Run("creation tx sets both self and external delegated account", func(t *testing.T) {
		initcode := program.New().
			Mstore(pad7851(y), 0).Call(nil, extAcc, 0, 0, 32, 0, 0).Op(vm.POP).
			Push(x).Op(vm.SETSELFDELEGATE).Bytes()

		sdb := mkState(baseAlloc)
		var reasons = make(map[common.Address]tracing.CodeChangeReason)
		hooks := &tracing.Hooks{
			OnCodeChangeV2: func(addr common.Address, _ common.Hash, _ []byte, _ common.Hash, _ []byte, reason tracing.CodeChangeReason) {
				reasons[addr] = reason
			},
		}
		res, err := apply7851(t, sdb, createTx(0, 500_000, initcode), hooks)
		if err != nil {
			t.Fatal(err)
		}
		if res.Err != nil {
			t.Fatalf("unexpected error: %v", res.Err)
		}
		created := crypto.CreateAddress(senderAddr, 0)
		if !bytes.Equal(sdb.GetCode(created), ind7851(x)) {
			t.Fatalf("created code = %x, want %x", sdb.GetCode(created), ind7851(x))
		}
		if !bytes.Equal(sdb.GetCode(extAcc), ind7851(y)) {
			t.Fatalf("extAcc code = %x, want %x", sdb.GetCode(extAcc), ind7851(y))
		}
		if reasons[created] != tracing.CodeChangeContractCreation {
			t.Fatalf("created reason = %v, want CodeChangeContractCreation", reasons[created])
		}
		if reasons[extAcc] != tracing.CodeChangeSetSelfDelegate {
			t.Fatalf("extAcc reason = %v, want CodeChangeSetSelfDelegate", reasons[extAcc])
		}
	})

	t.Run("CREATE opcode deposits indicator and is callable immediately in same tx", func(t *testing.T) {
		initcode := program.New().Sstore(1, 0x20).Push(x).Op(vm.SETSELFDELEGATE).Bytes()
		expectedAddr := crypto.CreateAddress(factory, 0)

		// Factory runs CREATE with initcode, then immediately CALLs created address (empty calldata).
		factoryProg := program.New().
			Mstore(initcode, 0).
			Push(len(initcode)).Push0().Push0().Op(vm.CREATE). // stack: [addr]
			Op(vm.DUP1, vm.EXTCODESIZE).Push(1).Op(vm.SSTORE).
			Push0().Push0().Push0().Push0().Push0().Op(vm.DUP6, vm.GAS, vm.CALL, vm.POP).
			Op(vm.POP, vm.STOP)

		alloc := mapsCloneAlloc(baseAlloc)
		alloc[factory] = types.Account{Code: factoryProg.Bytes()}

		sdb := mkState(alloc)
		res, err := apply7851(t, sdb, callTx(0, factory, 0, 2_000_000, nil), nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.Err != nil {
			t.Fatalf("unexpected error: %v", res.Err)
		}
		if got := sdb.GetState(factory, slot1); got != common.BigToHash(big.NewInt(23)) {
			t.Fatalf("factory observed EXTCODESIZE = %x, want 23", got)
		}
		if got := sdb.GetState(expectedAddr, slot2); got != common.BigToHash(big.NewInt(0x21)) {
			t.Fatalf("deployed account slot 2 = %x, want 0x21", got)
		}
		if got := sdb.GetCode(expectedAddr); !bytes.Equal(got, ind7851(x)) {
			t.Fatalf("final code = %x, want %x", got, ind7851(x))
		}
	})

	t.Run("CREATE2 counterfactual deploy + immediate call + immediate redelegation in same tx", func(t *testing.T) {
		salt := common.HexToHash("0x1234")
		// Initcode writes signer config (0x10) to slot 1, then SETSELFDELEGATE(x).
		initcode := program.New().Sstore(1, 0x10).Push(x).Op(vm.SETSELFDELEGATE).Bytes()
		expectedAddr := crypto.CreateAddress2(factory, salt, crypto.Keccak256(initcode))

		// Factory:
		// 1. CREATE2(initcode, salt) -> addr
		// 2. Check EXTCODESIZE(addr) -> store at factory slot 1 (want 23)
		// 3. CALL(addr, pad7851(y)) -> delegateX runs immediately! Writes slot 2 = 0x11 and schedules pending delegation y!
		// 4. Check EXTCODEHASH(addr) immediately after CALL -> store at factory slot 2 (still keccak256(ind7851(x)) because redelegation is deferred!)
		factoryProg := program.New().
			Create2(initcode, salt). // stack: [addr]
			Op(vm.DUP1, vm.EXTCODESIZE).Push(1).Op(vm.SSTORE).
			Mstore(pad7851(y), 0).
			Push0().Push0().Push(32).Push0().Push0().Op(vm.DUP6, vm.GAS, vm.CALL, vm.POP).
			Op(vm.EXTCODEHASH).Push(2).Op(vm.SSTORE).
			Op(vm.STOP)

		alloc := mapsCloneAlloc(baseAlloc)
		alloc[factory] = types.Account{Code: factoryProg.Bytes()}

		sdb := mkState(alloc)
		res, err := apply7851(t, sdb, callTx(0, factory, 0, 2_000_000, nil), nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.Err != nil {
			t.Fatalf("unexpected error: %v", res.Err)
		}
		// Immediately after CREATE2, factory saw code size 23.
		if got := sdb.GetState(factory, slot1); got != common.BigToHash(big.NewInt(23)) {
			t.Fatalf("factory observed EXTCODESIZE = %x, want 23", got)
		}
		// Immediately after CALL to deployed account, delegate x ran and set slot 2 = 0x11.
		if got := sdb.GetState(expectedAddr, slot2); got != common.BigToHash(big.NewInt(0x11)) {
			t.Fatalf("deployed account slot 2 = %x, want 0x11 (delegate did not run immediately)", got)
		}
		// During the tx (before top-level frame ended), EXTCODEHASH still saw ind7851(x).
		if got, want := sdb.GetState(factory, slot2), crypto.Keccak256Hash(ind7851(x)); got != want {
			t.Fatalf("factory observed EXTCODEHASH = %x, want %x", got, want)
		}
		// After top-level frame ended, the deferred redelegation to y was applied.
		if got := sdb.GetCode(expectedAddr); !bytes.Equal(got, ind7851(y)) {
			t.Fatalf("final code = %x, want %x", got, ind7851(y))
		}
	})

	t.Run("DELEGATECALL and CALLCODE helpers in initcode", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			initcode []byte
			wantCode []byte
			wantErr  error
		}{
			{
				name: "DELEGATECALL helper sets indicator and initcode stops",
				initcode: program.New().
					DelegateCall(nil, helperX, 0, 0, 0, 0).Op(vm.POP).
					Sstore(1, 0x77). // proves initcode continued after DELEGATECALL
					Op(vm.STOP).Bytes(),
				wantCode: ind7851(x),
			},
			{
				name: "CALLCODE helper sets indicator and initcode stops",
				initcode: program.New().
					CallCode(nil, helperX, 0, 0, 0, 0, 0).Op(vm.POP).
					Sstore(1, 0x77).
					Op(vm.STOP).Bytes(),
				wantCode: ind7851(x),
			},
			{
				name: "second DELEGATECALL overwrites pending indicator",
				initcode: program.New().
					DelegateCall(nil, helperX, 0, 0, 0, 0).Op(vm.POP).
					DelegateCall(nil, helperY, 0, 0, 0, 0).Op(vm.POP).
					Op(vm.STOP).Bytes(),
				wantCode: ind7851(y),
			},
			{
				name: "reverting DELEGATECALL subcall restores previous pending indicator",
				initcode: func() []byte {
					// Revert helper sets y via DELEGATECALL then reverts.
					return program.New().
						DelegateCall(nil, helperX, 0, 0, 0, 0).Op(vm.POP).
						DelegateCall(nil, common.HexToAddress("0xa5"), 0, 0, 0, 0).Op(vm.POP).
						Op(vm.STOP).Bytes()
				}(),
				wantCode: ind7851(x),
			},
			{
				name: "reverting only helper leaves no pending indicator so normal code deploys",
				initcode: program.New().
					DelegateCall(nil, common.HexToAddress("0xa5"), 0, 0, 0, 0).Op(vm.POP).
					ReturnData([]byte{0x60, 0x00}).Bytes(),
				wantCode: []byte{0x60, 0x00},
			},
			{
				name: "non-empty return with pending indicator halts creation",
				initcode: program.New().
					DelegateCall(nil, helperX, 0, 0, 0, 0).Op(vm.POP).
					Sstore(1, 0x77).
					ReturnData([]byte{0x60, 0x00}).Bytes(),
				wantCode: nil,
				wantErr:  vm.ErrInvalidCode,
			},
			{
				name:     "zero delegate in initcode halts",
				initcode: program.New().Push0().Op(vm.SETSELFDELEGATE).Bytes(),
				wantCode: nil,
				wantErr:  vm.ErrSelfDelegateZeroTarget,
			},
			{
				name: "zero delegate in DELEGATECALL helper halts subcall only",
				initcode: program.New().
					DelegateCall(nil, helper0, 0, 0, 0, 0).Op(vm.POP).
					ReturnData([]byte{0x60, 0x00}).Bytes(),
				wantCode: []byte{0x60, 0x00},
			},
			{
				name:     "returning 0xef0101 directly without SETSELFDELEGATE still rejected by EIP-3541",
				initcode: program.New().ReturnData(ind7851(x)).Bytes(),
				wantCode: nil,
				wantErr:  vm.ErrInvalidCode,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				alloc := mapsCloneAlloc(baseAlloc)
				// 0xa5: helper that sets pending delegation to y via DELEGATECALL and reverts.
				alloc[common.HexToAddress("0xa5")] = types.Account{
					Code: program.New().DelegateCall(nil, helperY, 0, 0, 0, 0).Op(vm.POP).Push0().Push0().Op(vm.REVERT).Bytes(),
				}
				sdb := mkState(alloc)
				res, err := apply7851(t, sdb, createTx(0, 500_000, tc.initcode), nil)
				if err != nil {
					t.Fatal(err)
				}
				if !errors.Is(res.Err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", res.Err, tc.wantErr)
				}
				created := crypto.CreateAddress(senderAddr, 0)
				if got := sdb.GetCode(created); !bytes.Equal(got, tc.wantCode) {
					t.Fatalf("code = %x, want %x", got, tc.wantCode)
				}
				if tc.wantErr != nil {
					if got := sdb.GetState(created, slot1); got != (common.Hash{}) {
						t.Fatalf("storage not rolled back on failed creation: %x", got)
					}
					if got := sdb.GetPendingDelegation(created); got != (common.Address{}) {
						t.Fatalf("pending delegation not cleared on failed creation: %x", got)
					}
				}
			})
		}
	})
}

func mapsCloneAlloc(in types.GenesisAlloc) types.GenesisAlloc {
	out := make(types.GenesisAlloc, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// TestEIP8565FrameTxVouch checks that VOUCH storage persists across frames of
// an EIP-8141 frame transaction (unlike TSTORE), rolls back on frame failure
// and atomic-batch rollback, and is cleared before the next transaction.
func TestEIP8565FrameTxVouch(t *testing.T) {
	// Sign a digest with senderKey so ecRecover recovers senderAddr.
	digest := crypto.Keccak256Hash([]byte("eip-8565 frame tx vouch test"))
	sig, err := crypto.Sign(digest[:], senderKey)
	if err != nil {
		t.Fatal(err)
	}
	// Construct 128-byte ecRecover input: hash || v(32B) || r(32B) || s(32B).
	var ecInput [128]byte
	copy(ecInput[0:32], digest[:])
	ecInput[63] = sig[64] + 27
	copy(ecInput[64:96], sig[0:32])
	copy(ecInput[96:128], sig[32:64])
	vouchKey := crypto.Keccak256Hash(ecInput[:])

	var (
		wallet   = common.HexToAddress("0x2001")
		consumer = common.HexToAddress("0x2002")
		reverter = common.HexToAddress("0x2003")
		slot0    = common.Hash{}
		slot1    = common.BigToHash(big.NewInt(1))
		limits   = types.Limits{Execution: 200_000, State: 500_000}
	)

	// consumer:
	// - runs STATICCALL to ecRecover(0x01) with ecInput in calldata
	// - stores returndatasize at slot 0 and recovered word at slot 1
	consumerCode := program.New().
		Op(vm.CALLDATASIZE).Push0().Push0().Op(vm.CALLDATACOPY).
		Push(32).Push(128).Op(vm.CALLDATASIZE).Push0().Push(1).Op(vm.GAS, vm.STATICCALL, vm.POP).
		Op(vm.RETURNDATASIZE).Push0().Op(vm.SSTORE).
		Push(128).Op(vm.MLOAD).Push(1).Op(vm.SSTORE).
		Op(vm.STOP).Bytes()

	// wallet (delegated by senderAddr with 0xef0101):
	// - CALLDATASIZE == 0 (VERIFY frame): APPROVE(0, 0, 2) (execution + payment)
	// - CALLDATASIZE != 0 (SENDER frame): TSTORE(vouchKey, 1), VOUCH(vouchKey, 1), revert if word 0 != 0
	walletCode := func() []byte {
		approveBranch := program.New().Push(types.ApproveExecutionAndPayment).Push0().Push0().Op(vm.APPROVE).Bytes()
		mainBranch := program.New().
			Push(1).Push(vouchKey[:]).Op(vm.TSTORE).
			Push(1).Push(vouchKey[:]).Op(vm.VOUCH).
			Push0().Op(vm.CALLDATALOAD, vm.ISZERO).Bytes()
		revertBranch := program.New().Push0().Push0().Op(vm.REVERT).Bytes()

		// prefix: CALLDATASIZE(1) + ISZERO(1) + PUSH1(2) + JUMPI(1) = 5
		stopOffset := 5 + len(mainBranch) + 3 + len(revertBranch) // + PUSH1(2) + JUMPI(1)
		approveOffset := stopOffset + 2                           // JUMPDEST(1) + STOP(1)

		return slices.Concat(
			program.New().Op(vm.CALLDATASIZE, vm.ISZERO).Push(approveOffset).Op(vm.JUMPI).Bytes(),
			mainBranch,
			program.New().Push(stopOffset).Op(vm.JUMPI).Bytes(),
			revertBranch,
			[]byte{byte(vm.JUMPDEST), byte(vm.STOP), byte(vm.JUMPDEST)},
			approveBranch,
		)
	}()

	alloc := senderAlloc(types.GenesisAlloc{
		senderAddr: {Balance: big.NewInt(1e18), Code: types.AddressToEIP7851Delegation(wallet)},
		wallet:     {Code: walletCode},
		consumer:   {Code: consumerCode},
		reverter:   {Code: program.New().Push0().Push0().Op(vm.REVERT).Bytes()},
	})

	// 1. Frame 1 vouches, Frame 2 consumes via ecRecover across frames.
	t.Run("vouch persists across frames and clears on next tx", func(t *testing.T) {
		sdb := mkState(alloc)
		evm := frameTestEVM(sdb, 5, 0)
		frames := []types.Frame{
			frameTestVerify(),
			{Mode: types.ModeSender, GasLimits: limits, Value: new(uint256.Int), Data: make([]byte, 32)}, // vouch
			{Mode: types.ModeDefault, Target: &consumer, GasLimits: limits, Value: new(uint256.Int), Data: ecInput[:]},
		}
		res, err := ApplyMessage(evm, frameTestMessage(t, evm, frameTestTx(t, frames, 10, 2)), nil)
		if err != nil {
			t.Fatal(err)
		}
		for i, rc := range res.FrameReceipts {
			if rc.Status != frameStatusSuccess {
				t.Fatalf("frame %d failed with status %d", i, rc.Status)
			}
		}
		if got := sdb.GetState(consumer, slot0); got != common.BigToHash(big.NewInt(32)) {
			t.Fatalf("ecRecover returndatasize = %x, want 32", got)
		}
		if got := common.BytesToAddress(sdb.GetState(consumer, slot1).Bytes()); got != senderAddr {
			t.Fatalf("ecRecover returned %x, want %x", got, senderAddr)
		}
		// TSTORE was cleared between frames.
		if got := sdb.GetTransientState(senderAddr, vouchKey); got != (common.Hash{}) {
			t.Fatalf("transient storage not cleared between frames: %x", got)
		}

		// Next tx (no vouch frame) must NOT see the previous transaction's vouch.
		sdb.Finalise(evm.GetRules())
		otherKey, err := crypto.HexToECDSA(authKeyA)
		if err != nil {
			t.Fatal(err)
		}
		otherCaller := crypto.PubkeyToAddress(otherKey.PublicKey)
		sdb.AddBalance(otherCaller, uint256.NewInt(1e18), tracing.BalanceChangeUnspecified)
		tx2, err := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    0,
			To:       &consumer,
			Gas:      500_000,
			GasPrice: big.NewInt(0),
			Data:     ecInput[:],
		}), types.LatestSigner(bogotaConfig()), otherKey)
		if err != nil {
			t.Fatal(err)
		}
		if res2, err := apply7851(t, sdb, tx2, nil); err != nil || res2.Err != nil {
			t.Fatalf("tx2 failed: err=%v vmerr=%v", err, res2.Err)
		}
		if got := sdb.GetState(consumer, slot0); got != (common.Hash{}) {
			t.Fatalf("next tx still saw previous tx vouch: returndatasize=%x", got)
		}
	})

	// 2. Reverting frame rolls back vouch.
	t.Run("failed frame rolls back vouch", func(t *testing.T) {
		sdb := mkState(alloc)
		evm := frameTestEVM(sdb, 5, 0)
		frames := []types.Frame{
			frameTestVerify(),
			{Mode: types.ModeSender, GasLimits: limits, Value: new(uint256.Int), Data: common.LeftPadBytes([]byte{1}, 32)}, // vouch + revert
			{Mode: types.ModeDefault, Target: &consumer, GasLimits: limits, Value: new(uint256.Int), Data: ecInput[:]},
		}
		res, err := ApplyMessage(evm, frameTestMessage(t, evm, frameTestTx(t, frames, 10, 2)), nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.FrameReceipts[2].Status != frameStatusFailed {
			t.Fatalf("vouch+revert frame status = %d, want failed", res.FrameReceipts[2].Status)
		}
		if got := sdb.GetState(consumer, slot0); got != (common.Hash{}) {
			t.Fatalf("ecRecover succeeded after reverted vouch: returndatasize=%x", got)
		}
	})

	// 3. Unrolled atomic batch rolls back vouch from earlier frame in the batch.
	t.Run("atomic batch rollback undoes vouch", func(t *testing.T) {
		sdb := mkState(alloc)
		evm := frameTestEVM(sdb, 5, 0)
		frames := []types.Frame{
			frameTestVerify(),
			{Mode: types.ModeSender, Flags: types.AtomicBatchFlag, GasLimits: limits, Value: new(uint256.Int), Data: make([]byte, 32)}, // vouch
			{Mode: types.ModeDefault, Target: &reverter, GasLimits: limits, Value: new(uint256.Int)},                                     // fails -> unrolls batch
			{Mode: types.ModeDefault, Target: &consumer, GasLimits: limits, Value: new(uint256.Int), Data: ecInput[:]},                   // must see empty ecRecover
		}
		res, err := ApplyMessage(evm, frameTestMessage(t, evm, frameTestTx(t, frames, 10, 2)), nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.FrameReceipts[3].Status != frameStatusFailed {
			t.Fatalf("reverter frame status = %d, want failed", res.FrameReceipts[3].Status)
		}
		if res.FrameReceipts[4].Status != frameStatusSuccess {
			t.Fatalf("consumer frame status = %d, want success", res.FrameReceipts[4].Status)
		}
		if got := sdb.GetState(consumer, slot0); got != (common.Hash{}) {
			t.Fatalf("ecRecover succeeded after atomic batch rollback: returndatasize=%x", got)
		}
	})
}
