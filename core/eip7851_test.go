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
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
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

// TestEIP7851SetSelfDelegate checks when SETSELFDELEGATE ends up writing the
// account's code, and that it ends the frame like RETURN.
func TestEIP7851SetSelfDelegate(t *testing.T) {
	var (
		x = common.HexToAddress("0xc0de")
		y = common.HexToAddress("0xbeef")

		// Code run by the delegated accounts below.
		record = common.HexToAddress("0xa1") // sets delegate from calldata, then stores its own code hash: never reached
		set    = common.HexToAddress("0xa2") // sets delegate from calldata
		nested = common.HexToAddress("0xa4") // sets x through set, then DELEGATECALLs setY
		setY   = common.HexToAddress("0xa5") // sets y through set, then reverts

		recorder = common.HexToAddress("0x1001")
		setter   = common.HexToAddress("0x1002")
		nester   = common.HexToAddress("0x1004")
		disabled = common.HexToAddress("0x1005") // already holds an EIP-7851 delegation

		staticCaller = common.HexToAddress("0xb1") // STATICCALLs setter with x
		revertCaller = common.HexToAddress("0xb2") // CALLs setter with x, then reverts
		returnCaller = common.HexToAddress("0xb3") // CALLs setter with x, then returns the call's return data size

		ind   = types.AddressToEIP7702Delegation
		ind51 = types.AddressToEIP7851Delegation
	)
	recordCode := program.New().Push(0).Op(vm.CALLDATALOAD, vm.SETSELFDELEGATE, vm.ADDRESS, vm.EXTCODEHASH).Push(1).Op(vm.SSTORE).Bytes()
	alloc := senderAlloc(types.GenesisAlloc{
		x:      {Code: []byte{byte(vm.STOP)}},
		y:      {Code: []byte{byte(vm.STOP)}},
		record: {Code: recordCode},
		set:    {Code: program.New().Push(0).Op(vm.CALLDATALOAD, vm.SETSELFDELEGATE).Bytes()},
		nested: {Code: program.New().Mstore(pad7851(x), 0).DelegateCall(nil, set, 0, 32, 0, 0).DelegateCall(nil, setY, 0, 0, 0, 0).Bytes()},
		setY:   {Code: program.New().Mstore(pad7851(y), 0).DelegateCall(nil, set, 0, 32, 0, 0).Push(0).Push(0).Op(vm.REVERT).Bytes()},

		recorder: {Code: ind(record)},
		setter:   {Code: ind(set)},
		nester:   {Code: ind(nested)},
		disabled: {Code: ind51(record)},

		staticCaller: {Code: program.New().Mstore(pad7851(x), 0).StaticCall(nil, setter, 0, 32, 0, 0).Bytes()},
		revertCaller: {Code: program.New().Mstore(pad7851(x), 0).Call(nil, setter, 0, 0, 32, 0, 0).Push(0).Push(0).Op(vm.REVERT).Bytes()},
		returnCaller: {Code: program.New().Mstore(pad7851(x), 0).Call(nil, setter, 0, 0, 32, 0, 0).Op(vm.RETURNDATASIZE).Push(1).Op(vm.SSTORE).Bytes()},
	})
	callSetter := program.New().Mstore(pad7851(x), 0).Call(nil, setter, 0, 0, 32, 0, 0).Bytes()

	for _, tc := range []struct {
		name    string
		tx      *types.Transaction
		account common.Address
		code    []byte                      // account code after the transaction
		slots   map[common.Hash]common.Hash // account storage after the transaction
	}{
		{
			// The instruction ends the frame, so the store after it never runs.
			name:    "written when the frame ends",
			tx:      callTx(0, recorder, 0, 300_000, pad7851(x)),
			account: recorder,
			code:    ind51(x),
			slots:   map[common.Hash]common.Hash{{31: 1}: {}},
		},
		{
			// Success with empty return data, like RETURN of a zero-length region.
			name:    "ends the frame with empty return data",
			tx:      callTx(0, returnCaller, 0, 300_000, nil),
			account: setter,
			code:    ind51(x),
		},
		{
			name:    "zero delegate halts",
			tx:      callTx(0, recorder, 0, 300_000, pad7851(common.Address{})),
			account: recorder,
			code:    ind(record),
			slots:   map[common.Hash]common.Hash{{31: 1}: {}},
		},
		{
			// Any other delegate is the wallet's business: no code, a
			// delegation, a precompile.
			name:    "codeless delegate is accepted",
			tx:      callTx(0, recorder, 0, 300_000, pad7851(common.HexToAddress("0xdead"))),
			account: recorder,
			code:    ind51(common.HexToAddress("0xdead")),
		},
		{
			name:    "delegating delegate is accepted",
			tx:      callTx(0, recorder, 0, 300_000, pad7851(setter)),
			account: recorder,
			code:    ind51(setter),
		},
		{
			name:    "precompile delegate is accepted",
			tx:      callTx(0, recorder, 0, 300_000, pad7851(common.HexToAddress("0x01"))),
			account: recorder,
			code:    ind51(common.HexToAddress("0x01")),
		},
		{
			name:    "halts without a delegation",
			tx:      callTx(0, record, 0, 300_000, pad7851(x)),
			account: record,
			code:    recordCode,
		},
		{
			name:    "disabled account delegates again",
			tx:      callTx(0, disabled, 0, 300_000, pad7851(x)),
			account: disabled,
			code:    ind51(x),
		},
		{
			name:    "halts in a static call",
			tx:      callTx(0, staticCaller, 0, 300_000, nil),
			account: setter,
			code:    ind(set),
		},
		{
			name:    "reverted caller drops it",
			tx:      callTx(0, revertCaller, 0, 300_000, nil),
			account: setter,
			code:    ind(set),
		},
		{
			name:    "revert restores the earlier delegate",
			tx:      callTx(0, nester, 0, 300_000, nil),
			account: nester,
			code:    ind51(x),
		},
		{
			name:    "written by a creation transaction",
			tx:      createTx(0, 500_000, callSetter),
			account: setter,
			code:    ind51(x),
		},
	} {
		sdb := mkState(alloc)
		if _, err := apply7851(t, sdb, tc.tx, nil); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if code := sdb.GetCode(tc.account); !bytes.Equal(code, tc.code) {
			t.Errorf("%s: code %x, want %x", tc.name, code, tc.code)
		}
		for slot, want := range tc.slots {
			if have := sdb.GetState(tc.account, slot); have != want {
				t.Errorf("%s: slot %x is %x, want %x", tc.name, slot, have, want)
			}
		}
	}
}

// TestEIP7851SetSelfDelegateGas checks the instruction's cost: the write cost
// is paid only when the indicator changes, and the delegate is not accessed.
func TestEIP7851SetSelfDelegateGas(t *testing.T) {
	var (
		x = common.HexToAddress("0xc0de")
		y = common.HexToAddress("0xbeef")

		set      = common.HexToAddress("0xa2")   // sets delegate from calldata
		setter   = common.HexToAddress("0x1002") // delegates to set
		disabled = common.HexToAddress("0x1005") // already delegates to x through set, ECDSA-disabled
		caller   = common.HexToAddress("0xb0")
	)
	// The caller takes the account and the delegate as calldata, CALLs the
	// account with the delegate twice, storing the gas each call took at
	// slots 0 and 1, then stores the cost of BALANCE on the delegate at slot 2.
	callerCode := program.New().Push(0).Op(vm.CALLDATALOAD).Push(0).Op(vm.MSTORE).Push(32).Op(vm.CALLDATALOAD).Push(32).Op(vm.MSTORE)
	// Warm the account and its delegate, so the calls differ in the write alone.
	callerCode.Push(0).Op(vm.MLOAD, vm.EXTCODESIZE, vm.POP).Push(set).Op(vm.EXTCODESIZE, vm.POP)
	for slot := 0; slot < 2; slot++ {
		callerCode.Op(vm.GAS).Push(0).Push(0).Push(32).Push(32).Push(0).Push(0).Op(vm.MLOAD).Push(200_000).Op(vm.CALL, vm.POP, vm.GAS, vm.SWAP1, vm.SUB).Push(slot).Op(vm.SSTORE)
	}
	callerCode.Op(vm.GAS).Push(32).Op(vm.MLOAD, vm.BALANCE, vm.POP, vm.GAS, vm.SWAP1, vm.SUB).Push(2).Op(vm.SSTORE)
	alloc := senderAlloc(types.GenesisAlloc{
		x:        {Code: []byte{byte(vm.STOP)}},
		y:        {Code: []byte{byte(vm.STOP)}},
		set:      {Code: program.New().Push(0).Op(vm.CALLDATALOAD, vm.SETSELFDELEGATE).Bytes()},
		setter:   {Code: types.AddressToEIP7702Delegation(set)},
		disabled: {Code: types.AddressToEIP7851Delegation(set)},
		caller:   {Code: callerCode.Bytes()},
	})
	for _, tc := range []struct {
		name     string
		account  common.Address
		delegate common.Address
		write    uint64 // write gas of the first call; the second finds the indicator pending and pays none
		cold     bool   // the delegate is still cold afterwards
	}{
		{"changed indicator", setter, x, params.SetSelfDelegateWriteGas, true},
		{"unchanged indicator", disabled, set, 0, false}, // warm: it is the code the account runs
		{"redelegation", disabled, y, params.SetSelfDelegateWriteGas, true},
	} {
		sdb := mkState(alloc)
		data := append(pad7851(tc.account), pad7851(tc.delegate)...)
		if _, err := apply7851(t, sdb, callTx(0, caller, 0, 1_000_000, data), nil); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		first := sdb.GetState(caller, common.Hash{}).Big().Uint64()
		second := sdb.GetState(caller, common.Hash{31: 1}).Big().Uint64()
		if first-second != tc.write {
			t.Errorf("%s: first call %d gas, second %d: write gas %d, want %d", tc.name, first, second, first-second, tc.write)
		}
		// PUSH1 + MLOAD + BALANCE + POP + GAS around the measured BALANCE.
		access := params.WarmAccountAccessAmsterdam
		if tc.cold {
			access = params.ColdAccountAccessAmsterdam
		}
		if cost := sdb.GetState(caller, common.Hash{31: 2}).Big().Uint64(); cost != 3+3+access+2+2 {
			t.Errorf("%s: BALANCE of the delegate cost %d, want %d", tc.name, cost-10, access)
		}
		if code := sdb.GetCode(tc.account); !bytes.Equal(code, types.AddressToEIP7851Delegation(tc.delegate)) {
			t.Errorf("%s: code %x, want delegation to %x", tc.name, code, tc.delegate)
		}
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
		x:       {Code: []byte{byte(vm.STOP)}},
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
// its first delegation.
func TestEIP7851FrameTx(t *testing.T) {
	var (
		x       = common.HexToAddress("0xc0de") // stores 7 at slot 7
		set     = common.HexToAddress("0xa1")   // sets delegate from calldata
		account = common.HexToAddress("0x1001") // delegates to set

		ind51     = types.AddressToEIP7851Delegation
		slot      = common.BigToHash(big.NewInt(7))
		limits    = types.Limits{Execution: 100_000, State: 500_000}
		setX      = pad7851(x)
		selectorX = append(append([]byte{}, types.FrameTxSetDelegateSelector...), x.Bytes()...)
		paddedX   = append(append([]byte{}, types.FrameTxSetDelegateSelector...), setX...)
	)
	alloc := senderAlloc(types.GenesisAlloc{
		x:       {Code: program.New().Sstore(7, 7).Bytes()},
		set:     {Code: program.New().Push(0).Op(vm.CALLDATALOAD, vm.SETSELFDELEGATE).Bytes()},
		account: {Code: types.AddressToEIP7702Delegation(set)},
	})
	for _, tc := range []struct {
		name     string
		frames   []types.Frame
		account  common.Address
		code     []byte
		statuses []uint64
		written  bool // slot 7 of account holds 7
	}{
		{
			name: "next frame runs the new delegate",
			frames: []types.Frame{
				prefixVerifyFrame(),
				{Mode: types.ModeSender, Target: &account, GasLimits: limits, Value: new(uint256.Int), Data: setX},
				{Mode: types.ModeSender, Target: &account, GasLimits: limits, Value: new(uint256.Int)},
			},
			account:  account,
			code:     ind51(x),
			statuses: []uint64{frameStatusSuccess, frameStatusSuccess, frameStatusSuccess, frameStatusSuccess},
			written:  true,
		},
		{
			name: "unrolled batch takes the write back",
			frames: []types.Frame{
				prefixVerifyFrame(),
				{Mode: types.ModeSender, Flags: types.AtomicBatchFlag, Target: &account, GasLimits: limits, Value: new(uint256.Int), Data: setX},
				{Mode: types.ModeSender, Target: &account, GasLimits: types.Limits{Execution: 100}, Value: new(uint256.Int)},
			},
			account:  account,
			code:     types.AddressToEIP7702Delegation(set),
			statuses: []uint64{frameStatusSuccess, frameStatusSuccess, frameStatusSuccess, frameStatusFailed},
		},
		{
			name: "default code sets the first delegation",
			frames: []types.Frame{
				prefixVerifyFrame(),
				{Mode: types.ModeSender, GasLimits: limits, Value: new(uint256.Int), Data: selectorX},
				{Mode: types.ModeSender, GasLimits: limits, Value: new(uint256.Int)},
			},
			account:  senderAddr,
			code:     ind51(x),
			statuses: []uint64{frameStatusSuccess, frameStatusSuccess, frameStatusSuccess, frameStatusSuccess},
			written:  true,
		},
		{
			name: "default code reverts on malformed data",
			frames: []types.Frame{
				prefixVerifyFrame(),
				{Mode: types.ModeSender, GasLimits: limits, Value: new(uint256.Int), Data: paddedX},
				{Mode: types.ModeSender, GasLimits: limits, Value: new(uint256.Int)},
			},
			account:  senderAddr,
			code:     nil,
			statuses: []uint64{frameStatusSuccess, frameStatusSuccess, frameStatusFailed, frameStatusSuccess},
		},
	} {
		sdb := mkState(alloc)
		evm := prefixTestEVM(sdb, 5, 0)
		result, err := ApplyMessage(evm, prefixTestMessage(t, evm, prefixTestTx(t, tc.frames, 10, 2)), nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		for i, want := range tc.statuses {
			if have := result.FrameReceipts[i].Status; have != want {
				t.Errorf("%s: frame %d status %d, want %d", tc.name, i, have, want)
			}
		}
		if code := sdb.GetCode(tc.account); !bytes.Equal(code, tc.code) {
			t.Errorf("%s: code %x, want %x", tc.name, code, tc.code)
		}
		if written := sdb.GetState(tc.account, slot) == slot; written != tc.written {
			t.Errorf("%s: delegate ran %v, want %v", tc.name, written, tc.written)
		}
	}
}
