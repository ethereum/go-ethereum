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
	"bytes"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
)

func TestIterationWithoutFlatState(t *testing.T) {
	// MPT can traverse both tries before flat state has been generated.
	var (
		db    = NewDatabaseForTesting()
		addr  = common.Address{1}
		owner = crypto.Keccak256Hash(addr[:])
		slot  = common.Hash{2}
		value = common.Hash{3}
	)
	defer db.TrieDB().Close()

	st, err := New(types.EmptyRootHash, db)
	if err != nil {
		t.Fatal(err)
	}
	st.SetState(addr, slot, value)
	root, err := st.Commit(params.Rules{}, 1)
	if err != nil {
		t.Fatal(err)
	}

	it, err := db.Iteratee(root)
	if err != nil {
		t.Fatal(err)
	}
	accounts, err := it.NewAccountIterator(owner)
	if err != nil {
		t.Fatal(err)
	}
	defer accounts.Release()
	if !accounts.Next() {
		t.Fatalf("account missing from trie: %v", accounts.Error())
	}
	if got := accounts.Hash(); got != owner {
		t.Fatalf("account hash = %x, want %x", got, owner)
	}

	slots, err := it.NewStorageIterator(owner, crypto.Keccak256Hash(slot[:]))
	if err != nil {
		t.Fatal(err)
	}
	defer slots.Release()
	if !slots.Next() {
		t.Fatalf("slot missing from trie: %v", slots.Error())
	}
	if got := slots.Slot(); got != value {
		t.Fatalf("slot value = %x, want %x", got, value)
	}

	// PBT requires flat state and cannot fall back to MPT during sync.
	pbt := newPBTState()
	defer pbt.TrieDB().Close()
	if err := pbt.TrieDB().Disable(); err != nil {
		t.Fatal(err)
	}
	it, err = pbt.Iteratee(types.EmptyBinaryHash)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := it.NewAccountIterator(common.Hash{}); err == nil {
		t.Fatal("opened account iterator during sync")
	}
	if _, err := it.NewStorageIterator(owner, common.Hash{}); err == nil {
		t.Fatal("opened storage iterator during sync")
	}
}

// TestExhaustedIterator verifies the exhaustedIterator sentinel: Next is false,
// Error is nil, Hash/Key are zero, Slot is nil, and double Release is safe.
func TestExhaustedIterator(t *testing.T) {
	var it exhaustedIterator

	if it.Next() {
		t.Fatal("Next() returned true")
	}
	if err := it.Error(); err != nil {
		t.Fatalf("Error() = %v, want nil", err)
	}
	if hash := it.Hash(); hash != (common.Hash{}) {
		t.Fatalf("Hash() = %x, want zero", hash)
	}
	if key, err := it.Key(); key != (common.Hash{}) || err != nil {
		t.Fatalf("Key() = %x, %v; want zero, nil", key, err)
	}
	if slot := it.Slot(); slot != (common.Hash{}) {
		t.Fatalf("Slot() = %x, want nil", slot)
	}
	it.Release()
	it.Release()
}

// TestAccountIterator tests the account iterator: correct count, ascending
// hash order, valid full-format RLP, data integrity, address preimage
// resolution, and seek behavior.
func TestAccountIterator(t *testing.T) {
	_, sdb, ndb, root, accounts := makeTestState(t)
	ndb.Commit(root, false)

	iteratee, err := sdb.Iteratee(root)
	if err != nil {
		t.Fatalf("failed to create iteratee: %v", err)
	}
	// Build lookups from address hash.
	addrByHash := make(map[common.Hash]*testAccount)
	for _, acc := range accounts {
		addrByHash[crypto.Keccak256Hash(acc.address.Bytes())] = acc
	}

	// --- Full iteration: count, ordering, RLP validity, data integrity, address resolution ---
	acctIt, err := iteratee.NewAccountIterator(common.Hash{})
	if err != nil {
		t.Fatalf("failed to create account iterator: %v", err)
	}
	var (
		hashes   []common.Hash
		prevHash common.Hash
	)
	for acctIt.Next() {
		hash := acctIt.Hash()
		if hash == (common.Hash{}) {
			t.Fatalf("zero hash at position %d", len(hashes))
		}
		if len(hashes) > 0 && bytes.Compare(prevHash.Bytes(), hash.Bytes()) >= 0 {
			t.Fatalf("hashes not ascending: %x >= %x", prevHash, hash)
		}
		prevHash = hash
		hashes = append(hashes, hash)

		// Decode and verify account data.
		got := acctIt.Account()
		if got == nil {
			t.Fatalf("nil account at %x", hash)
		}
		acc := addrByHash[hash]
		if got.Nonce != acc.nonce {
			t.Fatalf("nonce %x: got %d, want %d", hash, got.Nonce, acc.nonce)
		}
		if got.Balance.Cmp(acc.balance) != 0 {
			t.Fatalf("balance %x: got %v, want %v", hash, got.Balance, acc.balance)
		}
		// Verify address preimage resolution.
		addr, err := acctIt.Address()
		if err != nil {
			t.Fatalf("failed to address: %v", err)
		}
		if addr != acc.address {
			t.Fatalf("Address() = %x, want %x", addr, acc.address)
		}
	}
	acctIt.Release()

	if err := acctIt.Error(); err != nil {
		t.Fatalf("iteration error: %v", err)
	}
	if len(hashes) != len(accounts) {
		t.Fatalf("iterated %d accounts, want %d", len(hashes), len(accounts))
	}

	// --- Seek: starting from midpoint should skip earlier entries ---
	mid := hashes[len(hashes)/2]
	seekIt, err := iteratee.NewAccountIterator(mid)
	if err != nil {
		t.Fatalf("failed to create seeked iterator: %v", err)
	}
	seekCount := 0
	for seekIt.Next() {
		if bytes.Compare(seekIt.Hash().Bytes(), mid.Bytes()) < 0 {
			t.Fatal("seeked iterator returned hash before start")
		}
		seekCount++
	}
	seekIt.Release()

	if seekCount != len(hashes)/2 {
		t.Fatalf("unexpected seeked count, %d != %d", seekCount, len(hashes)/2)
	}
}

// TestStorageIterator tests the storage iterator: correct slot counts against
// the trie, ascending hash order, non-nil slot data, key preimage resolution,
// seek behavior, and empty-storage accounts.
func TestStorageIterator(t *testing.T) {
	_, sdb, ndb, root, accounts := makeTestState(t)
	ndb.Commit(root, false)

	iteratee, err := sdb.Iteratee(root)
	if err != nil {
		t.Fatalf("failed to create iteratee: %v", err)
	}

	// --- Slot count and ordering for every account ---
	var withStorage common.Hash // remember an account that has storage for seek test
	for _, acc := range accounts {
		addrHash := crypto.Keccak256Hash(acc.address.Bytes())
		expected := countStorageSlots(t, sdb, root, addrHash)

		storageIt, err := iteratee.NewStorageIterator(addrHash, common.Hash{})
		if err != nil {
			t.Fatalf("failed to create storage iterator for %x: %v", acc.address, err)
		}
		count := 0
		var prevHash common.Hash
		for storageIt.Next() {
			hash := storageIt.Hash()
			if count > 0 && bytes.Compare(prevHash.Bytes(), hash.Bytes()) >= 0 {
				t.Fatalf("storage hashes not ascending for %x", acc.address)
			}
			prevHash = hash
			if storageIt.Slot() == (common.Hash{}) {
				t.Fatalf("nil slot at %x", hash)
			}
			// Check key preimage resolution on first slot.
			if _, err := storageIt.Key(); err != nil {
				t.Fatal("Key() failed to resolve")
			}
			count++
		}
		if err := storageIt.Error(); err != nil {
			t.Fatalf("storage iteration error for %x: %v", acc.address, err)
		}
		storageIt.Release()

		if count != expected {
			t.Fatalf("account %x: %d slots, want %d", acc.address, count, expected)
		}
		if count > 0 {
			withStorage = addrHash
		}
	}

	// --- Seek: starting from second slot should skip the first ---
	if withStorage == (common.Hash{}) {
		t.Fatal("no account with storage found")
	}
	fullIt, err := iteratee.NewStorageIterator(withStorage, common.Hash{})
	if err != nil {
		t.Fatalf("failed to create full storage iterator: %v", err)
	}
	var slotHashes []common.Hash
	for fullIt.Next() {
		slotHashes = append(slotHashes, fullIt.Hash())
	}
	fullIt.Release()

	seekIt, err := iteratee.NewStorageIterator(withStorage, slotHashes[1])
	if err != nil {
		t.Fatalf("failed to create seeked storage iterator: %v", err)
	}
	seekCount := 0
	for seekIt.Next() {
		if bytes.Compare(seekIt.Hash().Bytes(), slotHashes[1].Bytes()) < 0 {
			t.Fatal("seeked storage iterator returned hash before start")
		}
		seekCount++
	}
	seekIt.Release()

	if seekCount != len(slotHashes)-1 {
		t.Fatalf("unexpected seeked storage count %d != %d", seekCount, len(slotHashes)-1)
	}
}

// countStorageSlots counts storage slots for an account by opening the
// storage trie directly.
func countStorageSlots(t *testing.T, sdb Database, root common.Hash, addrHash common.Hash) int {
	t.Helper()
	accTrie, err := trie.NewStateTrie(trie.StateTrieID(root), sdb.TrieDB())
	if err != nil {
		t.Fatalf("failed to open account trie: %v", err)
	}
	acct, err := accTrie.GetAccountByHash(addrHash)
	if err != nil || acct == nil || acct.Root == types.EmptyRootHash {
		return 0
	}
	storageTrie, err := trie.NewStateTrie(trie.StorageTrieID(root, addrHash, acct.Root), sdb.TrieDB())
	if err != nil {
		t.Fatalf("failed to open storage trie for %x: %v", addrHash, err)
	}
	it := trie.NewIterator(storageTrie.MustNodeIterator(nil))
	count := 0
	for it.Next() {
		count++
	}
	return count
}
