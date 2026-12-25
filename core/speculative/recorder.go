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

package speculative

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// Recorder is a vm.StateDB that records what an execution on its StateDB reads
// and writes, for a Result.
//
// Every piece of state the execution reads or writes counts as a read, with
// the value it had before the transaction: a write reverted later leaves the
// value it found. Balances are the exception. A balance the execution changes
// without reading it exactly, such as the recipient's of a transfer, is a
// delta applied additively, and a transfer's guard or the gas purchase only
// needs a minimum balance. So transactions that pay the same account don't
// depend on each other.
type Recorder struct {
	*state.StateDB
	reader   state.Reader
	coinbase common.Address
	readKeys map[Key]struct{}
	written  map[Key]struct{}

	changed    map[common.Address]bool         // balances changed by AddBalance or SubBalance
	observed   map[common.Address]bool         // balances read exactly
	minBalance map[common.Address]*uint256.Int // balances required before the transaction

	// The gas purchase reads the sender's balance only to check that it
	// covers the most the transaction can cost, before the EVM is prepared.
	// That is a requirement too.
	sender   common.Address
	upfront  *uint256.Int
	prepared bool
}

var _ vm.StateDB = (*Recorder)(nil)

// NewRecorder returns a Recorder of executions on sdb, paying their fees to
// coinbase. The reader must be sdb's, and must serve a piece of state the same
// value every time it is asked.
func NewRecorder(sdb *state.StateDB, reader state.Reader, coinbase common.Address) *Recorder {
	return &Recorder{
		StateDB:    sdb,
		reader:     reader,
		coinbase:   coinbase,
		readKeys:   make(map[Key]struct{}),
		written:    make(map[Key]struct{}),
		changed:    make(map[common.Address]bool),
		observed:   make(map[common.Address]bool),
		minBalance: make(map[common.Address]*uint256.Int),
	}
}

// SetSender declares the sender of the transaction to be executed, and the
// balance its gas purchase requires (UpfrontCost), nil if unknown.
func (r *Recorder) SetSender(sender common.Address, upfront *uint256.Int) {
	r.sender, r.upfront = sender, upfront
}

// UpfrontCost returns the balance buying gas for tx requires of its sender, as
// the state transition computes it, or nil if it overflows.
func UpfrontCost(tx *types.Transaction) *uint256.Int {
	need, overflow := uint256.FromBig(tx.Cost())
	if overflow {
		return nil
	}
	return need
}

func (r *Recorder) read(addr common.Address, fields ...Field) {
	for _, f := range fields {
		r.readKeys[Key{Addr: addr, Field: f}] = struct{}{}
	}
}

// write marks fields as written. A write also depends on the value before,
// since a reverted write leaves exactly that.
func (r *Recorder) write(addr common.Address, fields ...Field) {
	for _, f := range fields {
		r.readKeys[Key{Addr: addr, Field: f}] = struct{}{}
		r.written[Key{Addr: addr, Field: f}] = struct{}{}
	}
}

// readAll marks every field of addr as read: whether an account survives
// finalisation depends on all of them.
func (r *Recorder) readAll(addr common.Address) {
	r.read(addr, Exists, Balance, Nonce, Code)
}

func (r *Recorder) CreateAccount(addr common.Address) {
	r.write(addr, Exists, Balance, Nonce, Code)
	r.StateDB.CreateAccount(addr)
}

func (r *Recorder) SubBalance(addr common.Address, amount *uint256.Int, reason tracing.BalanceChangeReason) uint256.Int {
	r.changeBalance(addr, amount)
	return r.StateDB.SubBalance(addr, amount, reason)
}

func (r *Recorder) AddBalance(addr common.Address, amount *uint256.Int, reason tracing.BalanceChangeReason) uint256.Int {
	// Credits to the fee recipient commute: they are applied additively,
	// whatever its balance.
	if addr != r.coinbase || amount.IsZero() {
		r.changeBalance(addr, amount)
	}
	return r.StateDB.AddBalance(addr, amount, reason)
}

// changeBalance records a balance change. A zero credit only touches the
// account, which deletes it if it is empty, and a zero debit is recorded the
// same way though it touches nothing. For an account with a nonce or code,
// which is never empty, that depends on those alone, and for one with a
// balance on keeping it (funded). Any other change is a delta unless the
// balance gets read exactly.
func (r *Recorder) changeBalance(addr common.Address, amount *uint256.Int) {
	if amount.IsZero() {
		r.read(addr, Exists, Nonce, Code)
		if r.mayBeEmpty(addr) && !r.funded(addr) {
			r.readAll(addr)
			r.write(addr, Exists, Balance)
		}
		return
	}
	r.write(addr, Exists)
	r.changed[addr] = true
}

// mayBeEmpty reports whether addr has neither a nonce nor code, so that its
// balance decides whether it is empty.
func (r *Recorder) mayBeEmpty(addr common.Address) bool {
	hash := r.StateDB.GetCodeHash(addr)
	return r.StateDB.GetNonce(addr) == 0 && (hash == common.Hash{} || hash == types.EmptyCodeHash)
}

// funded reports whether addr's balance isn't zero, recorded as a requirement
// of one wei rather than a read, so that credits to it don't conflict.
func (r *Recorder) funded(addr common.Address) bool {
	return !r.StateDB.GetBalance(addr).IsZero() && r.require(addr, uint256.NewInt(1))
}

func (r *Recorder) GetBalance(addr common.Address) *uint256.Int {
	if !r.prepared && r.upfront != nil && addr == r.sender {
		if current := r.StateDB.GetBalance(addr); !current.Lt(r.upfront) && r.require(addr, r.upfront) {
			return current
		}
	}
	r.read(addr, Exists, Balance)
	r.observed[addr] = true
	return r.StateDB.GetBalance(addr)
}

// CanTransfer is the EVM's transfer guard (vm.BlockContext.CanTransfer).
// Instead of reading the balance, it records the balance the account needs
// before the transaction for the guard to pass, given the transaction's own
// changes so far. A guard that fails reads the balance exactly.
func (r *Recorder) CanTransfer(_ vm.StateDB, addr common.Address, amount *uint256.Int) bool {
	current := r.StateDB.GetBalance(addr)
	if current.Lt(amount) {
		r.GetBalance(addr)
		return false
	}
	if !r.require(addr, amount) {
		r.GetBalance(addr)
	}
	return true
}

// require records that addr's balance, as the transaction changed it so far,
// covers amount, as the balance it needs before the transaction. It reports
// false if it could not, and the caller must read the balance instead.
func (r *Recorder) require(addr common.Address, amount *uint256.Int) bool {
	current := r.StateDB.GetBalance(addr)
	initial, err := r.initial(Key{Addr: addr, Field: Balance})
	if err != nil {
		return false
	}
	// the initial balance that makes the guard pass:
	// amount + initial - current
	required := new(big.Int).Add(amount.ToBig(), initial.Balance().ToBig())
	required.Sub(required, current.ToBig())
	if required.Sign() <= 0 {
		return true
	}
	need, overflow := uint256.FromBig(required)
	if overflow {
		return false
	}
	if prev := r.minBalance[addr]; prev == nil || prev.Lt(need) {
		r.minBalance[addr] = need
	}
	return true
}

// Prepare marks the end of the gas purchase: from here on, the sender's
// balance is read like any other.
func (r *Recorder) Prepare(rules params.Rules, sender, coinbase common.Address, dest *common.Address, precompiles []common.Address, txAccesses types.AccessList) {
	r.prepared = true
	r.StateDB.Prepare(rules, sender, coinbase, dest, precompiles, txAccesses)
}

func (r *Recorder) GetNonce(addr common.Address) uint64 {
	r.read(addr, Exists, Nonce)
	return r.StateDB.GetNonce(addr)
}

func (r *Recorder) SetNonce(addr common.Address, n uint64, reason tracing.NonceChangeReason) {
	r.write(addr, Exists, Nonce)
	r.StateDB.SetNonce(addr, n, reason)
}

func (r *Recorder) GetCodeHash(addr common.Address) common.Hash {
	r.read(addr, Exists, Code)
	return r.StateDB.GetCodeHash(addr)
}

func (r *Recorder) GetCode(addr common.Address) []byte {
	r.read(addr, Exists, Code)
	return r.StateDB.GetCode(addr)
}

func (r *Recorder) GetCodeSize(addr common.Address) int {
	r.read(addr, Exists, Code)
	return r.StateDB.GetCodeSize(addr)
}

func (r *Recorder) SetCode(addr common.Address, c []byte, reason tracing.CodeChangeReason) []byte {
	r.write(addr, Exists, Code)
	return r.StateDB.SetCode(addr, c, reason)
}

// SetPendingDelegation records the write of addr's code that the delegation
// becomes when the top-level frame ends (EIP-7851): ApplyPendingDelegations
// writes it through the StateDB's own SetCode.
func (r *Recorder) SetPendingDelegation(addr, target common.Address) {
	r.write(addr, Exists, Code)
	r.StateDB.SetPendingDelegation(addr, target)
}

func (r *Recorder) GetState(addr common.Address, slot common.Hash) common.Hash {
	r.readKeys[Key{Addr: addr, Field: Storage, Slot: slot}] = struct{}{}
	return r.StateDB.GetState(addr, slot)
}

func (r *Recorder) GetStateAndCommittedState(addr common.Address, slot common.Hash) (common.Hash, common.Hash) {
	r.readKeys[Key{Addr: addr, Field: Storage, Slot: slot}] = struct{}{}
	return r.StateDB.GetStateAndCommittedState(addr, slot)
}

func (r *Recorder) SetState(addr common.Address, slot, val common.Hash) common.Hash {
	k := Key{Addr: addr, Field: Storage, Slot: slot}
	r.readKeys[k] = struct{}{}
	r.written[k] = struct{}{}
	return r.StateDB.SetState(addr, slot, val)
}

func (r *Recorder) SelfDestruct(addr common.Address) {
	r.write(addr, Exists, Balance, Nonce, Code)
	r.StateDB.SelfDestruct(addr)
}

func (r *Recorder) Exist(addr common.Address) bool {
	r.read(addr, Exists)
	return r.StateDB.Exist(addr)
}

// Empty reads the balance only if the account may be empty: one with code or
// a nonce never is, and one with a balance only has to keep it (funded). Every
// call carrying value asks this of its target, and so does, under Amsterdam,
// every transaction carrying value of its recipient (EIP-2780).
func (r *Recorder) Empty(addr common.Address) bool {
	r.read(addr, Exists, Nonce, Code)
	if r.mayBeEmpty(addr) && !r.funded(addr) {
		r.read(addr, Balance)
	}
	return r.StateDB.Empty(addr)
}

// initial returns the value k had before the transaction, as the reader
// serves it.
func (r *Recorder) initial(k Key) (Value, error) {
	if k.Field == Storage {
		v, err := r.reader.Storage(k.Addr, k.Slot)
		return HashValue(v), err
	}
	acct, err := r.reader.Account(k.Addr)
	if err != nil {
		return Value{}, err
	}
	switch k.Field {
	case Exists:
		return BoolValue(acct != nil), nil
	case Code:
		if acct == nil {
			return HashValue(types.EmptyCodeHash), nil
		}
		return HashValue(common.BytesToHash(acct.CodeHash)), nil
	}
	if acct == nil {
		return Value{}, nil
	}
	switch k.Field {
	case Balance:
		return BalanceValue(acct.Balance), nil
	case Nonce:
		return NonceValue(acct.Nonce), nil
	}
	return Value{}, nil
}

// reads returns the values before the transaction of everything the
// execution read.
func (r *Recorder) reads() (map[Key]Value, error) {
	reads := make(map[Key]Value, len(r.readKeys))
	for k := range r.readKeys {
		v, err := r.initial(k)
		if err != nil {
			return nil, err
		}
		reads[k] = v
	}
	return reads, nil
}

// settleBalances returns the accounts whose balance change is applied as a
// delta. The others get an exact write: those whose balance the execution
// read, wrote exactly, or left deleted. A minimum balance is dropped where an
// exact read of the balance covers it.
func (r *Recorder) settleBalances() map[common.Address]bool {
	deltas := make(map[common.Address]bool)
	for addr := range r.changed {
		_, exact := r.written[Key{Addr: addr, Field: Balance}]
		if exact || r.observed[addr] || !r.StateDB.Exist(addr) {
			r.write(addr, Exists, Balance)
			continue
		}
		deltas[addr] = true
	}
	for addr := range r.minBalance {
		if _, read := r.readKeys[Key{Addr: addr, Field: Balance}]; read && !deltas[addr] {
			delete(r.minBalance, addr)
		}
	}
	return deltas
}

// Result returns what the execution read and changed, once its transaction
// was finalised. The caller adds the receipt, the access list and the gas.
func (r *Recorder) Result() (*Result, error) {
	deltas := r.settleBalances()
	reads, err := r.reads()
	if err != nil {
		return nil, err
	}
	res := &Result{
		reads:  reads,
		writes: make(map[Key]Value, len(r.written)),
		codes:  make(map[common.Hash][]byte),
	}
	deleted := make(map[common.Address]bool)
	for k := range r.written {
		if !r.StateDB.Exist(k.Addr) {
			deleted[k.Addr] = true
			continue
		}
		// An unchanged value isn't written: setting it touches the account.
		if v := r.final(k, res.codes); v != reads[k] {
			res.writes[k] = v
		}
	}
	for addr := range deleted {
		res.writes[Key{Addr: addr, Field: Exists}] = BoolValue(false)
		res.writes[Key{Addr: addr, Field: Balance}] = Value{}
		res.writes[Key{Addr: addr, Field: Nonce}] = Value{}
		res.writes[Key{Addr: addr, Field: Code}] = HashValue(types.EmptyCodeHash)
		res.writes[Key{Addr: addr, Field: Destructed}] = Value{}
	}
	// The fee recipient's credit is its net balance change, which leaves out
	// a credit in a call that reverted. If its balance is exact or a delta,
	// that covers it.
	if _, exact := r.written[Key{Addr: r.coinbase, Field: Balance}]; !exact && !deltas[r.coinbase] {
		initial, err := r.initial(Key{Addr: r.coinbase, Field: Balance})
		if err != nil {
			return nil, err
		}
		if fee := new(uint256.Int).Sub(r.StateDB.GetBalance(r.coinbase), initial.Balance()); !fee.IsZero() {
			res.fee = fee
		}
	}
	for addr := range deltas {
		initial, err := r.initial(Key{Addr: addr, Field: Balance})
		if err != nil {
			return nil, err
		}
		d := new(big.Int).Sub(r.StateDB.GetBalance(addr).ToBig(), initial.Balance().ToBig())
		if d.Sign() == 0 {
			continue
		}
		if res.deltas == nil {
			res.deltas = make(map[common.Address]*big.Int)
		}
		res.deltas[addr] = d
	}
	if len(r.minBalance) > 0 {
		res.minBalance = r.minBalance
	}
	return res, nil
}

// final returns the value of k after finalisation, registering new code.
func (r *Recorder) final(k Key, codes map[common.Hash][]byte) Value {
	sdb := r.StateDB
	switch k.Field {
	case Exists:
		return BoolValue(true)
	case Balance:
		return BalanceValue(sdb.GetBalance(k.Addr))
	case Nonce:
		return NonceValue(sdb.GetNonce(k.Addr))
	case Code:
		hash := sdb.GetCodeHash(k.Addr)
		if hash != types.EmptyCodeHash {
			codes[hash] = sdb.GetCode(k.Addr)
		}
		return HashValue(hash)
	case Storage:
		return HashValue(sdb.GetState(k.Addr, k.Slot))
	}
	return Value{}
}
