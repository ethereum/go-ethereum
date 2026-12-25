// Copyright 2022 The go-ethereum Authors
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

package pathdb

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/internal/testrand"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/trie/trienode"
	"github.com/holiman/uint256"
)

func updateTrie(db *Database, stateRoot common.Hash, addrHash common.Hash, root common.Hash, entries map[common.Hash][]byte) (common.Hash, *trienode.NodeSet) {
	var id *trie.ID
	if addrHash == (common.Hash{}) {
		id = trie.StateTrieID(stateRoot)
	} else {
		id = trie.StorageTrieID(stateRoot, addrHash, root)
	}
	tr, err := trie.New(id, db)
	if err != nil {
		panic(fmt.Errorf("failed to load trie, err: %w", err))
	}
	var deletes []common.Hash
	for key, val := range entries {
		if len(val) == 0 {
			deletes = append(deletes, key)
		} else {
			tr.Update(key.Bytes(), val)
		}
	}
	for _, key := range deletes {
		tr.Delete(key.Bytes())
	}
	return tr.Commit(false)
}

func generateAccount(storageRoot common.Hash) types.StateAccount {
	return types.StateAccount{
		Nonce:    uint64(rand.Intn(100)),
		Balance:  uint256.NewInt(rand.Uint64()),
		CodeHash: testrand.Bytes(32),
		Root:     storageRoot,
	}
}

const (
	createAccountOp int = iota
	modifyAccountOp
	deleteAccountOp
	resurrectAccountOp
	opLen
)

// genctx carries the generation context used within a single state transition.
type genctx struct {
	stateRoot     common.Hash
	accounts      map[common.Hash][]byte                    // Keyed by the hash of account address
	storages      map[common.Hash]map[common.Hash][]byte    // Keyed by the hash of account address and the hash of storage key
	accountOrigin map[common.Address][]byte                 // Keyed by the account address
	storageOrigin map[common.Address]map[common.Hash][]byte // Keyed by the account address and the hash of storage key
	nodes         *trienode.MergedNodeSet                   // Trie nodes produced from the state transition
}

func newCtx(stateRoot common.Hash) *genctx {
	return &genctx{
		stateRoot:     stateRoot,
		accounts:      make(map[common.Hash][]byte),
		storages:      make(map[common.Hash]map[common.Hash][]byte),
		accountOrigin: make(map[common.Address][]byte),
		storageOrigin: make(map[common.Address]map[common.Hash][]byte),
		nodes:         trienode.NewMergedNodeSet(),
	}
}

func (ctx *genctx) storageOriginSet(rawStorageKey bool, t *tester) map[common.Address]map[common.Hash][]byte {
	if !rawStorageKey {
		return ctx.storageOrigin
	}
	set := make(map[common.Address]map[common.Hash][]byte)
	for addr, storage := range ctx.storageOrigin {
		subset := make(map[common.Hash][]byte)
		for hash, val := range storage {
			key := t.hashPreimage(hash)
			subset[key] = val
		}
		set[addr] = subset
	}
	return set
}

type tester struct {
	db        *Database
	roots     []common.Hash
	nodes     []*trienode.MergedNodeSet
	states    []*StateSetWithOrigin
	preimages map[common.Hash][]byte

	// current state set
	accounts map[common.Hash][]byte                 // Keyed by the hash of account address
	storages map[common.Hash]map[common.Hash][]byte // Keyed by the hash of account address and the hash of storage key

	// state snapshots
	snapAccounts map[common.Hash]map[common.Hash][]byte                 // Keyed by the hash of account address
	snapStorages map[common.Hash]map[common.Hash]map[common.Hash][]byte // Keyed by the hash of account address and the hash of storage key

	// trienode snapshots
	snapNodes map[common.Hash]*trienode.MergedNodeSet
}

// testerConfig holds configuration parameters for running a test scenario.
type testerConfig struct {
	stateHistory uint64 // Number of historical states to retain
	layers       int    // Number of state transitions to generate for
	enableIndex  bool   // Enable state history indexing or not
	journalDir   string // Directory path for persisting journal files

	writeBuffer *int // Optional, the size of memory allocated for write buffer
	trieCache   *int // Optional, the size of memory allocated for trie cache
	stateCache  *int // Optional, the size of memory allocated for state cache

	kvdb    ethdb.KeyValueStore // Optional, the key-value store (default: a fresh in-memory one)
	ancient string              // Optional, the directory of the ancient store (default: a temporary one)

	asyncFlush bool // Flush the write buffer in background, as outside of tests
}

func (c *testerConfig) trieCacheSize() int {
	if c.trieCache != nil {
		return *c.trieCache
	}
	return 256 * 1024
}

func (c *testerConfig) stateCacheSize() int {
	if c.stateCache != nil {
		return *c.stateCache
	}
	return 256 * 1024
}

func (c *testerConfig) writeBufferSize() int {
	if c.writeBuffer != nil {
		return *c.writeBuffer
	}
	return 256 * 1024
}

func newTester(t *testing.T, config *testerConfig) *tester {
	kvdb, ancient := config.kvdb, config.ancient
	if kvdb == nil {
		kvdb = rawdb.NewMemoryDatabase()
	}
	if ancient == "" {
		ancient = t.TempDir()
	}
	var (
		disk, _ = rawdb.Open(kvdb, rawdb.OpenOptions{Ancient: ancient})
		db      = New(disk, &Config{
			StateHistory:        config.stateHistory,
			EnableStateIndexing: config.enableIndex,
			TrieCleanSize:       config.trieCacheSize(),
			StateCleanSize:      config.stateCacheSize(),
			WriteBufferSize:     config.writeBufferSize(),
			NoAsyncFlush:        !config.asyncFlush,
			JournalDirectory:    config.journalDir,
			NoHistoryIndexDelay: true,
		})

		obj = &tester{
			db:           db,
			preimages:    make(map[common.Hash][]byte),
			accounts:     make(map[common.Hash][]byte),
			storages:     make(map[common.Hash]map[common.Hash][]byte),
			snapAccounts: make(map[common.Hash]map[common.Hash][]byte),
			snapStorages: make(map[common.Hash]map[common.Hash]map[common.Hash][]byte),
			snapNodes:    make(map[common.Hash]*trienode.MergedNodeSet),
		}
	)
	for i := 0; i < config.layers; i++ {
		var parent = types.EmptyRootHash
		if len(obj.roots) != 0 {
			parent = obj.roots[len(obj.roots)-1]
		}
		root, nodes, states := obj.generate(parent, i > 6)

		if err := db.Update(root, parent, uint64(i), nodes, states); err != nil {
			panic(fmt.Errorf("failed to update state changes, err: %w", err))
		}
		obj.roots = append(obj.roots, root)
		obj.nodes = append(obj.nodes, nodes)
		obj.states = append(obj.states, states)
	}
	// Wait for the histories written in background
	if err := db.waitWrites(); err != nil {
		panic(fmt.Errorf("failed to write histories, err: %w", err))
	}
	return obj
}

func (t *tester) accountPreimage(hash common.Hash) common.Address {
	return common.BytesToAddress(t.preimages[hash])
}

func (t *tester) hashPreimage(hash common.Hash) common.Hash {
	return common.BytesToHash(t.preimages[hash])
}

func (t *tester) extend(layers int) {
	for i := 0; i < layers; i++ {
		var parent = types.EmptyRootHash
		if len(t.roots) != 0 {
			parent = t.roots[len(t.roots)-1]
		}
		root, nodes, states := t.generate(parent, true)
		if err := t.db.Update(root, parent, uint64(i), nodes, states); err != nil {
			panic(fmt.Errorf("failed to update state changes, err: %w", err))
		}
		t.roots = append(t.roots, root)
		t.nodes = append(t.nodes, nodes)
		t.states = append(t.states, states)
	}
}

func (t *tester) release() {
	t.db.Close()
	t.db.diskdb.Close()
}

func (t *tester) randAccount() (common.Address, []byte) {
	for addrHash, account := range t.accounts {
		return t.accountPreimage(addrHash), account
	}
	return common.Address{}, nil
}

func (t *tester) generateStorage(ctx *genctx, addr common.Address) common.Hash {
	var (
		addrHash = crypto.Keccak256Hash(addr.Bytes())
		storage  = make(map[common.Hash][]byte)
		origin   = make(map[common.Hash][]byte)
	)
	for i := 0; i < 10; i++ {
		v, _ := rlp.EncodeToBytes(common.TrimLeftZeroes(testrand.Bytes(32)))
		key := testrand.Bytes(32)
		hash := crypto.Keccak256Hash(key)
		t.preimages[hash] = key

		storage[hash] = v
		origin[hash] = nil
	}
	root, set := updateTrie(t.db, ctx.stateRoot, addrHash, types.EmptyRootHash, storage)

	ctx.storages[addrHash] = storage
	ctx.storageOrigin[addr] = origin
	ctx.nodes.Merge(set)
	return root
}

func (t *tester) mutateStorage(ctx *genctx, addr common.Address, root common.Hash) common.Hash {
	var (
		addrHash = crypto.Keccak256Hash(addr.Bytes())
		storage  = make(map[common.Hash][]byte)
		origin   = make(map[common.Hash][]byte)
	)
	for hash, val := range t.storages[addrHash] {
		origin[hash] = val
		storage[hash] = nil

		if len(origin) == 3 {
			break
		}
	}
	for i := 0; i < 3; i++ {
		v, _ := rlp.EncodeToBytes(common.TrimLeftZeroes(testrand.Bytes(32)))
		key := testrand.Bytes(32)
		hash := crypto.Keccak256Hash(key)
		t.preimages[hash] = key

		storage[hash] = v
		origin[hash] = nil
	}
	root, set := updateTrie(t.db, ctx.stateRoot, crypto.Keccak256Hash(addr.Bytes()), root, storage)

	ctx.storages[addrHash] = storage
	ctx.storageOrigin[addr] = origin
	ctx.nodes.Merge(set)
	return root
}

func (t *tester) clearStorage(ctx *genctx, addr common.Address, root common.Hash) common.Hash {
	var (
		addrHash = crypto.Keccak256Hash(addr.Bytes())
		storage  = make(map[common.Hash][]byte)
		origin   = make(map[common.Hash][]byte)
	)
	for hash, val := range t.storages[addrHash] {
		origin[hash] = val
		storage[hash] = nil
	}
	root, set := updateTrie(t.db, ctx.stateRoot, addrHash, root, storage)
	if root != types.EmptyRootHash {
		panic("failed to clear storage trie")
	}
	ctx.storages[addrHash] = storage
	ctx.storageOrigin[addr] = origin
	ctx.nodes.Merge(set)
	return root
}

func (t *tester) resurrectStorage(ctx *genctx, addr common.Address, old map[common.Hash][]byte) common.Hash {
	var (
		addrHash = crypto.Keccak256Hash(addr.Bytes())
		storage  = make(map[common.Hash][]byte)
		origin   = make(map[common.Hash][]byte)
	)
	for i := 0; i < 3; i++ {
		v, _ := rlp.EncodeToBytes(common.TrimLeftZeroes(testrand.Bytes(32)))
		key := testrand.Bytes(32)
		hash := crypto.Keccak256Hash(key)
		t.preimages[hash] = key

		storage[hash] = v
		origin[hash] = nil
	}
	var cnt int
	for khash := range old {
		cnt += 1
		v, _ := rlp.EncodeToBytes(common.TrimLeftZeroes(testrand.Bytes(32)))

		storage[khash] = v
		origin[khash] = old[khash]
		if cnt >= 3 {
			break
		}
	}
	root, set := updateTrie(t.db, ctx.stateRoot, addrHash, types.EmptyRootHash, storage)

	maps.Copy(ctx.storages[addrHash], storage)
	if ctx.storageOrigin[addr] == nil {
		ctx.storageOrigin[addr] = make(map[common.Hash][]byte)
	}
	for k, v := range origin {
		if _, exists := ctx.storageOrigin[addr][k]; !exists {
			ctx.storageOrigin[addr][k] = v
		}
	}
	ctx.nodes.Merge(set)
	return root
}

func (t *tester) generate(parent common.Hash, rawStorageKey bool) (common.Hash, *trienode.MergedNodeSet, *StateSetWithOrigin) {
	var (
		ctx       = newCtx(parent)
		dirties   = make(map[common.Hash]struct{})
		deleted   = make(map[common.Address]struct{})
		resurrect = make(map[common.Address]struct{})
	)
	for i := 0; i < 20; i++ {
		// Start with account creation always
		op := createAccountOp
		if i > 0 {
			op = rand.Intn(opLen)
		}
		switch op {
		case createAccountOp:
			// account creation
			addr := testrand.Address()
			addrHash := crypto.Keccak256Hash(addr.Bytes())

			// Short circuit if the account was already existent
			if _, ok := t.accounts[addrHash]; ok {
				continue
			}
			// Short circuit if the account has been modified within the same transition
			if _, ok := dirties[addrHash]; ok {
				continue
			}
			dirties[addrHash] = struct{}{}

			root := t.generateStorage(ctx, addr)
			ctx.accounts[addrHash] = types.SlimAccountRLP(generateAccount(root))
			ctx.accountOrigin[addr] = nil
			t.preimages[addrHash] = addr.Bytes()

		case modifyAccountOp:
			// account mutation
			addr, account := t.randAccount()
			if addr == (common.Address{}) {
				continue
			}
			addrHash := crypto.Keccak256Hash(addr.Bytes())

			// short circuit if the account has been modified within the same transition
			if _, ok := dirties[addrHash]; ok {
				continue
			}
			dirties[addrHash] = struct{}{}

			// Leave the storage of some accounts unchanged, as a balance
			// or nonce change does.
			acct, _ := types.FullAccount(account)
			stRoot := acct.Root
			if rand.Intn(2) == 0 {
				stRoot = t.mutateStorage(ctx, addr, acct.Root)
			}
			newAccount := types.SlimAccountRLP(generateAccount(stRoot))

			ctx.accounts[addrHash] = newAccount
			ctx.accountOrigin[addr] = account

		case deleteAccountOp:
			// account deletion
			addr, account := t.randAccount()
			if addr == (common.Address{}) {
				continue
			}
			addrHash := crypto.Keccak256Hash(addr.Bytes())

			// short circuit if the account has been modified within the same transition
			if _, ok := dirties[addrHash]; ok {
				continue
			}
			dirties[addrHash] = struct{}{}
			deleted[addr] = struct{}{}

			acct, _ := types.FullAccount(account)
			if acct.Root != types.EmptyRootHash {
				t.clearStorage(ctx, addr, acct.Root)
			}
			ctx.accounts[addrHash] = nil
			ctx.accountOrigin[addr] = account

		case resurrectAccountOp:
			if len(deleted) == 0 {
				continue
			}
			addresses := slices.Collect(maps.Keys(deleted))
			addr := addresses[rand.Intn(len(addresses))]
			if _, exist := resurrect[addr]; exist {
				continue
			}
			resurrect[addr] = struct{}{}

			addrHash := crypto.Keccak256Hash(addr.Bytes())
			root := t.resurrectStorage(ctx, addr, t.storages[addrHash])
			ctx.accounts[addrHash] = types.SlimAccountRLP(generateAccount(root))
			if _, exist := ctx.accountOrigin[addr]; !exist {
				ctx.accountOrigin[addr] = nil
			}
			t.preimages[addrHash] = addr.Bytes()
		}
	}
	root, set := updateTrie(t.db, parent, common.Hash{}, parent, ctx.accounts)
	ctx.nodes.Merge(set)

	// Save state snapshot before commit
	t.snapAccounts[parent] = copyAccounts(t.accounts)
	t.snapStorages[parent] = copyStorages(t.storages)
	t.snapNodes[parent] = ctx.nodes

	// Commit all changes to live state set
	for addrHash, account := range ctx.accounts {
		if len(account) == 0 {
			delete(t.accounts, addrHash)
		} else {
			t.accounts[addrHash] = account
		}
	}
	for addrHash, slots := range ctx.storages {
		if _, ok := t.storages[addrHash]; !ok {
			t.storages[addrHash] = make(map[common.Hash][]byte)
		}
		for sHash, slot := range slots {
			if len(slot) == 0 {
				delete(t.storages[addrHash], sHash)
			} else {
				t.storages[addrHash][sHash] = slot
			}
		}
		if len(t.storages[addrHash]) == 0 {
			delete(t.storages, addrHash)
		}
	}
	storageOrigin := ctx.storageOriginSet(rawStorageKey, t)
	return root, ctx.nodes, NewStateSetWithOrigin(ctx.accounts, ctx.storages, ctx.accountOrigin, storageOrigin, rawStorageKey)
}

// lastHash returns the latest root hash, or empty if nothing is cached.
func (t *tester) lastHash() common.Hash {
	if len(t.roots) == 0 {
		return common.Hash{}
	}
	return t.roots[len(t.roots)-1]
}

func (t *tester) verifyState(root common.Hash) error {
	tr, err := trie.New(trie.StateTrieID(root), t.db)
	if err != nil {
		return err
	}
	for addrHash, account := range t.snapAccounts[root] {
		blob, err := tr.Get(addrHash.Bytes())
		if err != nil || !bytes.Equal(blob, account) {
			return fmt.Errorf("account is mismatched: %w", err)
		}
	}
	for addrHash, slots := range t.snapStorages[root] {
		blob := t.snapAccounts[root][addrHash]
		if len(blob) == 0 {
			return fmt.Errorf("account %x is missing", addrHash)
		}
		account := new(types.StateAccount)
		if err := rlp.DecodeBytes(blob, account); err != nil {
			return err
		}
		storageIt, err := trie.New(trie.StorageTrieID(root, addrHash, account.Root), t.db)
		if err != nil {
			return err
		}
		for hash, slot := range slots {
			blob, err := storageIt.Get(hash.Bytes())
			if err != nil || !bytes.Equal(blob, slot) {
				return fmt.Errorf("slot is mismatched: %w", err)
			}
		}
	}
	return nil
}

// verifyFlatState checks the flat state of the given root against the recorded
// state, including the absence of the accounts and slots recorded at other
// roots only.
func (t *tester) verifyFlatState(root common.Hash) error {
	reader, err := t.db.StateReader(root)
	if err != nil {
		return err
	}
	for _, accounts := range t.snapAccounts {
		for addrHash := range accounts {
			account, err := reader.Account(addrHash)
			if err != nil {
				return err
			}
			var blob []byte
			if account != nil {
				slim, err := rlp.EncodeToBytes(account)
				if err != nil {
					return err
				}
				if blob, err = types.FullAccountRLP(slim); err != nil {
					return err
				}
			}
			if want := t.snapAccounts[root][addrHash]; !bytes.Equal(blob, want) {
				return fmt.Errorf("flat account %x is %x, want %x", addrHash, blob, want)
			}
		}
	}
	for _, storages := range t.snapStorages {
		for addrHash, slots := range storages {
			for slotHash := range slots {
				blob, err := reader.Storage(addrHash, slotHash)
				if err != nil {
					return err
				}
				if want := t.snapStorages[root][addrHash][slotHash]; !bytes.Equal(blob, want) {
					return fmt.Errorf("flat slot %x of %x is %x, want %x", slotHash, addrHash, blob, want)
				}
			}
		}
	}
	return nil
}

func (t *tester) verifyHistory() error {
	bottom := t.bottomIndex()
	for i, root := range t.roots {
		// The state history related to the state above disk layer should not exist.
		if i > bottom {
			_, err := readStateHistory(t.db.stateFreezer, uint64(i+1))
			if err == nil {
				return errors.New("unexpected state history")
			}
			continue
		}
		// The state history related to the state below or equal to the disk layer
		// should exist.
		obj, err := readStateHistory(t.db.stateFreezer, uint64(i+1))
		if err != nil {
			return err
		}
		parent := types.EmptyRootHash
		if i != 0 {
			parent = t.roots[i-1]
		}
		if obj.meta.parent != parent {
			return fmt.Errorf("unexpected parent, want: %x, got: %x", parent, obj.meta.parent)
		}
		if obj.meta.root != root {
			return fmt.Errorf("unexpected root, want: %x, got: %x", root, obj.meta.root)
		}
	}
	return nil
}

// bottomIndex returns the index of current disk layer.
func (t *tester) bottomIndex() int {
	bottom := t.db.tree.bottom()
	for i := 0; i < len(t.roots); i++ {
		if t.roots[i] == bottom.rootHash() {
			return i
		}
	}
	return -1
}

func TestDatabaseRollback(t *testing.T) {
	// Redefine the diff layer depth allowance for faster testing.
	maxDiffLayers = 4
	defer func() {
		maxDiffLayers = 128
	}()

	tester := newTester(t, &testerConfig{layers: 32})
	defer tester.release()

	if err := tester.verifyHistory(); err != nil {
		t.Fatalf("Invalid state history, err: %v", err)
	}
	// Revert database from top to bottom
	for i := tester.bottomIndex(); i >= 0; i-- {
		parent := types.EmptyRootHash
		if i > 0 {
			parent = tester.roots[i-1]
		}
		if err := tester.db.Recover(parent); err != nil {
			t.Fatalf("Failed to revert db, err: %v", err)
		}
		if i > 0 {
			if err := tester.verifyState(parent); err != nil {
				t.Fatalf("Failed to verify state, err: %v", err)
			}
		}
	}
	if tester.db.tree.len() != 1 {
		t.Fatal("Only disk layer is expected")
	}
	// Revert in growing jumps, which merges the persisted state histories.
	for _, index := range []bool{false, true} {
		t.Run(fmt.Sprintf("jumps-index-%v", index), func(t *testing.T) {
			testDatabaseRollbackJumps(t, index)
		})
	}
}

func testDatabaseRollbackJumps(t *testing.T, index bool) {
	tester := newTester(t, &testerConfig{layers: 32, enableIndex: index})
	defer tester.release()
	if index {
		waitIndexInit(t, tester.db)
	}
	for i, jump := tester.bottomIndex(), 1; i >= 0; jump *= 3 {
		j := max(i-jump, -1)
		root := types.EmptyRootHash
		if j >= 0 {
			root = tester.roots[j]
		}
		if err := tester.db.Recover(root); err != nil {
			t.Fatalf("Failed to revert from %d to %d: %v", i, j, err)
		}
		id := tester.db.tree.bottom().stateID()
		if id != uint64(j+1) {
			t.Fatalf("State id %d after reverting to %d", id, j)
		}
		// Transitions still in the write buffer are reverted there, and the
		// persistent state stays at the last flush.
		stored := rawdb.ReadPersistentStateID(tester.db.diskdb)
		if stored > id || (stored != id && tester.db.tree.bottom().buffer.empty()) {
			t.Fatalf("Persistent state id %d, state id %d", stored, id)
		}
		if head, _ := tester.db.stateFreezer.Ancients(); head != id {
			t.Fatalf("State history head %d, want %d", head, id)
		}
		if j < 0 {
			if index && loadIndexMetadata(tester.db.diskdb, typeStateHistory) != nil {
				t.Fatal("State history index left after reverting to the empty state")
			}
			break
		}
		if err := tester.verifyState(root); err != nil {
			t.Fatalf("Invalid state at %d: %v", j, err)
		}
		if index {
			if last := loadIndexMetadata(tester.db.diskdb, typeStateHistory).Last; last != id {
				t.Fatalf("State history indexed up to %d, want %d", last, id)
			}
			hr := newStateHistoryReader(tester.db.diskdb, tester.db.stateFreezer, nil)
			for k := 0; k < j; k++ {
				if err := checkHistoricalState(tester, tester.roots[k], uint64(k+1), hr); err != nil {
					t.Fatalf("Invalid historical state %d after reverting to %d: %v", k, j, err)
				}
			}
		}
		i = j
	}
}

// waitIndexInit waits for the initial indexing of the state histories, after
// which they are indexed and unindexed synchronously.
func waitIndexInit(t *testing.T, db *Database) {
	t.Helper()
	select {
	case <-db.stateIndexer.initer.done:
	case <-time.After(time.Minute):
		t.Fatal("State history indexing timed out")
	}
}

// TestReadMergedStateHistory checks that a merged state history holds, for each
// entry it touches, the value in the prev-state of the oldest history merged,
// and that the merge stops at the storage key format change and the size limit.
func TestReadMergedStateHistory(t *testing.T) {
	// Redefine the diff layer depth allowance for faster testing.
	maxDiffLayers = 4
	defer func(size int) {
		maxDiffLayers = 128
		maxRevertBatchSize = size
	}(maxRevertBatchSize)

	tester := newTester(t, &testerConfig{layers: 32})
	defer tester.release()

	bottom := tester.db.tree.bottom().stateID()
	for last := uint64(1); last <= bottom; last++ {
		for _, count := range []uint64{1, 2, 7, last} {
			h, n, err := readMergedStateHistory(tester.db.stateFreezer, last, count)
			if err != nil {
				t.Fatalf("last %d, count %d: %v", last, count, err)
			}
			// The first seven histories use hashed storage keys, the rest
			// raw ones: a merge stops at the change.
			want := min(count, last)
			if last > 7 {
				want = min(want, last-7)
			}
			if n != want {
				t.Fatalf("last %d, count %d: merged %d histories, want %d", last, count, n, want)
			}
			parent := types.EmptyRootHash
			if last > n {
				parent = tester.roots[last-n-1]
			}
			if h.meta.root != tester.roots[last-1] || h.meta.parent != parent {
				t.Fatalf("last %d, count %d: merged history spans %x to %x, want %x to %x", last, count, h.meta.parent, h.meta.root, parent, tester.roots[last-1])
			}
			for addr, blob := range h.accounts {
				addrHash := crypto.Keccak256Hash(addr.Bytes())
				if len(blob) != 0 {
					full, err := types.FullAccountRLP(blob)
					if err != nil {
						t.Fatal(err)
					}
					blob = full
				}
				if !bytes.Equal(blob, tester.snapAccounts[parent][addrHash]) {
					t.Fatalf("last %d, count %d: account %x is %x, want %x", last, count, addr, blob, tester.snapAccounts[parent][addrHash])
				}
			}
			for addr, slots := range h.storages {
				addrHash := crypto.Keccak256Hash(addr.Bytes())
				for key, blob := range slots {
					if h.meta.version != stateHistoryV0 {
						key = crypto.Keccak256Hash(key.Bytes())
					}
					if !bytes.Equal(blob, tester.snapStorages[parent][addrHash][key]) {
						t.Fatalf("last %d, count %d: slot %x of %x is %x, want %x", last, count, key, addr, blob, tester.snapStorages[parent][addrHash][key])
					}
				}
			}
		}
	}
	// The size limit counts every history merged, but the newest one is
	// always taken.
	encoded := func(id uint64) int {
		_, accountIndexes, storageIndexes, accountData, storageData, err := rawdb.ReadStateHistory(tester.db.stateFreezer, id)
		if err != nil {
			t.Fatal(err)
		}
		return len(accountIndexes) + len(storageIndexes) + len(accountData) + len(storageData)
	}
	two := encoded(bottom) + encoded(bottom-1)
	for _, c := range []struct {
		size int
		want uint64
	}{{two, 2}, {two - 1, 1}, {1, 1}} {
		maxRevertBatchSize = c.size
		_, n, err := readMergedStateHistory(tester.db.stateFreezer, bottom, 3)
		if err != nil {
			t.Fatal(err)
		}
		if n != c.want {
			t.Fatalf("size limit %d: merged %d histories, want %d", c.size, n, c.want)
		}
	}
}

// TestDatabaseRollbackBatchedReopen checks startup repair after a partial
// rollback and state consistency after a completed rollback.
func TestDatabaseRollbackBatchedReopen(t *testing.T) {
	// Redefine the diff layer depth allowance for faster testing.
	maxDiffLayers = 4
	defer func() {
		maxDiffLayers = 128
	}()
	tester := newTester(t, &testerConfig{layers: 64, enableIndex: true})
	defer tester.release()
	waitIndexInit(t, tester.db)

	reopen := func() {
		if err := tester.db.Close(); err != nil {
			t.Fatal(err)
		}
		tester.db = New(tester.db.diskdb, tester.db.config)
	}
	check := func(stage string, want uint64) {
		dl := tester.db.tree.bottom()
		if id := dl.stateID(); id != want {
			t.Fatalf("%s: state id %d, want %d", stage, id, want)
		}
		if stored := rawdb.ReadPersistentStateID(tester.db.diskdb); stored != want {
			t.Fatalf("%s: persistent state id %d, want %d", stage, stored, want)
		}
		if head, _ := tester.db.stateFreezer.Ancients(); head != want {
			t.Fatalf("%s: state history head %d, want %d", stage, head, want)
		}
		if dl.rootHash() != tester.roots[want-1] {
			t.Fatalf("%s: disk layer root %x, want %x", stage, dl.rootHash(), tester.roots[want-1])
		}
		if err := tester.verifyState(dl.rootHash()); err != nil {
			t.Fatalf("%s: invalid state: %v", stage, err)
		}
		if err := tester.verifyFlatState(dl.rootHash()); err != nil {
			t.Fatalf("%s: invalid flat state: %v", stage, err)
		}
		waitIndexInit(t, tester.db)
		if last := loadIndexMetadata(tester.db.diskdb, typeStateHistory).Last; last != want {
			t.Fatalf("%s: state history indexed up to %d, want %d", stage, last, want)
		}
		hr := newStateHistoryReader(tester.db.diskdb, tester.db.stateFreezer, nil)
		for k := uint64(0); k+1 < want; k++ {
			if err := checkHistoricalState(tester, tester.roots[k], k+1, hr); err != nil {
				t.Fatalf("%s: invalid historical state %d: %v", stage, k, err)
			}
		}
	}
	// Revert what the write buffer holds one by one and then a merged batch,
	// as Recover does, but stop before the final sync and truncation.
	interrupted, err := func() (uint64, error) {
		if err := tester.db.waitWrites(); err != nil {
			return 0, err
		}
		tester.db.lock.Lock()
		defer tester.db.lock.Unlock()

		dl := tester.db.tree.bottom()
		for !dl.buffer.empty() {
			h, err := readStateHistory(tester.db.stateFreezer, dl.stateID())
			if err != nil {
				return 0, err
			}
			if dl, err = dl.revert(h, 1); err != nil {
				return 0, err
			}
			tester.db.tree.init(dl)
		}
		h, n, err := readMergedStateHistory(tester.db.stateFreezer, dl.stateID(), 7)
		if err != nil {
			return 0, err
		}
		if n != 7 {
			return 0, fmt.Errorf("merged %d histories, want 7", n)
		}
		if dl, err = dl.revert(h, n); err != nil {
			return 0, err
		}
		tester.db.tree.init(dl)
		return dl.stateID(), nil
	}()
	if err != nil {
		t.Fatal(err)
	}

	reopen()
	check("interrupted", interrupted)

	// Recover the rest of the way down, in merged batches, and reopen again.
	target := interrupted / 2
	if err := tester.db.Recover(tester.roots[target-1]); err != nil {
		t.Fatal(err)
	}
	reopen()
	check("recovered", target)
}

func TestDatabaseRecoverable(t *testing.T) {
	// Redefine the diff layer depth allowance for faster testing.
	maxDiffLayers = 4
	defer func() {
		maxDiffLayers = 128
	}()

	var (
		tester = newTester(t, &testerConfig{layers: 12})
		index  = tester.bottomIndex()
	)
	defer tester.release()

	var cases = []struct {
		root   common.Hash
		expect bool
	}{
		// Unknown state should be unrecoverable
		{common.Hash{0x1}, false},

		// Initial state should be recoverable
		{types.EmptyRootHash, true},

		// common.Hash{} is not a valid state root for revert
		{common.Hash{}, false},

		// Layers below current disk layer are recoverable
		{tester.roots[index-1], true},

		// Disk layer itself is not recoverable, since it's
		// available for accessing.
		{tester.roots[index], false},

		// Layers above current disk layer are not recoverable
		// since they are available for accessing.
		{tester.roots[index+1], false},
	}
	for i, c := range cases {
		result := tester.db.Recoverable(c.root)
		if result != c.expect {
			t.Fatalf("case: %d, unexpected result, want %t, got %t", i, c.expect, result)
		}
	}
}

// TestRecoverableDisabled checks that a database disabled for state sync
// reports nothing as recoverable, matching Recover which refuses to roll
// back mid-sync. Regression test for a snap-sync restart crash loop: during
// chain repair Recoverable returned true while Recover returned
// errDatabaseWaitSync, so setHeadBeyondRoot tripped a log.Crit.
func TestRecoverableDisabled(t *testing.T) {
	maxDiffLayers = 4
	defer func() { maxDiffLayers = 128 }()

	tester := newTester(t, &testerConfig{layers: 12})
	defer tester.release()

	// A state below the disk layer is recoverable while the database is active.
	root := tester.roots[tester.bottomIndex()-1]
	if !tester.db.Recoverable(root) {
		t.Fatalf("state below the disk layer should be recoverable while active")
	}
	// Disable the database to simulate an interrupted, still-running snap sync.
	if err := tester.db.Disable(); err != nil {
		t.Fatalf("failed to disable database: %v", err)
	}
	// Recover refuses while the sync is in progress.
	if err := tester.db.Recover(root); !errors.Is(err, errDatabaseWaitSync) {
		t.Fatalf("Recover: want errDatabaseWaitSync, got %v", err)
	}
	// Recoverable must agree, otherwise chain repair enters a Recover it
	// believes is safe and crashes on the waitSync error.
	if tester.db.Recoverable(root) {
		t.Fatalf("disabled database must not report any state as recoverable")
	}
}

func TestExecuteRollback(t *testing.T) {
	// Redefine the diff layer depth allowance for faster testing.
	maxDiffLayers = 4
	defer func() {
		maxDiffLayers = 128
	}()

	tester := newTester(t, &testerConfig{layers: 32})
	defer tester.release()

	// Revert database from top to bottom
	for i := tester.bottomIndex(); i >= 0; i-- {
		dl := tester.db.tree.bottom()
		h, err := readStateHistory(tester.db.stateFreezer, dl.stateID())
		if err != nil {
			t.Fatalf("Failed to read history, err: %v", err)
		}
		nodes, err := ApplyStateHistory(tester.db, h.meta.parent, h.meta.root, h.meta.version == stateHistoryV1, h.accounts, h.storages, 1)
		if err != nil {
			t.Fatalf("Failed to apply history, err: %v", err)
		}

		// Verify the produced node set, ensuring they are aligned with the
		// tracked dirty nodes.
		want := tester.snapNodes[h.meta.parent]
		if len(nodes) != len(want.Sets) {
			t.Fatalf("Unexpected node sets, want: %d, got: %d", len(want.Sets), len(nodes))
		}
		for owner, setA := range nodes {
			setB, ok := want.Sets[owner]
			if !ok {
				t.Fatalf("Excessive nodeset, %x", owner)
			}
			if len(setA) != len(setB.Origins) {
				t.Fatalf("Unexpected origins, want: %d, got: %d", len(setA), len(setB.Origins))
			}
			for k, nA := range setA {
				nB, ok := setB.Origins[k]
				if !ok {
					t.Fatalf("Excessive node, %v", []byte(k))
				}
				if !bytes.Equal(nA.Blob, nB) {
					t.Fatalf("Unexpected node value, want: %v, got: %v", nA.Blob, nB)
				}
			}
		}

		if err := tester.db.Recover(h.meta.parent); err != nil {
			t.Fatalf("Failed to recover db, err: %v", err)
		}
	}
}

func TestDisable(t *testing.T) {
	// Redefine the diff layer depth allowance for faster testing.
	maxDiffLayers = 4
	defer func() {
		maxDiffLayers = 128
	}()

	tester := newTester(t, &testerConfig{layers: 32})
	defer tester.release()

	stored := crypto.Keccak256Hash(rawdb.ReadAccountTrieNode(tester.db.diskdb, nil))
	if err := tester.db.Disable(); err != nil {
		t.Fatalf("Failed to deactivate database: %v", err)
	}
	if err := tester.db.Enable(types.EmptyRootHash); err == nil {
		t.Fatal("Invalid activation should be rejected")
	}
	if err := tester.db.Enable(stored); err != nil {
		t.Fatalf("Failed to activate database: %v", err)
	}

	// Ensure all trie histories are removed
	n, err := tester.db.stateFreezer.Ancients()
	if err != nil {
		t.Fatal("Failed to clean state history")
	}
	if n != 0 {
		t.Fatal("Failed to clean state history")
	}
	// Verify layer tree structure, single disk layer is expected
	if tester.db.tree.len() != 1 {
		t.Fatalf("Extra layer kept %d", tester.db.tree.len())
	}
	if tester.db.tree.bottom().rootHash() != stored {
		t.Fatalf("Root hash is not matched exp %x got %x", stored, tester.db.tree.bottom().rootHash())
	}
}

// TestAdoptSyncedState verifies that AdoptSyncedState rejects a wrong root,
// writes the on-disk markers that say the snapshot is already complete,
// leaves a single fresh disk layer with no generator attached, and clears
// out stale state histories.
func TestAdoptSyncedState(t *testing.T) {
	maxDiffLayers = 4
	defer func() {
		maxDiffLayers = 128
	}()

	tester := newTester(t, &testerConfig{layers: 12})
	defer tester.release()

	// Push everything down to disk so the trie root is the persistent root.
	if err := tester.db.Commit(tester.lastHash(), false); err != nil {
		t.Fatalf("Failed to commit, err: %v", err)
	}
	stored := crypto.Keccak256Hash(rawdb.ReadAccountTrieNode(tester.db.diskdb, nil))

	// Mimic the snap-syncing state.
	if err := tester.db.Disable(); err != nil {
		t.Fatalf("Failed to disable database: %v", err)
	}
	// Mismatched root must be rejected.
	if err := tester.db.AdoptSyncedState(types.EmptyRootHash); err == nil {
		t.Fatal("Mismatched root should be rejected")
	}
	if err := tester.db.AdoptSyncedState(stored); err != nil {
		t.Fatalf("AdoptSyncedState failed: %v", err)
	}

	// On-disk markers reflect a completed snapshot.
	if got := rawdb.ReadSnapshotRoot(tester.db.diskdb); got != stored {
		t.Fatalf("SnapshotRoot mismatch: got %x want %x", got, stored)
	}
	if blob := rawdb.ReadSnapshotGenerator(tester.db.diskdb); len(blob) == 0 {
		t.Fatal("Generator journal not written")
	} else {
		var entry journalGenerator
		if err := rlp.DecodeBytes(blob, &entry); err != nil {
			t.Fatalf("Failed to decode generator journal: %v", err)
		}
		if !entry.Done {
			t.Fatal("Generator journal should be marked Done")
		}
		// RLP turns a nil slice into an empty one on decode, so check length.
		if len(entry.Marker) != 0 {
			t.Fatalf("Generator marker should be empty, got %x", entry.Marker)
		}
	}
	if rawdb.ReadSnapSyncStatusFlag(tester.db.diskdb) != rawdb.StateSyncFinished {
		t.Fatal("Sync-status flag should be StateSyncFinished")
	}
	if tester.db.waitSync {
		t.Fatal("waitSync should be false after adopt")
	}

	// State histories are purged.
	if n, err := tester.db.stateFreezer.Ancients(); err != nil || n != 0 {
		t.Fatalf("State histories not purged: count=%d err=%v", n, err)
	}

	// Layer tree has a single disk layer with no generator attached.
	if got := tester.db.tree.len(); got != 1 {
		t.Fatalf("Expected single layer, got %d", got)
	}
	dl := tester.db.tree.bottom()
	if dl.rootHash() != stored {
		t.Fatalf("Disk layer root mismatch: got %x want %x", dl.rootHash(), stored)
	}
	if dl.generator != nil {
		t.Fatal("Disk layer should have no generator after adopt")
	}
	if dl.genMarker() != nil {
		t.Fatal("genMarker should be nil after adopt")
	}
}

// syncTracker is an in-memory key-value store that remembers its content as of
// the last SyncKeyValue: what a crash leaves behind when writes are not synced,
// as with Pebble in geth. The freezers write their files directly.
type syncTracker struct {
	ethdb.KeyValueStore
	synced map[string][]byte
}

func newSyncTracker() *syncTracker {
	return &syncTracker{
		KeyValueStore: memorydb.New(),
		synced:        make(map[string][]byte),
	}
}

func (s *syncTracker) SyncKeyValue() error {
	s.synced = make(map[string][]byte)

	it := s.NewIterator(nil, nil)
	defer it.Release()

	for it.Next() {
		s.synced[string(it.Key())] = common.CopyBytes(it.Value())
	}
	return it.Error()
}

// crash returns a key-value store holding the content as of the last sync.
func (s *syncTracker) crash() ethdb.KeyValueStore {
	db := memorydb.New()
	for k, v := range s.synced {
		db.Put([]byte(k), v)
	}
	return db
}

// crashOnReset takes the crash state of the key-value store when the freezer is
// reset. The reset can survive a crash that loses the unsynced key-value writes:
// a crash right after it keeps the reset, and of the key-value writes only those
// synced before it.
type crashOnReset struct {
	ethdb.ResettableAncientStore
	crash func()
}

func (f *crashOnReset) Reset() error {
	f.crash()
	return f.ResettableAncientStore.Reset()
}

// TestReactivationCrash checks that the database can be opened after a crash
// right after its reactivation at the end of a state sync purged the state
// histories: the persistent state id reset and the removal of the history index
// must reach the disk before the freezer is reset.
func TestReactivationCrash(t *testing.T) {
	maxDiffLayers = 4
	defer func() {
		maxDiffLayers = 128
	}()

	var (
		kvdb    = newSyncTracker()
		ancient = t.TempDir()
		tester  = newTester(t, &testerConfig{layers: 12, kvdb: kvdb, ancient: ancient})

		released bool
		addr     = common.Hash{0xaa}
		slot     = common.Hash{0xbb}
	)
	defer func() {
		if !released {
			tester.release()
		}
	}()
	// Persist everything: a state id above zero, state histories and an index
	// over them, all on disk.
	if err := tester.db.Commit(tester.lastHash(), false); err != nil {
		t.Fatalf("Failed to commit, err: %v", err)
	}
	storeIndexMetadata(kvdb, typeStateHistory, rawdb.ReadPersistentStateID(kvdb))
	rawdb.WriteAccountHistoryIndex(kvdb, addr, []byte{1})
	rawdb.WriteAccountHistoryIndexBlock(kvdb, addr, 0, []byte{1})
	rawdb.WriteStorageHistoryIndex(kvdb, addr, slot, []byte{1})
	rawdb.WriteStorageHistoryIndexBlock(kvdb, addr, slot, 0, []byte{1})
	if err := kvdb.SyncKeyValue(); err != nil {
		t.Fatalf("Failed to sync, err: %v", err)
	}
	if rawdb.ReadPersistentStateID(kvdb) == 0 {
		t.Fatal("Persistent state id should be above zero")
	}
	stored := crypto.Keccak256Hash(rawdb.ReadAccountTrieNode(tester.db.diskdb, nil))

	// A state sync ends with the reactivation, and the machine crashes right
	// after the freezer reset: only the key-value writes synced before it
	// survive, the freezers keep their files.
	var crashed ethdb.KeyValueStore
	tester.db.stateFreezer = &crashOnReset{
		tester.db.stateFreezer,
		func() { crashed = kvdb.crash() },
	}
	if err := tester.db.Disable(); err != nil {
		t.Fatalf("Failed to disable database: %v", err)
	}
	if err := tester.db.Enable(stored); err != nil {
		t.Fatalf("Failed to enable database: %v", err)
	}
	if crashed == nil {
		t.Fatal("The state histories weren't purged")
	}
	tester.release()
	released = true

	disk, err := rawdb.Open(crashed, rawdb.OpenOptions{Ancient: ancient})
	if err != nil {
		t.Fatalf("Failed to reopen database: %v", err)
	}
	defer disk.Close()

	// No index of the purged histories may be left to be taken for new ones.
	if loadIndexMetadata(disk, typeStateHistory) != nil {
		t.Error("Index metadata of the purged state histories survived the crash")
	}
	if rawdb.ReadAccountHistoryIndex(disk, addr) != nil || rawdb.ReadAccountHistoryIndexBlock(disk, addr, 0) != nil ||
		rawdb.ReadStorageHistoryIndex(disk, addr, slot) != nil || rawdb.ReadStorageHistoryIndexBlock(disk, addr, slot, 0) != nil {
		t.Error("Index entries of the purged state histories survived the crash")
	}
	// The history repair at startup must accept the persisted state id.
	states, _, err := repairHistory(disk, false, rawdb.ReadPersistentStateID(disk), false)
	if err != nil {
		t.Fatalf("Database can't be opened after the crash: %v", err)
	}
	states.Close()
}

func TestCommit(t *testing.T) {
	// Redefine the diff layer depth allowance for faster testing.
	maxDiffLayers = 4
	defer func() {
		maxDiffLayers = 128
	}()

	tester := newTester(t, &testerConfig{layers: 12})
	defer tester.release()

	if err := tester.db.Commit(tester.lastHash(), false); err != nil {
		t.Fatalf("Failed to cap database, err: %v", err)
	}
	// Verify layer tree structure, single disk layer is expected
	if tester.db.tree.len() != 1 {
		t.Fatal("Layer tree structure is invalid")
	}
	if tester.db.tree.bottom().rootHash() != tester.lastHash() {
		t.Fatal("Layer tree structure is invalid")
	}
	// Verify states
	if err := tester.verifyState(tester.lastHash()); err != nil {
		t.Fatalf("State is invalid, err: %v", err)
	}
	// Verify state histories
	if err := tester.verifyHistory(); err != nil {
		t.Fatalf("State history is invalid, err: %v", err)
	}
}

func TestJournal(t *testing.T) {
	testJournal(t, "")
	testJournal(t, filepath.Join(t.TempDir(), strconv.Itoa(rand.Intn(10000))))
}

func testJournal(t *testing.T, journalDir string) {
	// Redefine the diff layer depth allowance for faster testing.
	maxDiffLayers = 4
	defer func() {
		maxDiffLayers = 128
	}()

	tester := newTester(t, &testerConfig{layers: 12, journalDir: journalDir})
	defer tester.release()

	if err := tester.db.Journal(tester.lastHash()); err != nil {
		t.Errorf("Failed to journal, err: %v", err)
	}
	tester.db.Close()
	tester.db = New(tester.db.diskdb, tester.db.config)

	// Verify states including disk layer and all diff on top.
	for i := 0; i < len(tester.roots); i++ {
		if i >= tester.bottomIndex() {
			if err := tester.verifyState(tester.roots[i]); err != nil {
				t.Fatalf("Invalid state, err: %v", err)
			}
			continue
		}
		if err := tester.verifyState(tester.roots[i]); err == nil {
			t.Fatal("Unexpected state")
		}
	}
}

func TestCorruptedJournal(t *testing.T) {
	testCorruptedJournal(t, "", func(db ethdb.Database) {
		// Mutate the journal in disk, it should be regarded as invalid
		blob := rawdb.ReadTrieJournal(db)
		blob[0] = 0xa
		rawdb.WriteTrieJournal(db, blob)
	})

	directory := filepath.Join(t.TempDir(), strconv.Itoa(rand.Intn(10000)))
	testCorruptedJournal(t, directory, func(_ ethdb.Database) {
		f, _ := os.OpenFile(filepath.Join(directory, "merkle.journal"), os.O_WRONLY, 0644)
		f.WriteAt([]byte{0xa}, 0)
		f.Sync()
		f.Close()
	})
}

func testCorruptedJournal(t *testing.T, journalDir string, modifyFn func(database ethdb.Database)) {
	// Redefine the diff layer depth allowance for faster testing.
	maxDiffLayers = 4
	defer func() {
		maxDiffLayers = 128
	}()

	tester := newTester(t, &testerConfig{layers: 12, journalDir: journalDir})
	defer tester.release()

	if err := tester.db.Journal(tester.lastHash()); err != nil {
		t.Errorf("Failed to journal, err: %v", err)
	}
	tester.db.Close()
	root := crypto.Keccak256Hash(rawdb.ReadAccountTrieNode(tester.db.diskdb, nil))

	modifyFn(tester.db.diskdb)

	// Verify states, all not-yet-written states should be discarded
	tester.db = New(tester.db.diskdb, tester.db.config)
	for i := 0; i < len(tester.roots); i++ {
		if tester.roots[i] == root {
			if err := tester.verifyState(root); err != nil {
				t.Fatalf("Disk state is corrupted, err: %v", err)
			}
			continue
		}
		if err := tester.verifyState(tester.roots[i]); err == nil {
			t.Fatal("Unexpected state")
		}
	}
}

// TestJournalLive checks that a copy of the database taken after a live journal,
// before the next mutation, opens with every layer up to the journaled head,
// while the database itself stays writable.
func TestJournalLive(t *testing.T) {
	for _, async := range []bool{false, true} {
		testJournalLive(t, "", async)
		testJournalLive(t, filepath.Join(t.TempDir(), strconv.Itoa(rand.Intn(10000))), async)
	}
}

func testJournalLive(t *testing.T, journalDir string, asyncFlush bool) {
	// Redefine the diff layer depth allowance for faster testing.
	maxDiffLayers = 4
	defer func() {
		maxDiffLayers = 128
	}()

	var (
		kvdb    = newSyncTracker()
		ancient = t.TempDir()
		tester  = newTester(t, &testerConfig{layers: 12, journalDir: journalDir, kvdb: kvdb, ancient: ancient, asyncFlush: asyncFlush})
	)
	defer tester.release()

	// Have persisted state, and a write buffer that isn't empty, below the
	// diff layers. With the flush in background, journal while one runs.
	extendToBuffer(t, tester)
	if asyncFlush {
		startFlush(t, tester)
	}
	head, bottom := len(tester.roots)-1, tester.bottomIndex()
	if _, err := tester.db.JournalLive(tester.lastHash()); err != nil {
		t.Fatalf("Failed to journal, err: %v", err)
	}
	// Copy the database as a snapshot taken now would: the key-value store as
	// of its last sync, and the files. JournalLive synced the key-value store
	// before a journal file; one written in the key-value store needs another.
	if journalDir == "" {
		if err := kvdb.SyncKeyValue(); err != nil {
			t.Fatalf("Failed to sync, err: %v", err)
		}
	}
	var (
		copyKV      = kvdb.crash()
		copyAncient = t.TempDir()
		copyJournal string
	)
	if err := os.CopyFS(copyAncient, withoutLockFiles{os.DirFS(ancient)}); err != nil {
		t.Fatalf("Failed to copy the ancient store, err: %v", err)
	}
	if journalDir != "" {
		copyJournal = t.TempDir()
		if err := os.CopyFS(copyJournal, os.DirFS(journalDir)); err != nil {
			t.Fatalf("Failed to copy the journal, err: %v", err)
		}
	}
	// The database stays writable, and moves its disk layer past the journal.
	tester.extend(8)
	if tester.bottomIndex() <= head {
		t.Fatal("The disk layer didn't move past the journaled head")
	}
	// Open the copy in place of the database.
	disk, err := rawdb.Open(copyKV, rawdb.OpenOptions{Ancient: copyAncient})
	if err != nil {
		t.Fatalf("Failed to open the copy, err: %v", err)
	}
	config := *tester.db.config
	config.JournalDirectory = copyJournal

	source := tester.db
	tester.db = New(disk, &config)
	defer func() {
		tester.db.Close()
		disk.Close()
		tester.db = source
	}()
	if tester.bottomIndex() != bottom {
		t.Fatalf("Unexpected disk layer of the copy, want: %d, got: %d", bottom, tester.bottomIndex())
	}
	for i := range tester.roots {
		err := tester.verifyState(tester.roots[i])
		if i >= bottom && i <= head {
			if err != nil {
				t.Fatalf("Invalid state %d in the copy, err: %v", i, err)
			}
		} else if err == nil {
			t.Fatalf("Unexpected state %d in the copy", i)
		}
	}
	if err := tester.verifyHistory(); err != nil {
		t.Fatalf("Invalid state history in the copy, err: %v", err)
	}
	for i := 0; i <= bottom; i++ {
		if id := rawdb.ReadStateID(disk, tester.roots[i]); id == nil || *id != uint64(i+1) {
			t.Fatalf("Missing the state id of state %d in the copy", i)
		}
	}
}

// extendToBuffer extends the tester until a write buffer that isn't empty
// sits on persisted state.
func extendToBuffer(t *testing.T, tester *tester) {
	for i := 0; rawdb.ReadPersistentStateID(tester.db.diskdb) == 0 || tester.db.tree.bottom().buffer.empty(); i++ {
		if i == 256 {
			t.Fatal("No persisted state under a write buffer that isn't empty")
		}
		tester.extend(1)
	}
}

// startFlush extends the tester until a commit starts a flush of the write
// buffer, and once more for the new write buffer not to be empty. It returns
// with the flush likely still running.
func startFlush(t *testing.T, tester *tester) {
	for i := 0; ; i++ {
		if i == 256 {
			t.Fatal("No flush started")
		}
		frozen := tester.db.tree.bottom().frozen
		tester.extend(1)
		if f := tester.db.tree.bottom().frozen; f != nil && f != frozen {
			break
		}
	}
	tester.extend(1)
}

// gatedStore is a key-value store that tracks its syncs and, once armed, holds
// the batches that write a given key, after letting some of them through, until
// released. held is closed when it first holds one.
type gatedStore struct {
	*syncTracker
	key     []byte
	pass    atomic.Int64 // Batches writing the key still let through once armed
	armed   atomic.Bool
	once    sync.Once
	held    chan struct{}
	opened  sync.Once
	release chan struct{}
}

func newGatedStore(key []byte) *gatedStore {
	return &gatedStore{syncTracker: newSyncTracker(), key: key, held: make(chan struct{}), release: make(chan struct{})}
}

// hold arms the store, letting n batches that write its key through.
func (s *gatedStore) hold(n int) {
	s.pass.Store(int64(n))
	s.armed.Store(true)
}

// open releases the held batches, and lets the next ones through.
func (s *gatedStore) open() {
	s.opened.Do(func() { close(s.release) })
}

// waitHeld waits until the store holds a batch.
func (s *gatedStore) waitHeld(t *testing.T) {
	t.Helper()

	select {
	case <-s.held:
	case <-time.After(time.Minute):
		t.Fatal("No batch was held")
	}
}

func (s *gatedStore) NewBatch() ethdb.Batch {
	return &gatedBatch{Batch: s.syncTracker.NewBatch(), store: s}
}

func (s *gatedStore) NewBatchWithSize(size int) ethdb.Batch {
	return &gatedBatch{Batch: s.syncTracker.NewBatchWithSize(size), store: s}
}

// gatedBatch is a batch of a gatedStore.
type gatedBatch struct {
	ethdb.Batch
	store *gatedStore
	match bool // Whether the batch writes the key of the store
}

func (b *gatedBatch) Put(key []byte, value []byte) error {
	if bytes.Equal(key, b.store.key) {
		b.match = true
	}
	return b.Batch.Put(key, value)
}

func (b *gatedBatch) Write() error {
	if b.match && b.store.armed.Load() && b.store.pass.Add(-1) < 0 {
		b.store.once.Do(func() { close(b.store.held) })
		<-b.store.release
	}
	return b.Batch.Write()
}

func (b *gatedBatch) Reset() {
	b.match = false
	b.Batch.Reset()
}

// keyOf returns the key that the given write puts.
func keyOf(write func(ethdb.KeyValueWriter)) []byte {
	db := memorydb.New()
	write(db)
	it := db.NewIterator(nil, nil)
	defer it.Release()
	it.Next()
	return common.CopyBytes(it.Key())
}

// withoutLockFiles leaves the freezers' FLOCK files out of a copy. Windows
// doesn't let another handle read a held one, and the copy's freezers create
// their own.
type withoutLockFiles struct{ fs.FS }

func (f withoutLockFiles) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := fs.ReadDir(f.FS, name)
	return slices.DeleteFunc(entries, func(e fs.DirEntry) bool { return e.Name() == "FLOCK" }), err
}

// openCrashCopy opens a copy of a database as a snapshot taken now holds it:
// the key-value store as of its last sync, with the journal, and the ancient
// store.
func openCrashCopy(t *testing.T, kvdb *syncTracker, ancient string, config *Config) *Database {
	t.Helper()

	copyAncient := t.TempDir()
	if err := os.CopyFS(copyAncient, withoutLockFiles{os.DirFS(ancient)}); err != nil {
		t.Fatalf("Failed to copy the ancient store, err: %v", err)
	}
	disk, err := rawdb.Open(kvdb.crash(), rawdb.OpenOptions{Ancient: copyAncient})
	if err != nil {
		t.Fatalf("Failed to open the copy, err: %v", err)
	}
	db := New(disk, config)
	t.Cleanup(func() {
		db.Close()
		disk.Close()
	})
	return db
}

// checkCopyLayers checks that the copy of the tester's database has the layers
// from the given disk layer up to the given head.
func checkCopyLayers(t *testing.T, tester *tester, copied *Database, bottom, head int) {
	t.Helper()

	if root := copied.tree.bottom().rootHash(); root != tester.roots[bottom] {
		t.Fatalf("Unexpected disk layer of the copy, want: %x, got: %x", tester.roots[bottom], root)
	}
	for i := bottom; i <= head; i++ {
		if copied.tree.get(tester.roots[i]) == nil {
			t.Fatalf("Layer %d is missing from the copy", i)
		}
	}
}

// journalLiveHeld clears the journal the database loaded at its start from the
// key-value store, for a copy to need the live journal, then writes the live
// journal, which mustn't wait for the background work the store holds.
func journalLiveHeld(t *testing.T, tester *tester) {
	t.Helper()

	rawdb.WriteTrieJournal(tester.db.diskdb, nil)
	done := make(chan error, 1)
	go func() {
		_, err := tester.db.JournalLive(tester.lastHash())
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Failed to journal, err: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("The live journal waits for the held background work")
	}
}

// TestJournalLiveGenerating checks that a live journal leaves the generation of
// the state snapshot running, and that a copy taken during the generation opens
// with every layer and completes it from its progress marker.
func TestJournalLiveGenerating(t *testing.T) {
	maxDiffLayers = 4
	defer func() {
		maxDiffLayers = 128
	}()

	var (
		kvdb    = newGatedStore(keyOf(func(w ethdb.KeyValueWriter) { rawdb.WriteSnapshotGenerator(w, []byte{0}) }))
		ancient = t.TempDir()
		tester  = newTester(t, &testerConfig{layers: 64, kvdb: kvdb, ancient: ancient})
	)
	defer tester.release()
	defer kvdb.open()
	extendToBuffer(t, tester)

	// Reopen the database without its state snapshot, which it generates again,
	// as after a snap sync. Hold the generator's third batch: the first sets its
	// initial marker, the second holds generated states.
	var (
		config = *tester.db.config
		disk   = tester.db.diskdb
	)
	if err := tester.db.Journal(tester.lastHash()); err != nil {
		t.Fatalf("Failed to journal, err: %v", err)
	}
	tester.db.Close()
	for _, prefix := range [][]byte{rawdb.SnapshotAccountPrefix, rawdb.SnapshotStoragePrefix} {
		it := kvdb.NewIterator(prefix, nil)
		for it.Next() {
			if n := len(it.Key()); n == len(prefix)+common.HashLength || n == len(prefix)+2*common.HashLength {
				kvdb.Delete(it.Key())
			}
		}
		it.Release()
	}
	rawdb.DeleteSnapshotGenerator(kvdb)
	kvdb.hold(2)
	tester.db = New(disk, &config)
	kvdb.waitHeld(t)

	head, bottom := len(tester.roots)-1, tester.bottomIndex()
	journalLiveHeld(t, tester)
	if err := kvdb.SyncKeyValue(); err != nil {
		t.Fatalf("Failed to sync, err: %v", err)
	}
	var progress journalGenerator
	if err := rlp.DecodeBytes(rawdb.ReadSnapshotGenerator(kvdb.crash()), &progress); err != nil || progress.Done || len(progress.Marker) == 0 {
		t.Fatalf("The copy holds no partial generation: %+v, err: %v", progress, err)
	}
	copied := openCrashCopy(t, kvdb.syncTracker, ancient, &config)
	kvdb.open()

	checkCopyLayers(t, tester, copied, bottom, head)
	select {
	case <-copied.tree.bottom().generator.done:
	case <-time.After(10 * time.Second):
		t.Fatal("The copy didn't generate the state snapshot")
	}
	for i := bottom; i < head; i++ {
		root := tester.roots[i]
		r, err := copied.StateReader(root)
		if err != nil {
			t.Fatalf("Failed to read state %d of the copy, err: %v", i, err)
		}
		for addrHash, want := range tester.snapAccounts[root] {
			if blob, err := r.(*reader).AccountRLP(addrHash); err != nil || !bytes.Equal(blob, want) {
				t.Fatalf("Unexpected account in state %d of the copy, want: %x, got: %x, err: %v", i, want, blob, err)
			}
		}
		for addrHash, slots := range tester.snapStorages[root] {
			for slotHash, want := range slots {
				if blob, err := r.Storage(addrHash, slotHash); err != nil || !bytes.Equal(blob, want) {
					t.Fatalf("Unexpected slot in state %d of the copy, want: %x, got: %x, err: %v", i, want, blob, err)
				}
			}
		}
	}
}

// TestJournalLiveIndexing checks that a live journal leaves the indexing of the
// state histories running, and that a copy taken during the initial indexing,
// with part of the index written, or after it, opens with every layer and
// serves the historical states.
func TestJournalLiveIndexing(t *testing.T) {
	t.Run("initial", func(t *testing.T) { testJournalLiveIndexing(t, true) })
	t.Run("indexed", func(t *testing.T) { testJournalLiveIndexing(t, false) })
}

func testJournalLiveIndexing(t *testing.T, initial bool) {
	maxDiffLayers = 4
	defer func() {
		maxDiffLayers = 128
	}()

	var (
		kvdb    = newGatedStore(keyOf(func(w ethdb.KeyValueWriter) { rawdb.WriteStateHistoryIndexMetadata(w, []byte{0}) }))
		ancient = t.TempDir()
		tester  = newTester(t, &testerConfig{layers: 64, kvdb: kvdb, ancient: ancient})
	)
	defer tester.release()
	defer kvdb.open()
	extendToBuffer(t, tester)

	// Reopen the database indexing its state histories, as an archive node does.
	// The initial indexing writes its progress last: hold that write.
	var (
		config = *tester.db.config
		disk   = tester.db.diskdb
	)
	config.EnableStateIndexing = true
	if err := tester.db.Journal(tester.lastHash()); err != nil {
		t.Fatalf("Failed to journal, err: %v", err)
	}
	tester.db.Close()
	if initial {
		kvdb.hold(0)
	}
	tester.db = New(disk, &config)
	if initial {
		kvdb.waitHeld(t)
	} else {
		waitIndexed(t, tester.db)
	}
	head, bottom := len(tester.roots)-1, tester.bottomIndex()
	journalLiveHeld(t, tester)
	if err := kvdb.SyncKeyValue(); err != nil {
		t.Fatalf("Failed to sync, err: %v", err)
	}
	if initial {
		crash := kvdb.crash()
		if loadIndexMetadata(crash, typeStateHistory) != nil {
			t.Fatal("The copy holds the progress of the initial indexing")
		}
		it := crash.NewIterator(rawdb.StateHistoryAccountMetadataPrefix, nil)
		if !it.Next() {
			t.Fatal("The copy holds none of the index")
		}
		it.Release()
	}
	copied := openCrashCopy(t, kvdb.syncTracker, ancient, &config)
	kvdb.open()
	checkCopyLayers(t, tester, copied, bottom, head)
	waitIndexed(t, copied)

	for i := 0; i < bottom; i++ {
		root := tester.roots[i]
		r, err := copied.HistoricReader(root)
		if err != nil {
			t.Fatalf("Failed to read historical state %d of the copy, err: %v", i, err)
		}
		for addrHash, want := range tester.snapAccounts[root] {
			if blob, err := r.AccountRLP(tester.accountPreimage(addrHash)); err != nil || !bytes.Equal(blob, want) {
				t.Fatalf("Unexpected account in historical state %d of the copy, want: %x, got: %x, err: %v", i, want, blob, err)
			}
		}
	}
}

// waitIndexed waits until the database indexed its state histories. The
// indexer can wait for its next round, 15 s later, if its first one comes before
// it marks itself synced.
func waitIndexed(t *testing.T, db *Database) {
	t.Helper()

	select {
	case <-db.stateIndexer.initer.done:
	case <-time.After(time.Minute):
		t.Fatal("The state histories weren't indexed")
	}
}

// TestTailTruncateHistory function is designed to test a specific edge case where,
// when history objects are removed from the end, it should trigger a state flush
// if the ID of the new tail object is even higher than the persisted state ID.
//
// For example, let's say the ID of the persistent state is 10, and the current
// history objects range from ID(5) to ID(15). As we accumulate six more objects,
// the history will expand to cover ID(11) to ID(21). ID(11) then becomes the
// oldest history object, and its ID is even higher than the stored state.
//
// In this scenario, it is mandatory to update the persistent state before
// truncating the tail histories. This ensures that the ID of the persistent state
// always falls within the range of [oldest-history-id, latest-history-id].
func TestTailTruncateHistory(t *testing.T) {
	// Redefine the diff layer depth allowance for faster testing.
	maxDiffLayers = 4
	defer func() {
		maxDiffLayers = 128
	}()

	tester := newTester(t, &testerConfig{layers: 12, stateHistory: 10})
	defer tester.release()

	tester.db.Close()
	tester.db = New(tester.db.diskdb, &Config{StateHistory: 10})

	head, err := tester.db.stateFreezer.Ancients()
	if err != nil {
		t.Fatalf("Failed to obtain freezer head")
	}
	stored := rawdb.ReadPersistentStateID(tester.db.diskdb)
	if head != stored {
		t.Fatalf("Failed to truncate excess history object above, stored: %d, head: %d", stored, head)
	}
}

// copyAccounts returns a deep-copied account set of the provided one.
func copyAccounts(set map[common.Hash][]byte) map[common.Hash][]byte {
	copied := make(map[common.Hash][]byte, len(set))
	for key, val := range set {
		copied[key] = common.CopyBytes(val)
	}
	return copied
}

// copyStorages returns a deep-copied storage set of the provided one.
func copyStorages(set map[common.Hash]map[common.Hash][]byte) map[common.Hash]map[common.Hash][]byte {
	copied := make(map[common.Hash]map[common.Hash][]byte, len(set))
	for addrHash, subset := range set {
		copied[addrHash] = make(map[common.Hash][]byte, len(subset))
		for key, val := range subset {
			copied[addrHash][key] = common.CopyBytes(val)
		}
	}
	return copied
}

func TestDatabaseIndexRecovery(t *testing.T) {
	maxDiffLayers = 4
	defer func() {
		maxDiffLayers = 128
	}()

	//log.SetDefault(log.NewLogger(log.NewTerminalHandlerWithLevel(os.Stderr, log.LevelDebug, true)))
	writeBuffer := 512 * 1024
	config := &testerConfig{
		layers:      64,
		enableIndex: true,
		writeBuffer: &writeBuffer,
	}
	env := newTester(t, config)
	defer env.release()

	// Ensure the buffer in disk layer is not empty
	var (
		bRoot = env.db.tree.bottom().rootHash()
		dRoot = crypto.Keccak256Hash(rawdb.ReadAccountTrieNode(env.db.diskdb, nil))
	)
	for dRoot == bRoot {
		env.extend(1)

		bRoot = env.db.tree.bottom().rootHash()
		dRoot = crypto.Keccak256Hash(rawdb.ReadAccountTrieNode(env.db.diskdb, nil))
	}
	waitIndexing(env.db)

	var (
		dIndex int
		roots  = env.roots
		hr     = newStateHistoryReader(env.db.diskdb, env.db.stateFreezer, nil)
	)
	for i, root := range roots {
		if root == dRoot {
			dIndex = i
		}
		if root == bRoot {
			break
		}
		if err := checkHistoricalState(env, root, uint64(i+1), hr); err != nil {
			t.Fatal(err)
		}
	}

	// Terminate the database and mutate the journal, it's for simulating
	// the unclean shutdown
	env.db.Journal(env.lastHash())
	env.db.Close()

	// Mutate the journal in disk, it should be regarded as invalid
	blob := rawdb.ReadTrieJournal(env.db.diskdb)
	blob[0] = 0xa
	rawdb.WriteTrieJournal(env.db.diskdb, blob)

	// Reload the database, the extra state histories should be removed
	env.db = New(env.db.diskdb, env.db.config)

	for i := range roots {
		_, err := readStateHistory(env.db.stateFreezer, uint64(i+1))
		if i <= dIndex && err != nil {
			t.Fatalf("State history is not found, %d", i)
		}
		if i > dIndex && err == nil {
			t.Fatalf("Unexpected state history found, %d", i)
		}
	}
	remain, _, err := env.db.IndexProgress()
	if err != nil {
		t.Fatalf("Failed to obtain the progress, %v", err)
	}
	if remain == 0 {
		t.Fatalf("Unexpected progress remain, %d", remain)
	}

	// Apply new states on top, ensuring state indexing can respond correctly
	for i := dIndex + 1; i < len(roots); i++ {
		if err := env.db.Update(roots[i], roots[i-1], uint64(i), env.nodes[i], env.states[i]); err != nil {
			panic(fmt.Errorf("failed to update state changes, err: %w", err))
		}
	}
	if err := env.db.waitWrites(); err != nil {
		t.Fatalf("Failed to write histories, %v", err)
	}
	remain, _, err = env.db.IndexProgress()
	if err != nil {
		t.Fatalf("Failed to obtain the progress, %v", err)
	}
	if remain != 0 {
		t.Fatalf("Unexpected progress remain, %d", remain)
	}
	waitIndexing(env.db)

	// Ensure the truncated state histories become accessible
	bRoot = env.db.tree.bottom().rootHash()
	hr = newStateHistoryReader(env.db.diskdb, env.db.stateFreezer, nil)
	for i, root := range roots {
		if root == bRoot {
			break
		}
		if err := checkHistoricalState(env, root, uint64(i+1), hr); err != nil {
			t.Fatal(err)
		}
	}
}
