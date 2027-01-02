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

package core

import (
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/trie/pbt"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/ethereum/go-ethereum/triedb/database"
)

// chainMakerDB stores trie nodes and contract code by hash so tests can reopen
// any state generated in the underlying database, including side-chain states.
type chainMakerDB struct {
	disk  ethdb.KeyValueStore
	isPBT bool
}

func newChainMakerDB(disk ethdb.KeyValueStore, isPBT bool) *chainMakerDB {
	return &chainMakerDB{disk: disk, isPBT: isPBT}
}

func (db *chainMakerDB) Type() state.DatabaseType {
	if db.isPBT {
		return state.TypePBT
	}
	return state.TypeMPT
}

func (db *chainMakerDB) Reader(root common.Hash) (state.Reader, error) {
	var (
		r   state.StateReader
		err error
	)
	if db.isPBT {
		r, err = state.NewPBTTrieReader(root, db)
	} else {
		r, err = state.NewMPTTrieReader(root, db)
	}
	if err != nil {
		return nil, err
	}
	return &chainMakerStateReader{StateReader: r, disk: db.disk}, nil
}

func (db *chainMakerDB) Iteratee(root common.Hash) (state.Iteratee, error) {
	if db.isPBT {
		return chainMakerPBTIteratee{}, nil
	}
	return state.NewMPTTrieIteratee(root, db), nil
}

type chainMakerPBTIteratee struct{}

func (chainMakerPBTIteratee) NewAccountIterator(common.Hash) (state.AccountIterator, error) {
	return nil, errors.New("account iteration is unavailable for the chain maker PBT")
}

func (chainMakerPBTIteratee) NewStorageIterator(common.Hash, common.Hash) (state.StorageIterator, error) {
	// The chain maker's PBT has no flat storage entries to iterate.
	return state.NewEmptyStorageIterator(), nil
}

func (db *chainMakerDB) OpenTrie(root common.Hash) (state.Trie, error) {
	if db.isPBT {
		tr, err := pbt.New(root, db)
		if err != nil {
			return nil, err
		}
		return tr, nil
	}
	tr, err := trie.NewStateTrie(trie.StateTrieID(root), db)
	if err != nil {
		return nil, err
	}
	return tr, nil
}

func (db *chainMakerDB) OpenStorageTrie(stateRoot common.Hash, addr common.Address, root common.Hash, self state.Trie) (state.Trie, error) {
	if db.isPBT {
		return self, nil
	}
	tr, err := trie.NewStateTrie(trie.StorageTrieID(stateRoot, crypto.Keccak256Hash(addr[:]), root), db)
	if err != nil {
		return nil, err
	}
	return tr, nil
}

// TrieDB returns nil because all trie nodes are written directly to disk.
func (db *chainMakerDB) TrieDB() *triedb.Database { return nil }

func (db *chainMakerDB) Commit(update *state.StateUpdate) error {
	if update.Empty() {
		return nil
	}
	batch := db.disk.NewBatch()
	defer batch.Close()

	for _, code := range update.Codes {
		rawdb.WriteCode(batch, code.Hash, code.Blob)
	}
	for _, set := range update.Nodes.Sets {
		for _, node := range set.Nodes {
			// Older roots may still reference the nodes deleted by this update.
			if !node.IsDeleted() {
				rawdb.WriteLegacyTrieNode(batch, node.Hash, node.Blob)
			}
		}
	}
	return batch.Write()
}

func (db *chainMakerDB) NodeReader(root common.Hash) (database.NodeReader, error) {
	if root != types.EmptyRootHash && root != types.EmptyBinaryHash && !rawdb.HasLegacyTrieNode(db.disk, root) {
		return nil, fmt.Errorf("%w: %x", database.ErrStateUnavailable, root)
	}
	return &chainMakerTrieReader{disk: db.disk}, nil
}

type chainMakerTrieReader struct {
	disk ethdb.KeyValueReader
}

func (r *chainMakerTrieReader) Node(_ common.Hash, _ []byte, hash common.Hash) ([]byte, error) {
	return rawdb.ReadLegacyTrieNode(r.disk, hash), nil
}

type chainMakerStateReader struct {
	state.StateReader
	disk ethdb.KeyValueReader
}

func (r *chainMakerStateReader) Has(addr common.Address, hash common.Hash) bool {
	return r.CodeSize(addr, hash) > 0
}

func (r *chainMakerStateReader) Code(_ common.Address, hash common.Hash) []byte {
	return rawdb.ReadCode(r.disk, hash)
}

func (r *chainMakerStateReader) CodeSize(addr common.Address, hash common.Hash) int {
	return len(r.Code(addr, hash))
}
