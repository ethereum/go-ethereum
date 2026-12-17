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

package state

import (
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/trie/pbt"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/ethereum/go-ethereum/triedb/database"
)

// HashDatabase stores trie nodes and contract code by hash for chain generation
// and witness execution. Generated side chains can reopen any previous root.
type HashDatabase struct {
	disk  ethdb.KeyValueStore
	isPBT bool
}

// NewHashDatabase wraps a temporary key-value store without a trie cache or
// garbage collection. The caller owns the store.
func NewHashDatabase(disk ethdb.KeyValueStore, isPBT bool) *HashDatabase {
	return &HashDatabase{
		disk:  disk,
		isPBT: isPBT,
	}
}

func (db *HashDatabase) Type() DatabaseType {
	if db.isPBT {
		return TypePBT
	}
	return TypeMPT
}

func (db *HashDatabase) Reader(root common.Hash) (Reader, error) {
	var (
		r   StateReader
		err error
	)
	if db.isPBT {
		r, err = NewPBTTrieReader(root, db)
	} else {
		r, err = NewMPTTrieReader(root, db)
	}
	if err != nil {
		return nil, err
	}
	return &hashReader{
		StateReader: r,
		disk:        db.disk,
	}, nil
}

func (db *HashDatabase) Iteratee(root common.Hash) (Iteratee, error) {
	if db.isPBT {
		return hashPBTIteratee{}, nil
	}
	return NewMPTTrieIteratee(root, db), nil
}

type hashPBTIteratee struct{}

func (hashPBTIteratee) NewAccountIterator(common.Hash) (AccountIterator, error) {
	return nil, errors.New("account iteration is unavailable for hash-keyed PBT state")
}

func (hashPBTIteratee) NewStorageIterator(common.Hash, common.Hash) (StorageIterator, error) {
	// There are no separate storage entries in the PBT.
	return NewEmptyStorageIterator(), nil
}

func (db *HashDatabase) OpenTrie(root common.Hash) (Trie, error) {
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

func (db *HashDatabase) OpenStorageTrie(stateRoot common.Hash, addr common.Address, root common.Hash, self Trie) (Trie, error) {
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
func (db *HashDatabase) TrieDB() *triedb.Database { return nil }

func (db *HashDatabase) Commit(update *StateUpdate) error {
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

// NodeReader opens the root without requiring its descendants to be present.
// A witness only contains the nodes accessed during execution.
func (db *HashDatabase) NodeReader(root common.Hash) (database.NodeReader, error) {
	if root != types.EmptyRootHash && root != types.EmptyBinaryHash && !rawdb.HasLegacyTrieNode(db.disk, root) {
		return nil, fmt.Errorf("%w: %x", database.ErrStateUnavailable, root)
	}
	return &hashNodeReader{disk: db.disk}, nil
}

type hashNodeReader struct {
	disk ethdb.KeyValueReader
}

func (r *hashNodeReader) Node(_ common.Hash, _ []byte, hash common.Hash) ([]byte, error) {
	return rawdb.ReadLegacyTrieNode(r.disk, hash), nil
}

type hashReader struct {
	StateReader
	disk ethdb.KeyValueReader
}

func (r *hashReader) Has(addr common.Address, hash common.Hash) bool {
	return r.CodeSize(addr, hash) > 0
}

func (r *hashReader) Code(_ common.Address, hash common.Hash) []byte {
	return rawdb.ReadCode(r.disk, hash)
}

func (r *hashReader) CodeSize(addr common.Address, hash common.Hash) int {
	return len(r.Code(addr, hash))
}
