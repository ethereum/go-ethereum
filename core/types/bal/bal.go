// Copyright 2025 The go-ethereum Authors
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

package bal

import (
	"bytes"
	"maps"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
)

// ConstructionAccountAccess contains post-block account state for mutations as well as
// all storage keys that were read during execution. It is used when building block
// access list during execution.
type ConstructionAccountAccess struct {
	// StorageWrites is the post-state values of an account's storage slots
	// that were modified in a block, keyed by the slot key and the tx index
	// where the modification occurred.
	StorageWrites map[common.Hash]map[uint32]common.Hash `json:"storageWrites,omitempty"`

	// StorageReads is the set of slot keys that were accessed during block
	// execution.
	//
	// Storage slots which are both read and written (with changed values)
	// appear only in StorageWrites.
	StorageReads map[common.Hash]struct{} `json:"storageReads,omitempty"`

	// BalanceChanges contains the post-transaction balances of an account,
	// keyed by transaction indices where it was changed.
	BalanceChanges map[uint32]*uint256.Int `json:"balanceChanges,omitempty"`

	// NonceChanges contains the post-state nonce values of an account keyed
	// by tx index.
	NonceChanges map[uint32]uint64 `json:"nonceChanges,omitempty"`

	// CodeChange contains the post-state contract code of an account keyed
	// by tx index.
	CodeChange map[uint32][]byte `json:"codeChange,omitempty"`

	// Pre-index baseline values for netting multiple commits that share a
	// single block access index (e.g. pre/post-execution system calls).
	storagePrior map[common.Hash]map[uint32]common.Hash
	balancePrior map[uint32]*uint256.Int
	noncePrior   map[uint32]uint64
	codePrior    map[uint32][]byte
}

// NewConstructionAccountAccess initializes the account access object.
func NewConstructionAccountAccess() *ConstructionAccountAccess {
	return &ConstructionAccountAccess{
		StorageWrites:  make(map[common.Hash]map[uint32]common.Hash),
		StorageReads:   make(map[common.Hash]struct{}),
		BalanceChanges: make(map[uint32]*uint256.Int),
		NonceChanges:   make(map[uint32]uint64),
		CodeChange:     make(map[uint32][]byte),
	}
}

// ConstructionBlockAccessList contains post-block modified state and some state accessed
// in execution (account addresses and storage keys).
type ConstructionBlockAccessList struct {
	Accounts map[common.Address]*ConstructionAccountAccess
}

// NewConstructionBlockAccessList instantiates an empty access list.
func NewConstructionBlockAccessList() *ConstructionBlockAccessList {
	return &ConstructionBlockAccessList{
		Accounts: make(map[common.Address]*ConstructionAccountAccess),
	}
}

// AccountRead records the address of an account that has been read during execution.
func (b *ConstructionBlockAccessList) AccountRead(addr common.Address) {
	if _, ok := b.Accounts[addr]; !ok {
		b.Accounts[addr] = NewConstructionAccountAccess()
	}
}

// StorageRead records a storage key read during execution.
func (b *ConstructionBlockAccessList) StorageRead(address common.Address, key common.Hash) {
	if _, ok := b.Accounts[address]; !ok {
		b.Accounts[address] = NewConstructionAccountAccess()
	}
	if _, ok := b.Accounts[address].StorageWrites[key]; ok {
		return
	}
	b.Accounts[address].StorageReads[key] = struct{}{}
}

// StorageWrite records the post-transaction value of a mutated storage slot.
// The storage slot is removed from the list of read slots.
func (b *ConstructionBlockAccessList) StorageWrite(txIdx uint32, address common.Address, key, value common.Hash) {
	b.account(address).applyStorageWrite(txIdx, key, common.Hash{}, false, value)
}

// StorageWriteWithPrior records a mutated storage slot together with its
// pre-change value so subsequent writes at the same block access index can net
// against the index-start value and demote net-zero writes to storage reads.
func (b *ConstructionBlockAccessList) StorageWriteWithPrior(txIdx uint32, address common.Address, key, prior, value common.Hash) {
	b.account(address).applyStorageWrite(txIdx, key, prior, true, value)
}

// CodeChange records the code of a newly-created contract.
func (b *ConstructionBlockAccessList) CodeChange(address common.Address, txIndex uint32, code []byte) {
	b.account(address).applyCodeChange(txIndex, nil, false, bytes.Clone(code))
}

// CodeChangeWithPrior records a code change together with its pre-change code
// so later commits at the same block access index can drop net-zero changes.
func (b *ConstructionBlockAccessList) CodeChangeWithPrior(address common.Address, txIndex uint32, prior, code []byte) {
	b.account(address).applyCodeChange(txIndex, bytes.Clone(prior), true, bytes.Clone(code))
}

// NonceChange records tx post-state nonce of any contract-like accounts whose
// nonce was incremented.
func (b *ConstructionBlockAccessList) NonceChange(address common.Address, txIdx uint32, postNonce uint64) {
	b.account(address).applyNonceChange(txIdx, 0, false, postNonce)
}

// NonceChangeWithPrior records a nonce change together with its pre-change
// nonce so later commits at the same block access index can drop net-zero changes.
func (b *ConstructionBlockAccessList) NonceChangeWithPrior(address common.Address, txIdx uint32, priorNonce, postNonce uint64) {
	b.account(address).applyNonceChange(txIdx, priorNonce, true, postNonce)
}

// BalanceChange records the post-transaction balance of an account whose
// balance changed.
func (b *ConstructionBlockAccessList) BalanceChange(txIdx uint32, address common.Address, balance *uint256.Int) {
	b.account(address).applyBalanceChange(txIdx, nil, false, balance.Clone())
}

// BalanceChangeWithPrior records a balance change together with its pre-change
// balance so later commits at the same block access index can drop net-zero changes.
func (b *ConstructionBlockAccessList) BalanceChangeWithPrior(txIdx uint32, address common.Address, prior, balance *uint256.Int) {
	b.account(address).applyBalanceChange(txIdx, prior.Clone(), true, balance.Clone())
}

func (b *ConstructionBlockAccessList) account(addr common.Address) *ConstructionAccountAccess {
	acc, ok := b.Accounts[addr]
	if !ok {
		acc = NewConstructionAccountAccess()
		b.Accounts[addr] = acc
	}
	return acc
}

func (a *ConstructionAccountAccess) applyStorageWrite(txIdx uint32, key, prior common.Hash, hasPrior bool, value common.Hash) {
	existing, ok := a.StorageWrites[key]
	if ok {
		if _, exists := existing[txIdx]; exists {
			if orig, hasOrig := a.storagePrior[key][txIdx]; hasOrig && value == orig {
				delete(existing, txIdx)
				delete(a.storagePrior[key], txIdx)
				if len(existing) == 0 {
					delete(a.StorageWrites, key)
					delete(a.storagePrior, key)
					a.StorageReads[key] = struct{}{}
				}
				return
			}
			existing[txIdx] = value
			return
		}
	}
	if hasPrior && value == prior {
		if !ok {
			a.StorageReads[key] = struct{}{}
		}
		return
	}
	if !ok {
		existing = make(map[uint32]common.Hash)
		a.StorageWrites[key] = existing
	}
	existing[txIdx] = value
	if hasPrior {
		if a.storagePrior == nil {
			a.storagePrior = make(map[common.Hash]map[uint32]common.Hash)
		}
		if a.storagePrior[key] == nil {
			a.storagePrior[key] = make(map[uint32]common.Hash)
		}
		a.storagePrior[key][txIdx] = prior
	}
	delete(a.StorageReads, key)
}

func (a *ConstructionAccountAccess) applyBalanceChange(txIdx uint32, prior *uint256.Int, hasPrior bool, balance *uint256.Int) {
	if _, exists := a.BalanceChanges[txIdx]; exists {
		if orig, hasOrig := a.balancePrior[txIdx]; hasOrig && balance.Cmp(orig) == 0 {
			delete(a.BalanceChanges, txIdx)
			delete(a.balancePrior, txIdx)
			return
		}
		a.BalanceChanges[txIdx] = balance
		return
	}
	if hasPrior && balance.Cmp(prior) == 0 {
		return
	}
	a.BalanceChanges[txIdx] = balance
	if hasPrior {
		if a.balancePrior == nil {
			a.balancePrior = make(map[uint32]*uint256.Int)
		}
		a.balancePrior[txIdx] = prior
	}
}

func (a *ConstructionAccountAccess) applyNonceChange(txIdx uint32, prior uint64, hasPrior bool, post uint64) {
	if _, exists := a.NonceChanges[txIdx]; exists {
		if orig, hasOrig := a.noncePrior[txIdx]; hasOrig && post == orig {
			delete(a.NonceChanges, txIdx)
			delete(a.noncePrior, txIdx)
			return
		}
		a.NonceChanges[txIdx] = post
		return
	}
	if hasPrior && post == prior {
		return
	}
	a.NonceChanges[txIdx] = post
	if hasPrior {
		if a.noncePrior == nil {
			a.noncePrior = make(map[uint32]uint64)
		}
		a.noncePrior[txIdx] = prior
	}
}

func (a *ConstructionAccountAccess) applyCodeChange(txIdx uint32, prior []byte, hasPrior bool, code []byte) {
	if _, exists := a.CodeChange[txIdx]; exists {
		if orig, hasOrig := a.codePrior[txIdx]; hasOrig && bytes.Equal(code, orig) {
			delete(a.CodeChange, txIdx)
			delete(a.codePrior, txIdx)
			return
		}
		a.CodeChange[txIdx] = code
		return
	}
	if hasPrior && bytes.Equal(code, prior) {
		return
	}
	a.CodeChange[txIdx] = code
	if hasPrior {
		if a.codePrior == nil {
			a.codePrior = make(map[uint32][]byte)
		}
		a.codePrior[txIdx] = prior
	}
}

// PrettyPrint returns a human-readable representation of the access list
func (b *ConstructionBlockAccessList) PrettyPrint() string {
	enc := b.ToEncodingObj()
	return enc.PrettyPrint()
}

// Merge applies other on top of the local block access list. For colliding
// entries (a (slot, txIdx) write or a txIdx-keyed balance/nonce/code change),
// the value from other wins, matching the semantics of applying the local
// effects first and then other's. Storage reads are unioned; any slot
// written by either side is dropped from StorageReads.
//
// Typically each list covers its own tx index, so txIdx-level collisions are
// not expected; the exception is pre/post-transition system calls, which
// share a single tx index. In that case callers must pass block-accessList
// in order strictly.
//
// other is referenced (not deep copied), after the call both lists share
// inner maps and other must not be mutated.
func (b *ConstructionBlockAccessList) Merge(other *ConstructionBlockAccessList) {
	if other == nil {
		return
	}
	for addr, otherAcc := range other.Accounts {
		acc, ok := b.Accounts[addr]
		if !ok {
			b.Accounts[addr] = otherAcc
			continue
		}
		for key, writes := range otherAcc.StorageWrites {
			otherPriors := otherAcc.storagePrior[key]
			if _, ok := acc.StorageWrites[key]; !ok {
				acc.StorageWrites[key] = writes
				if otherPriors != nil {
					if acc.storagePrior == nil {
						acc.storagePrior = make(map[common.Hash]map[uint32]common.Hash)
					}
					acc.storagePrior[key] = otherPriors
				}
				delete(acc.StorageReads, key)
				continue
			}
			for txIdx, value := range writes {
				prior, hasPrior := otherPriors[txIdx]
				acc.applyStorageWrite(txIdx, key, prior, hasPrior, value)
			}
		}
		for key := range otherAcc.StorageReads {
			if _, ok := acc.StorageWrites[key]; ok {
				continue
			}
			acc.StorageReads[key] = struct{}{}
		}
		for txIdx, balance := range otherAcc.BalanceChanges {
			prior, hasPrior := otherAcc.balancePrior[txIdx]
			acc.applyBalanceChange(txIdx, prior, hasPrior, balance)
		}
		for txIdx, nonce := range otherAcc.NonceChanges {
			prior, hasPrior := otherAcc.noncePrior[txIdx]
			acc.applyNonceChange(txIdx, prior, hasPrior, nonce)
		}
		for txIdx, code := range otherAcc.CodeChange {
			prior, hasPrior := otherAcc.codePrior[txIdx]
			acc.applyCodeChange(txIdx, prior, hasPrior, code)
		}
	}
}

// Copy returns a deep copy of the access list.
func (b *ConstructionBlockAccessList) Copy() *ConstructionBlockAccessList {
	res := NewConstructionBlockAccessList()
	for addr, aa := range b.Accounts {
		var aaCopy ConstructionAccountAccess

		slotWrites := make(map[common.Hash]map[uint32]common.Hash, len(aa.StorageWrites))
		for key, m := range aa.StorageWrites {
			slotWrites[key] = maps.Clone(m)
		}
		aaCopy.StorageWrites = slotWrites
		aaCopy.StorageReads = maps.Clone(aa.StorageReads)

		balances := make(map[uint32]*uint256.Int, len(aa.BalanceChanges))
		for index, balance := range aa.BalanceChanges {
			balances[index] = balance.Clone()
		}
		aaCopy.BalanceChanges = balances
		aaCopy.NonceChanges = maps.Clone(aa.NonceChanges)

		codes := make(map[uint32][]byte, len(aa.CodeChange))
		for index, code := range aa.CodeChange {
			codes[index] = bytes.Clone(code)
		}
		aaCopy.CodeChange = codes

		if len(aa.storagePrior) > 0 {
			aaCopy.storagePrior = make(map[common.Hash]map[uint32]common.Hash, len(aa.storagePrior))
			for key, m := range aa.storagePrior {
				aaCopy.storagePrior[key] = maps.Clone(m)
			}
		}
		if len(aa.balancePrior) > 0 {
			aaCopy.balancePrior = make(map[uint32]*uint256.Int, len(aa.balancePrior))
			for index, balance := range aa.balancePrior {
				aaCopy.balancePrior[index] = balance.Clone()
			}
		}
		if len(aa.noncePrior) > 0 {
			aaCopy.noncePrior = maps.Clone(aa.noncePrior)
		}
		if len(aa.codePrior) > 0 {
			aaCopy.codePrior = make(map[uint32][]byte, len(aa.codePrior))
			for index, code := range aa.codePrior {
				aaCopy.codePrior[index] = bytes.Clone(code)
			}
		}
		res.Accounts[addr] = &aaCopy
	}
	return res
}
