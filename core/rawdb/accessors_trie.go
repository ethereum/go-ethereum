// Copyright 2023 The go-ethereum Authors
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

package rawdb

import (
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/log"
)

// HashScheme identifies legacy datadirs that require a resync. Only chain
// generation and stateless execution still use hash-keyed trie nodes.
const HashScheme = "hash"

// PathScheme stores trie nodes by path and uses state history for deep reorgs.
const PathScheme = "path"

// ReadAccountTrieNode retrieves the account trie node with the specified node path.
func ReadAccountTrieNode(db ethdb.KeyValueReader, path []byte) []byte {
	data, _ := db.Get(accountTrieNodeKey(path))
	return data
}

// HasAccountTrieNode checks the presence of the account trie node with the
// specified node path, regardless of the node hash.
func HasAccountTrieNode(db ethdb.KeyValueReader, path []byte) bool {
	has, err := db.Has(accountTrieNodeKey(path))
	if err != nil {
		return false
	}
	return has
}

// WriteAccountTrieNode writes the provided account trie node into database.
func WriteAccountTrieNode(db ethdb.KeyValueWriter, path []byte, node []byte) {
	if err := db.Put(accountTrieNodeKey(path), node); err != nil {
		log.Crit("Failed to store account trie node", "err", err)
	}
}

// DeleteAccountTrieNode deletes the specified account trie node from the database.
func DeleteAccountTrieNode(db ethdb.KeyValueWriter, path []byte) {
	if err := db.Delete(accountTrieNodeKey(path)); err != nil {
		log.Crit("Failed to delete account trie node", "err", err)
	}
}

// ReadStorageTrieNode retrieves the storage trie node with the specified node path.
func ReadStorageTrieNode(db ethdb.KeyValueReader, accountHash common.Hash, path []byte) []byte {
	data, _ := db.Get(storageTrieNodeKey(accountHash, path))
	return data
}

// HasStorageTrieNode checks the presence of the storage trie node with the
// specified account hash and node path, regardless of the node hash.
func HasStorageTrieNode(db ethdb.KeyValueReader, accountHash common.Hash, path []byte) bool {
	has, err := db.Has(storageTrieNodeKey(accountHash, path))
	if err != nil {
		return false
	}
	return has
}

// WriteStorageTrieNode writes the provided storage trie node into database.
func WriteStorageTrieNode(db ethdb.KeyValueWriter, accountHash common.Hash, path []byte, node []byte) {
	if err := db.Put(storageTrieNodeKey(accountHash, path), node); err != nil {
		log.Crit("Failed to store storage trie node", "err", err)
	}
}

// DeleteStorageTrieNode deletes the specified storage trie node from the database.
func DeleteStorageTrieNode(db ethdb.KeyValueWriter, accountHash common.Hash, path []byte) {
	if err := db.Delete(storageTrieNodeKey(accountHash, path)); err != nil {
		log.Crit("Failed to delete storage trie node", "err", err)
	}
}

// ReadLegacyTrieNode retrieves the legacy trie node with the given
// associated node hash.
func ReadLegacyTrieNode(db ethdb.KeyValueReader, hash common.Hash) []byte {
	data, err := db.Get(hash.Bytes())
	if err != nil {
		return nil
	}
	return data
}

// HasLegacyTrieNode checks if the trie node with the provided hash is present in db.
func HasLegacyTrieNode(db ethdb.KeyValueReader, hash common.Hash) bool {
	ok, _ := db.Has(hash.Bytes())
	return ok
}

// WriteLegacyTrieNode writes the provided legacy trie node to database.
func WriteLegacyTrieNode(db ethdb.KeyValueWriter, hash common.Hash, node []byte) {
	if err := db.Put(hash.Bytes(), node); err != nil {
		log.Crit("Failed to store legacy trie node", "err", err)
	}
}

// HasTrieNode reports whether the node at owner and path has the requested hash.
func HasTrieNode(db ethdb.KeyValueReader, owner common.Hash, path []byte, hash common.Hash) bool {
	return ReadTrieNode(db, owner, path, hash) != nil
}

// ReadTrieNode retrieves a node by path and verifies its hash. A zero owner
// selects the account trie, otherwise owner is the account address hash.
func ReadTrieNode(db ethdb.KeyValueReader, owner common.Hash, path []byte, hash common.Hash) []byte {
	var blob []byte
	if owner == (common.Hash{}) {
		blob = ReadAccountTrieNode(db, path)
	} else {
		blob = ReadStorageTrieNode(db, owner, path)
	}
	if len(blob) == 0 || crypto.Keccak256Hash(blob) != hash {
		return nil
	}
	return blob
}

// WriteTrieNode writes the account or storage trie node at the given path.
func WriteTrieNode(db ethdb.KeyValueWriter, owner common.Hash, path []byte, node []byte) {
	if owner == (common.Hash{}) {
		WriteAccountTrieNode(db, path, node)
	} else {
		WriteStorageTrieNode(db, owner, path, node)
	}
}

// DeleteTrieNode removes the account or storage trie node at the given path.
func DeleteTrieNode(db ethdb.KeyValueWriter, owner common.Hash, path []byte) {
	if owner == (common.Hash{}) {
		DeleteAccountTrieNode(db, path)
	} else {
		DeleteStorageTrieNode(db, owner, path)
	}
}

// ReadStateScheme reads the state scheme of persistent state, or none
// if the state is not present in database.
func ReadStateScheme(db ethdb.Database) string {
	// Check if state in path-based scheme is present.
	if HasAccountTrieNode(db, nil) {
		return PathScheme
	}
	// The root node might be deleted during the initial snap sync, check
	// the persistent state id then.
	if id := ReadPersistentStateID(db); id != 0 {
		return PathScheme
	}
	// Check if partitioned binary tree state in path-based scheme is present.
	vdb := NewTable(db, string(PBTPrefix))
	if HasAccountTrieNode(vdb, nil) {
		return PathScheme
	}
	// The root node of the partitioned binary tree might be deleted during
	// the initial snap sync, check the persistent state id then.
	if id := ReadPersistentStateID(vdb); id != 0 {
		return PathScheme
	}
	// Legacy databases retain the genesis trie unless the allocation was empty.
	genesis := ReadCanonicalHash(db, 0)
	if header := ReadHeader(db, genesis, 0); header != nil && HasLegacyTrieNode(db, header.Root) {
		return HashScheme
	}
	if root := ReadSnapshotRoot(db); root != (common.Hash{}) && HasLegacyTrieNode(db, root) {
		return HashScheme
	}
	// After an unclean shutdown the head trie may have existed only in
	// memory. Check the recent ancestors across the legacy 128-block window.
	hash := ReadHeadBlockHash(db)
	number, ok := ReadHeaderNumber(db, hash)
	if !ok {
		return ""
	}
	for i := 0; i <= 128 && number > 0; i++ {
		header := ReadHeader(db, hash, number)
		if header == nil {
			break
		}
		if HasLegacyTrieNode(db, header.Root) {
			return HashScheme
		}
		hash = header.ParentHash
		number--
	}
	return ""
}

// ParseStateScheme validates the requested scheme and rejects legacy hash
// databases. A nil disk checks only the configuration.
func ParseStateScheme(provided string, disk ethdb.Database) (string, error) {
	if provided == HashScheme {
		return "", errors.New("hash state scheme is no longer supported, use path instead")
	}
	if provided != "" && provided != PathScheme {
		return "", fmt.Errorf("invalid state scheme %q", provided)
	}
	if disk != nil && ReadStateScheme(disk) == HashScheme {
		return "", errors.New("hash state database is no longer supported, resync with a new datadir")
	}
	return PathScheme, nil
}
