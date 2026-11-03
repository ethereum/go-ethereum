// Copyright 2024 The go-ethereum Authors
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

package stateless

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
)

// errNotFound is returned for a trie node the witness does not hold.
var errNotFound = errors.New("not found")

// MakeHashDB imports tries, codes and block hashes from a witness into a new
// hash-based memory db. We could eventually rewrite this into a pathdb, but
// simple is better for now.
//
// Note, this hashdb approach is quite strictly self-validating:
//   - Headers are persisted keyed by hash, so blockhash will error on junk
//   - Codes are persisted keyed by hash, so bytecode lookup will error on junk
//   - Trie nodes are persisted keyed by hash, so trie expansion will error on junk
//
// Acceleration structures built would need to explicitly validate the witness.
func (w *Witness) MakeHashDB() ethdb.Database {
	var (
		db = &hashDB{
			Database: rawdb.NewMemoryDatabase(),
			nodes:    make(map[common.Hash][]byte, len(w.State)),
		}
		hasher = crypto.NewKeccakState()
		hash   = make([]byte, 32)
	)
	// Inject all the "block hashes" (i.e. headers) into the ephemeral database
	for _, header := range w.Headers {
		rawdb.WriteHeader(db, header)
	}
	// Inject all the bytecodes into the ephemeral database
	for code := range w.Codes {
		blob := []byte(code)

		hasher.Reset()
		hasher.Write(blob)
		hasher.Read(hash)

		rawdb.WriteCode(db, common.BytesToHash(hash), blob)
	}
	// Inject all the MPT trie nodes into the ephemeral database
	for node := range w.State {
		blob := []byte(node)

		hasher.Reset()
		hasher.Write(blob)
		hasher.Read(hash)

		db.nodes[common.BytesToHash(hash)] = blob
	}
	return db
}

// hashDB is the database behind a stateless execution. The trie nodes, which
// the execution reads by hash many times over, live in a map keyed by hash
// and are handed out without copying (the witness is immutable, and the trie
// never writes to a node blob); everything else (headers, code) lives in the
// memory database it embeds. A trie-node key is a bare 32-byte hash, which
// no other key is.
type hashDB struct {
	ethdb.Database
	nodes map[common.Hash][]byte
}

func (db *hashDB) Has(key []byte) (bool, error) {
	if len(key) == common.HashLength {
		_, ok := db.nodes[common.Hash(key)]
		return ok, nil
	}
	return db.Database.Has(key)
}

func (db *hashDB) Get(key []byte) ([]byte, error) {
	if len(key) == common.HashLength {
		if blob, ok := db.nodes[common.Hash(key)]; ok {
			return blob, nil
		}
		return nil, errNotFound
	}
	return db.Database.Get(key)
}

func (db *hashDB) Put(key []byte, value []byte) error {
	if len(key) == common.HashLength {
		db.nodes[common.Hash(key)] = common.CopyBytes(value)
		return nil
	}
	return db.Database.Put(key, value)
}

func (db *hashDB) Delete(key []byte) error {
	if len(key) == common.HashLength {
		delete(db.nodes, common.Hash(key))
		return nil
	}
	return db.Database.Delete(key)
}
