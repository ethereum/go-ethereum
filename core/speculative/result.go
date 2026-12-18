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

// Package speculative records the execution of a transaction on a state that
// may still change before the transaction is committed: what the execution
// read, with the values it read, and the final values of what it changed.
// Where every value it read is still there in the state the transaction is
// committed on, the execution is the one a sequential execution would make,
// and those values can be applied without executing the transaction again.
package speculative

import (
	"encoding/binary"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// Field selects one part of an account.
type Field uint8

const (
	Exists  Field = iota // whether the account exists
	Balance              // the balance
	Nonce                // the nonce
	Code                 // the code hash
	Storage              // the storage slot named by Key.Slot

	// Destructed marks the deletion of an account: its storage reads as empty
	// after the transaction that writes it. It is written, never read.
	Destructed
)

// Key names one piece of state.
type Key struct {
	Addr  common.Address
	Field Field
	Slot  common.Hash // storage only
}

// Value is the value of a field in 32 bytes: a flag in its last byte, a nonce
// in its last eight, a balance or a hash in all of them.
type Value [32]byte

// BoolValue returns the value of a flag.
func BoolValue(b bool) Value {
	var v Value
	if b {
		v[31] = 1
	}
	return v
}

// NonceValue returns the value of a nonce.
func NonceValue(n uint64) Value {
	var v Value
	binary.BigEndian.PutUint64(v[24:], n)
	return v
}

// HashValue returns the value of a code hash or a storage slot.
func HashValue(h common.Hash) Value {
	return Value(h)
}

// BalanceValue returns the value of a balance.
func BalanceValue(b *uint256.Int) Value {
	return Value(b.Bytes32())
}

// Bool returns the flag v holds.
func (v Value) Bool() bool { return v[31] != 0 }

// Nonce returns the nonce v holds.
func (v Value) Nonce() uint64 { return binary.BigEndian.Uint64(v[24:]) }

// Hash returns the hash v holds.
func (v Value) Hash() common.Hash { return common.Hash(v) }

// Balance returns the balance v holds.
func (v Value) Balance() *uint256.Int { return new(uint256.Int).SetBytes32(v[:]) }

// Result is a transaction's execution as a Recorder records it. It holds as
// long as every value the execution read is unchanged (Stale), and is then
// committed by Apply instead of executing the transaction again.
type Result struct {
	// Receipt is the receipt of the execution. Its cumulative gas, log
	// indices and position in the block are those of the executing state.
	Receipt *types.Receipt

	// AccessList holds the transaction's EIP-7928 entries, nil before
	// Amsterdam.
	AccessList *bal.ConstructionBlockAccessList

	// ExecutionGas and StateGas are the transaction's contributions to the
	// block's two gas dimensions (EIP-8037), zero before Amsterdam.
	ExecutionGas uint64
	StateGas     uint64

	reads  map[Key]Value // values the execution read
	writes map[Key]Value // final values of what it changed
	codes  map[common.Hash][]byte

	// Balance changes that don't depend on the balance they change are kept
	// apart and applied additively: the fee recipient's credit, and the
	// deltas of the accounts whose balance the execution changed but never
	// read exactly. The minimum balances are what the execution needed of
	// the accounts' balances before the transaction instead.
	fee        *uint256.Int
	deltas     map[common.Address]*big.Int
	minBalance map[common.Address]*uint256.Int

	shared bool // applied by several blocks (Share)
}

// Share marks the result as one that several blocks apply, also at once:
// Apply then leaves its access list as it is. It must precede the result's
// first Apply.
func (r *Result) Share() { r.shared = true }

// Writes returns the final values of what the execution changed, which must
// not be modified. Balances changed additively (Deltas) and the fee
// recipient's credit aren't among them.
func (r *Result) Writes() map[Key]Value {
	return r.writes
}

// Codes returns the code the execution deployed, by code hash, which must not
// be modified.
func (r *Result) Codes() map[common.Hash][]byte {
	return r.codes
}

// Deltas returns, by account, the balance changes the execution makes
// additively, which must not be modified. The fee recipient's credit isn't
// among them.
func (r *Result) Deltas() map[common.Address]*big.Int {
	return r.deltas
}

// Stale reports whether the execution would have gone differently on sdb: a
// value it read differs there, or a balance it needed isn't.
func (r *Result) Stale(sdb *state.StateDB) bool {
	for k, v := range r.reads {
		if current(sdb, k) != v {
			return true
		}
	}
	for addr, need := range r.minBalance {
		if sdb.GetBalance(addr).Lt(need) {
			return true
		}
	}
	return false
}

// current returns what reading k on sdb returns.
func current(sdb *state.StateDB, k Key) Value {
	switch k.Field {
	case Exists:
		return BoolValue(sdb.Exist(k.Addr))
	case Balance:
		return BalanceValue(sdb.GetBalance(k.Addr))
	case Nonce:
		return NonceValue(sdb.GetNonce(k.Addr))
	case Code:
		if !sdb.Exist(k.Addr) {
			return HashValue(types.EmptyCodeHash)
		}
		return HashValue(sdb.GetCodeHash(k.Addr))
	case Storage:
		return HashValue(sdb.GetState(k.Addr, k.Slot))
	}
	return Value{}
}

// Apply commits the execution to sdb, whose transaction context must be the
// transaction's, and finalises the transaction. It returns the transaction's
// access-list entries as the block records them, nil before Amsterdam. A
// result holds only where it isn't stale. Apply changes the access list of a
// result that isn't shared (Share), so such a result is applied once; it
// changes nothing else.
func (r *Result) Apply(sdb *state.StateDB, coinbase common.Address, rules params.Rules) *bal.ConstructionBlockAccessList {
	for k, v := range r.writes {
		if exists, ok := r.writes[Key{Addr: k.Addr, Field: Exists}]; ok && !exists.Bool() {
			// The execution left no account: its deletion stands for all its
			// keys. SelfDestruct only marks it, so zero the balance sdb
			// holds, or finalisation keeps the account with it (EIP-8246).
			if k.Field == Exists {
				if sdb.Exist(k.Addr) {
					sdb.SetBalance(k.Addr, new(uint256.Int), tracing.BalanceChangeUnspecified)
				}
				sdb.SelfDestruct(k.Addr)
			}
			continue
		}
		switch k.Field {
		case Balance:
			sdb.SetBalance(k.Addr, v.Balance(), tracing.BalanceChangeUnspecified)
		case Nonce:
			sdb.SetNonce(k.Addr, v.Nonce(), tracing.NonceChangeUnspecified)
		case Code:
			sdb.SetCode(k.Addr, r.codes[v.Hash()], tracing.CodeChangeUnspecified)
		case Storage:
			sdb.SetState(k.Addr, k.Slot, v.Hash())
		}
	}
	if r.fee != nil {
		sdb.AddBalance(coinbase, r.fee, tracing.BalanceIncreaseRewardTransactionFee)
	}
	for addr, d := range r.deltas {
		if d.Sign() > 0 {
			sdb.AddBalance(addr, uint256.MustFromBig(d), tracing.BalanceChangeUnspecified)
		} else {
			sdb.SubBalance(addr, uint256.MustFromBig(new(big.Int).Neg(d)), tracing.BalanceChangeUnspecified)
		}
	}
	if r.Receipt != nil {
		for _, l := range r.Receipt.Logs {
			cp := *l
			sdb.AddLog(&cp)
		}
	}
	sdb.Finalise(rules)
	return r.accessList(sdb, coinbase)
}

// accessList returns r's access-list entries for the transaction at sdb's
// index, after Apply. The execution recorded them under its own index, and the
// balances it changed additively, the fee recipient's and the deltas', as they
// were in its state: they go in under sdb's index, with those balances as sdb
// holds them now.
func (r *Result) accessList(sdb *state.StateDB, coinbase common.Address) *bal.ConstructionBlockAccessList {
	if r.AccessList == nil {
		return nil
	}
	index := uint32(sdb.TxIndex() + 1)
	list := r.AccessList
	if r.shared {
		list = list.Copy()
	}
	for _, acc := range list.Accounts {
		for _, writes := range acc.StorageWrites {
			reIndex(writes, index)
		}
		reIndex(acc.BalanceChanges, index)
		reIndex(acc.NonceChanges, index)
		reIndex(acc.CodeChange, index)
	}
	set := func(addr common.Address) {
		if acc := list.Accounts[addr]; acc != nil && len(acc.BalanceChanges) > 0 {
			acc.BalanceChanges[index] = sdb.GetBalance(addr).Clone()
		}
	}
	if r.fee != nil {
		set(coinbase)
	}
	for addr := range r.deltas {
		set(addr)
	}
	return list
}

// reIndex moves the entries of one transaction's change map to index.
func reIndex[V any](changes map[uint32]V, index uint32) {
	for from, v := range changes {
		if from != index {
			delete(changes, from)
			changes[index] = v
		}
	}
}
