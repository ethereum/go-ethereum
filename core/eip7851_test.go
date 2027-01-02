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
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

// bogota2Config returns the Amsterdam test config with Bogota2 active from genesis.
func bogota2Config() *params.ChainConfig {
	cfg := balChainConfig()
	cfg.Bogota2Time = new(uint64)
	return cfg
}

// apply7851 applies tx on a Bogota2 EVM with fees disabled. Tracing hooks see the
// state through the hooked StateDB, like block processing does.
func apply7851(t *testing.T, sdb *state.StateDB, tx *types.Transaction, hooks *tracing.Hooks) (*ExecutionResult, error) {
	t.Helper()
	cfg := bogota2Config()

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
		{"EIP-7851 before Bogota2", forkTime - 1, types.AddressToEIP7851Delegation(target), false},
		{"EIP-7851 at Bogota2", forkTime, types.AddressToEIP7851Delegation(target), true},
		{"EIP-7702 before Bogota2", forkTime - 1, types.AddressToEIP7702Delegation(target), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newBALTestEnv(types.GenesisAlloc{
				account: {Code: tc.code},
				target:  {Code: []byte{byte(vm.STOP)}},
			})
			env.cfg.BogotaTime = new(uint64)
			env.cfg.Bogota2Time = new(uint64)
			*env.cfg.Bogota2Time = forkTime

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
	env.cfg.Bogota2Time = new(uint64)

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

func TestEIP7851Initcode(t *testing.T) {
	var (
		created = crypto.CreateAddress(senderAddr, 0)
		x       = common.HexToAddress("0xc0de")
		y       = common.HexToAddress("0xbeef")
		setX    = common.HexToAddress("0xa1")
		setY    = common.HexToAddress("0xa2")
		revertY = common.HexToAddress("0xa3")
		account = common.HexToAddress("0x1001")
		indX    = types.AddressToEIP7851Delegation(x)
		indY    = types.AddressToEIP7851Delegation(y)
		code    = []byte{byte(vm.STOP)}
	)
	alloc := senderAlloc(types.GenesisAlloc{
		setX:    {Code: program.New().Push(x).Op(vm.SETSELFDELEGATE).Bytes()},
		setY:    {Code: program.New().Push(y).Op(vm.SETSELFDELEGATE).Bytes()},
		revertY: {Code: program.New().DelegateCall(nil, setY, 0, 0, 0, 0).Push0().Push0().Op(vm.REVERT).Bytes()},
		account: {Code: types.AddressToEIP7702Delegation(setY)},
	})

	// In the diagrams, CREATE A denotes the transaction creating A.
	// X and Y are the delegation targets set by setX and setY.

	// Only the new account's delegation is deposited as part of creation.
	//
	// CREATE A
	// └── A.initcode
	//     ├── CALL account (runs setY)
	//     │   └── SETSELFDELEGATE(Y)     pending[account] = Y
	//     ├── SETSELFDELEGATE(X)         pending[A] = X, end initcode
	//     └── INVALID                    unreachable
	t.Run("creation transaction", func(t *testing.T) {
		var (
			changes  []common.Address
			sdb      = mkState(alloc)
			initcode = program.New().
				// CALL follows account's delegation to setY, which schedules
				// a switch to y for account and returns to initcode.
				Call(nil, account, 0, 0, 0, 0, 0).

				// Schedule x for the new account and end initcode with empty output.
				Push(x).Op(vm.SETSELFDELEGATE).

				// Fail if initcode continues.
				Op(vm.INVALID).Bytes()
		)
		hooks := &tracing.Hooks{
			OnCodeChangeV2: func(addr common.Address, _ common.Hash, _ []byte, _ common.Hash, code []byte, reason tracing.CodeChangeReason) {
				changes = append(changes, addr)
				if addr == created && (reason != tracing.CodeChangeContractCreation || !bytes.Equal(code, indX)) {
					t.Errorf("creation code change %x, reason %v", code, reason)
				}
				if addr == account && (reason != tracing.CodeChangeSetSelfDelegate || !bytes.Equal(code, indY)) {
					t.Errorf("redelegation code change %x, reason %v", code, reason)
				}
			},
		}
		res, err := apply7851(t, sdb, createTx(0, 500_000, initcode), hooks)
		if err != nil {
			t.Fatal(err)
		}
		if res.Err != nil {
			t.Fatal(res.Err)
		}
		// Although account requested y first, creation deposits the new account's
		// delegation to x before the top-level frame applies the pending switch to y.
		if len(changes) != 2 || changes[0] != created || changes[1] != account {
			t.Fatalf("code changes %x, want %x followed by %x", changes, created, account)
		}
	})

	for _, tc := range []struct {
		name     string
		initcode []byte
		wantCode []byte
		wantErr  error
	}{
		// The helper's delegation is still pending. EXTCODESIZE must give
		// RETURN a zero length so it doesn't conflict with the deposit.
		//
		// CREATE A
		// └── A.initcode
		//     ├── DELEGATECALL setX
		//     │   └── SETSELFDELEGATE(X)     pending[A] = X
		//     ├── EXTCODESIZE(A)             0
		//     └── RETURN(0, 0)               deposit indX
		{
			name: "delegatecall",
			initcode: program.New().DelegateCall(nil, setX, 0, 0, 0, 0).
				Op(vm.ADDRESS, vm.EXTCODESIZE).Push0().Op(vm.RETURN).Bytes(),
			wantCode: indX,
		},

		// CALLCODE also preserves the constructor's account context.
		//
		// CREATE A
		// └── A.initcode
		//     └── CALLCODE setX
		//         └── SETSELFDELEGATE(X)     pending[A] = X
		{
			name:     "callcode",
			initcode: program.New().CallCode(nil, setX, 0, 0, 0, 0, 0).Bytes(),
			wantCode: indX,
		},

		// CALL runs in the helper's own account. Its zero success bit deploys STOP.
		//
		// CREATE A
		// └── A.initcode
		//     ├── CALL setX                  returns 0
		//     │   └── SETSELFDELEGATE(X)     fails because setX has no delegation
		//     ├── MSTORE(0, 0)
		//     └── RETURN(31, 1)              0x00 (STOP)
		{
			name:     "call to an undelegated account",
			initcode: program.New().Call(nil, setX, 0, 0, 0, 0, 0).Push0().Op(vm.MSTORE).Return(31, 1).Bytes(),
			wantCode: code,
		},

		// The last successful write wins, even when a later call reverts.
		//
		// CREATE A
		// └── A.initcode
		//     ├── DELEGATECALL setY
		//     │   └── SETSELFDELEGATE(Y)         pending[A] = Y
		//     ├── DELEGATECALL setX
		//     │   └── SETSELFDELEGATE(X)         pending[A] = X
		//     └── DELEGATECALL revertY
		//         ├── DELEGATECALL setY
		//         │   └── SETSELFDELEGATE(Y)     pending[A] = Y
		//         └── REVERT                     restore pending[A] = X
		{
			name: "overwrite and revert",
			initcode: program.New().DelegateCall(nil, setY, 0, 0, 0, 0).
				DelegateCall(nil, setX, 0, 0, 0, 0).
				DelegateCall(nil, revertY, 0, 0, 0, 0).Bytes(),
			wantCode: indX,
		},

		// A reverted delegation leaves initcode free to return ordinary code.
		//
		// CREATE A
		// └── A.initcode
		//     ├── DELEGATECALL revertY
		//     │   ├── DELEGATECALL setY
		//     │   │   └── SETSELFDELEGATE(Y)     pending[A] = Y
		//     │   └── REVERT                     clear pending[A]
		//     └── RETURN 0x00                    deploy STOP
		{
			name:     "revert only delegation",
			initcode: program.New().DelegateCall(nil, revertY, 0, 0, 0, 0).ReturnData(code).Bytes(),
			wantCode: code,
		},

		// A pending delegation and a non-empty return cannot coexist.
		//
		// CREATE A
		// └── A.initcode
		//     ├── DELEGATECALL setX
		//     │   └── SETSELFDELEGATE(X)     pending[A] = X
		//     ├── SSTORE(1, 1)
		//     └── RETURN 0x00                creation fails and rolls back both writes
		{
			name:     "conflicting runtime code",
			initcode: program.New().DelegateCall(nil, setX, 0, 0, 0, 0).Sstore(1, 1).ReturnData(code).Bytes(),
			wantErr:  vm.ErrInvalidCode,
		},

		// A zero target still halts initcode.
		//
		// CREATE A
		// └── A.initcode
		//     └── SETSELFDELEGATE(0)         ErrSelfDelegateZeroTarget
		{
			name:     "zero target",
			initcode: program.New().Push0().Op(vm.SETSELFDELEGATE).Bytes(),
			wantErr:  vm.ErrSelfDelegateZeroTarget,
		},

		// EIP-3541 still rejects an indicator returned directly.
		//
		// CREATE A
		// └── A.initcode
		//     └── RETURN 0xef0101 || X       ErrInvalidCode
		{
			name:     "return raw indicator",
			initcode: program.New().ReturnData(indX).Bytes(),
			wantErr:  vm.ErrInvalidCode,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sdb := mkState(alloc)
			res, err := apply7851(t, sdb, createTx(0, 500_000, tc.initcode), nil)
			if err != nil {
				t.Fatal(err)
			}
			if !errors.Is(res.Err, tc.wantErr) {
				t.Fatalf("execution error %v, want %v", res.Err, tc.wantErr)
			}
			if got := sdb.GetPendingDelegation(created); got != (common.Address{}) {
				t.Errorf("pending delegation to %x after creation", got)
			}
			if tc.wantErr != nil && sdb.Exist(created) {
				t.Error("failed creation left an account behind")
			}
			if got := sdb.GetCode(created); !bytes.Equal(got, tc.wantCode) {
				t.Errorf("deployed code %x, want %x", got, tc.wantCode)
			}
		})
	}
}

// TestEIP7851InitcodeNestedCreate checks that a new delegate runs immediately,
// but its own redelegation is deferred until the end of the transaction.
func TestEIP7851InitcodeNestedCreate(t *testing.T) {
	var (
		factory  = crypto.CreateAddress(senderAddr, 0)
		x        = common.HexToAddress("0xc0de")
		y        = common.HexToAddress("0xbeef")
		salt     = common.HexToHash("0x1234")
		indX     = types.AddressToEIP7851Delegation(x)
		indY     = types.AddressToEIP7851Delegation(y)
		initcode = program.New().Sstore(1, 0x42).Push(x).Op(vm.SETSELFDELEGATE).Bytes()
		delegate = program.New().Push(1).Op(vm.SLOAD).Push(2).Op(vm.SSTORE).Push(y).Op(vm.SETSELFDELEGATE).Bytes()
	)
	for _, tc := range []struct {
		name   string
		create *program.Program
		child  common.Address
	}{
		// CREATE uses the factory's initial nonce.
		//
		// CREATE factory
		// └── factory.initcode
		//     ├── CREATE child (nonce 1)
		//     │   ├── SSTORE(1, 0x42)
		//     │   └── SETSELFDELEGATE(X)         child deposits indX
		//     ├── CALL child (runs X)
		//     │   ├── SSTORE(2, SLOAD(1))        copy 0x42
		//     │   └── SETSELFDELEGATE(Y)         pending[child] = Y
		//     ├── SSTORE(0, EXTCODEHASH(child))  still keccak256(indX)
		//     └── SETSELFDELEGATE(X)             factory deposits indX
		{
			name:   "CREATE",
			create: program.New().Mstore(initcode, 0).Push(len(initcode)).Push0().Push0().Op(vm.CREATE),
			child:  crypto.CreateAddress(factory, 1),
		},

		// CREATE2 uses the original initcode to derive the address.
		//
		// CREATE factory
		// └── factory.initcode
		//     ├── CREATE2 child (salt, keccak256(initcode))
		//     │   ├── SSTORE(1, 0x42)
		//     │   └── SETSELFDELEGATE(X)         child deposits indX
		//     ├── CALL child (runs X)
		//     │   ├── SSTORE(2, SLOAD(1))        copy 0x42
		//     │   └── SETSELFDELEGATE(Y)         pending[child] = Y
		//     ├── SSTORE(0, EXTCODEHASH(child))  still keccak256(indX)
		//     └── SETSELFDELEGATE(X)             factory deposits indX
		{
			name:   "CREATE2",
			create: program.New().Create2(initcode, salt),
			child:  crypto.CreateAddress2(factory, salt, crypto.Keccak256(initcode)),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Call the child, record its code hash, then delegate the factory itself.
			var (
				sdb         = mkState(senderAlloc(types.GenesisAlloc{x: {Code: delegate}}))
				constructor = tc.create.Call(nil, tc.child, 0, 0, 0, 0, 0).
						Op(vm.POP, vm.EXTCODEHASH).Push0().Op(vm.SSTORE).
						Push(x).Op(vm.SETSELFDELEGATE).Bytes()
			)
			res, err := apply7851(t, sdb, createTx(0, 2_000_000, constructor), nil)
			if err != nil {
				t.Fatal(err)
			}
			if res.Err != nil {
				t.Fatal(res.Err)
			}
			if got := sdb.GetState(tc.child, common.Hash{31: 2}); got != (common.Hash{31: 0x42}) {
				t.Errorf("delegate copied %x from initcode storage, want 0x42", got)
			}
			if got, want := sdb.GetState(factory, common.Hash{}), crypto.Keccak256Hash(indX); got != want {
				t.Errorf("child code hash during creation %x, want %x", got, want)
			}
			if got := sdb.GetCode(tc.child); !bytes.Equal(got, indY) {
				t.Errorf("child code %x, want %x", got, indY)
			}
			if got := sdb.GetCode(factory); !bytes.Equal(got, indX) {
				t.Errorf("factory code %x, want %x", got, indX)
			}
		})
	}
}
