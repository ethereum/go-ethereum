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

package database

import "github.com/ethereum/go-ethereum/common"

// Iterator walks accounts or storage slots in increasing hash order.
// Callers must release the iterator even if they stop before exhaustion.
type Iterator interface {
	// Next advances to the next entry. It returns false on exhaustion or error.
	Next() bool

	// Error returns the first iteration error, if any.
	Error() error

	// Hash returns the current account address hash or storage slot hash.
	Hash() common.Hash

	// Release frees the iterator's resources. It is safe to call more than once.
	Release()
}

// AccountIterator walks the accounts in flat state.
type AccountIterator interface {
	Iterator

	// Account returns the RLP-encoded slim account. The returned bytes are
	// read-only and valid until the next call to Next or Release.
	Account() []byte
}

// StorageIterator walks one account's storage in flat state.
type StorageIterator interface {
	Iterator

	// Slot returns the RLP-encoded slot value. The returned bytes are
	// read-only and valid until the next call to Next or Release.
	Slot() []byte
}

// Iteratee opens flat state iterators at a given state root.
// The seek hash is inclusive. A zero hash starts at the first entry.
type Iteratee interface {
	// AccountIterator starts at the first address hash at or after seek.
	AccountIterator(root, seek common.Hash) (AccountIterator, error)

	// StorageIterator starts at the first slot hash at or after seek for
	// the account identified by its address hash.
	StorageIterator(root, accountHash, seek common.Hash) (StorageIterator, error)
}
