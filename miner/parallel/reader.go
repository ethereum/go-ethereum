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

package parallel

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/speculative"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
)

// versionedReader is the state an execution at a position sees: for each
// piece of state, the newest version written below the position, else the
// parent state. It serves a piece the same value every time it is asked, as
// a Recorder needs, even if versions get published or withdrawn meanwhile.
// It is used by one execution only.
type versionedReader struct {
	pos      int
	store    *store
	parent   state.Reader
	accounts map[common.Address]*types.StateAccount
	slots    map[speculative.Key]common.Hash
}

var _ state.Reader = (*versionedReader)(nil)

func newVersionedReader(pos int, s *store, parent state.Reader) *versionedReader {
	return &versionedReader{
		pos:      pos,
		store:    s,
		parent:   parent,
		accounts: make(map[common.Address]*types.StateAccount),
		slots:    make(map[speculative.Key]common.Hash),
	}
}

// Account implements state.Reader.
func (r *versionedReader) Account(addr common.Address) (*types.StateAccount, error) {
	acct, ok := r.accounts[addr]
	if !ok {
		var err error
		if acct, err = r.loadAccount(addr); err != nil {
			return nil, err
		}
		r.accounts[addr] = acct
	}
	if acct == nil {
		return nil, nil
	}
	return acct.Copy(), nil
}

func (r *versionedReader) loadAccount(addr common.Address) (*types.StateAccount, error) {
	acct, err := r.parent.Account(addr)
	if err != nil {
		return nil, err
	}
	present := acct != nil
	if v, _, ok := r.store.read(speculative.Key{Addr: addr, Field: speculative.Exists}, r.pos); ok {
		present = v.Bool()
	}
	if !present {
		return nil, nil
	}
	if acct == nil {
		acct = types.NewEmptyStateAccount()
	} else {
		acct = acct.Copy() // the parent's cache hands out shared accounts
	}
	if v, _, ok := r.store.read(speculative.Key{Addr: addr, Field: speculative.Balance}, r.pos); ok {
		acct.Balance = v.Balance()
	}
	if v, _, ok := r.store.read(speculative.Key{Addr: addr, Field: speculative.Nonce}, r.pos); ok {
		acct.Nonce = v.Nonce()
	}
	if v, _, ok := r.store.read(speculative.Key{Addr: addr, Field: speculative.Code}, r.pos); ok {
		acct.CodeHash = v.Hash().Bytes()
	}
	return acct, nil
}

// Storage implements state.Reader.
func (r *versionedReader) Storage(addr common.Address, slot common.Hash) (common.Hash, error) {
	k := speculative.Key{Addr: addr, Field: speculative.Storage, Slot: slot}
	if v, ok := r.slots[k]; ok {
		return v, nil
	}
	v, err := r.loadSlot(k)
	if err != nil {
		return common.Hash{}, err
	}
	r.slots[k] = v
	return v, nil
}

// loadSlot returns the newest version of a slot below the reader's position.
// A deletion of the account below clears its storage: a version older than
// the deletion doesn't count, and the parent's value neither.
func (r *versionedReader) loadSlot(k speculative.Key) (common.Hash, error) {
	_, deletedAt, deleted := r.store.read(speculative.Key{Addr: k.Addr, Field: speculative.Destructed}, r.pos)
	v, pos, ok := r.store.read(k, r.pos)
	switch {
	case ok && (!deleted || pos >= deletedAt):
		return v.Hash(), nil
	case deleted:
		return common.Hash{}, nil
	}
	return r.parent.Storage(k.Addr, k.Slot)
}

// Code implements state.Reader.
func (r *versionedReader) Code(addr common.Address, codeHash common.Hash) []byte {
	if c, ok := r.store.code(codeHash); ok {
		return c
	}
	return r.parent.Code(addr, codeHash)
}

// CodeSize implements state.Reader.
func (r *versionedReader) CodeSize(addr common.Address, codeHash common.Hash) int {
	if c, ok := r.store.code(codeHash); ok {
		return len(c)
	}
	return r.parent.CodeSize(addr, codeHash)
}

// Has implements state.Reader.
func (r *versionedReader) Has(addr common.Address, codeHash common.Hash) bool {
	if _, ok := r.store.code(codeHash); ok {
		return true
	}
	return r.parent.Has(addr, codeHash)
}
