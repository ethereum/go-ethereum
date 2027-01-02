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
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/history"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/params"
)

// newTestChain generates a test chain of the given length and inserts it into a
// fresh database using InsertReceiptChain so the blocks end up in the freezer.
// Returns the database (still open), the genesis spec, and the generated blocks.
func newTestChain(t *testing.T, length int) (ethdb.Database, *Genesis, []*types.Block) {
	t.Helper()

	gspec := &Genesis{
		Config:  params.TestChainConfig,
		Alloc:   types.GenesisAlloc{common.HexToAddress("0x01"): {Balance: big.NewInt(1e18)}},
		BaseFee: big.NewInt(params.InitialBaseFee),
	}
	engine := beacon.New(ethash.NewFaker())
	_, blocks, receipts := GenerateChainWithGenesis(gspec, engine, length, nil)

	// Insert the chain into a KeepAll database so all blocks land in the freezer.
	db, _ := rawdb.Open(rawdb.NewMemoryDatabase(), rawdb.OpenOptions{})
	chain, err := NewBlockChain(db, gspec, engine, DefaultConfig().WithStateScheme(rawdb.HashScheme))
	if err != nil {
		t.Fatalf("failed to create chain: %v", err)
	}
	if _, err := chain.InsertReceiptChain(blocks, types.EncodeBlockReceiptLists(receipts), uint64(length)); err != nil {
		t.Fatalf("failed to insert receipt chain: %v", err)
	}
	chain.Stop()
	return db, gspec, blocks
}

// reopenChain reopens a BlockChain on the given database with the given history policy.
// Returns the chain and any error from NewBlockChain (including initializeHistoryPruning errors).
func reopenChain(db ethdb.Database, gspec *Genesis, policy history.HistoryPolicy) (*BlockChain, error) {
	cfg := DefaultConfig().WithStateScheme(rawdb.HashScheme)
	cfg.HistoryPolicy = policy
	return NewBlockChain(db, gspec, beacon.New(ethash.NewFaker()), cfg)
}

func TestInitHistoryPruningKeepAllPrunedDB(t *testing.T) {
	db, gspec, _ := newTestChain(t, 200)
	defer db.Close()

	// Pre-prune the freezer to simulate a previously pruned database.
	if _, err := db.TruncateTail(rawdb.ChainFreezerBlockDataGroup, 50); err != nil {
		t.Fatalf("failed to truncate tail: %v", err)
	}

	chain, err := reopenChain(db, gspec, history.HistoryPolicy{Mode: history.KeepAll})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer chain.Stop()

	cutoff, _ := chain.HistoryPruningCutoff()
	if cutoff != 50 {
		t.Errorf("prune point: got %d, want 50", cutoff)
	}
}

func TestInitHistoryPruningKeepRecentExpandedWindow(t *testing.T) {
	db, gspec, _ := newTestChain(t, 200)
	defer db.Close()

	// Pre-prune to block 100.
	if _, err := db.TruncateTail(rawdb.ChainFreezerBlockDataGroup, 100); err != nil {
		t.Fatalf("failed to truncate tail: %v", err)
	}

	// Reopen with a larger window — tail (100) > target (200-150=50).
	// KeepRecent should accept this (window was expanded).
	policy := history.HistoryPolicy{Mode: history.KeepRecent, Window: 150}
	chain, err := reopenChain(db, gspec, policy)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer chain.Stop()

	cutoff, _ := chain.HistoryPruningCutoff()
	if cutoff != 100 {
		t.Errorf("should accept existing tail: got cutoff=%d, want 100", cutoff)
	}
}

func TestPruneChainHistory(t *testing.T) {
	db, gspec, _ := newTestChain(t, 200)
	defer db.Close()

	chain, err := reopenChain(db, gspec, history.HistoryPolicy{Mode: history.KeepAll})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer chain.Stop()

	// Prune to block 50 and verify the freezer tail and prune point advance.
	if err := chain.pruneChainHistory(50); err != nil {
		t.Fatalf("pruneChainHistory: %v", err)
	}
	tail, _ := db.Tail(rawdb.ChainFreezerBlockDataGroup)
	if tail != 50 {
		t.Errorf("freezer tail: got %d, want 50", tail)
	}
	cutoff, _ := chain.HistoryPruningCutoff()
	if cutoff != 50 {
		t.Errorf("prune cutoff: got %d, want 50", cutoff)
	}
	if tail, _ := db.Tail(rawdb.ChainFreezerBALGroup); tail != 50 {
		t.Errorf("block access list tail: got %d, want 50", tail)
	}

	// Prune again to a higher target.
	if err := chain.pruneChainHistory(100); err != nil {
		t.Fatalf("pruneChainHistory: %v", err)
	}
	tail, _ = db.Tail(rawdb.ChainFreezerBlockDataGroup)
	if tail != 100 {
		t.Errorf("freezer tail after second prune: got %d, want 100", tail)
	}
	cutoff, _ = chain.HistoryPruningCutoff()
	if cutoff != 100 {
		t.Errorf("prune cutoff after second prune: got %d, want 100", cutoff)
	}

	// Prune to a lower target — should be a no-op.
	if err := chain.pruneChainHistory(50); err != nil {
		t.Fatalf("pruneChainHistory (no-op): %v", err)
	}
	tail, _ = db.Tail(rawdb.ChainFreezerBlockDataGroup)
	if tail != 100 {
		t.Errorf("freezer tail after no-op prune: got %d, want 100", tail)
	}
}

func TestInitHistoryPruningStaticModeRequiresPruneHistory(t *testing.T) {
	db, gspec, blocks := newTestChain(t, 200)
	defer db.Close()

	// Reopen with a static target at block 50. The database is not yet
	// pruned to that target, so startup should fail and tell the user to
	// run 'geth prune-history'.
	policy := history.HistoryPolicy{
		Mode: history.KeepPostMerge,
		Target: &history.PrunePoint{
			BlockNumber: 50,
			BlockHash:   blocks[49].Hash(),
		},
	}
	_, err := reopenChain(db, gspec, policy)
	if err == nil {
		t.Fatal("expected error when history not pruned to static target, got nil")
	}

	// Freezer tail should remain at 0 — no pruning happened.
	tail, _ := db.Tail(rawdb.ChainFreezerBlockDataGroup)
	if tail != 0 {
		t.Errorf("freezer tail: got %d, want 0 (startup should not prune)", tail)
	}
}

func TestInitHistoryPruningKeepRecentBehindWindow(t *testing.T) {
	db, gspec, blocks := newTestChain(t, 200)
	defer db.Close()

	// The rolling pruner last ran at head 150 (tail 100), then the chain advanced
	// to 200 before a restart.
	if _, err := db.TruncateTail(rawdb.ChainFreezerBlockDataGroup, 100); err != nil {
		t.Fatalf("failed to truncate tail: %v", err)
	}
	// The generated blocks have no state to reopen the chain at, so open it at
	// genesis without a rolling pruner, then move the head and re-run the init.
	chain, err := reopenChain(db, gspec, history.HistoryPolicy{Mode: history.KeepAll})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer chain.Stop()
	defer chain.currentBlock.Store(chain.CurrentBlock()) // Stop persists the head
	chain.currentBlock.Store(blocks[len(blocks)-1].Header())

	// The target (200-50=150) is ahead of the tail, but within a window of it.
	// Startup should accept the actual tail and leave it to the pruner.
	chain.cfg.HistoryPolicy = history.HistoryPolicy{Mode: history.KeepRecent, Window: 50}
	if err := chain.initializeHistoryPruning(200); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cutoff, _ := chain.HistoryPruningCutoff(); cutoff != 100 {
		t.Errorf("should accept existing tail: got cutoff=%d, want 100", cutoff)
	}
	// The target (200-40=160) is more than a window ahead of the tail.
	chain.cfg.HistoryPolicy = history.HistoryPolicy{Mode: history.KeepRecent, Window: 40}
	if err := chain.initializeHistoryPruning(200); err == nil {
		t.Fatal("expected error when history is more than a window behind, got nil")
	}
}

func TestInitHistoryPruningKeepRecentRequiresPruneHistory(t *testing.T) {
	db, gspec, blocks := newTestChain(t, 200)
	defer db.Close()

	// Set the head block so CurrentBlock() returns block 200 on reopen.
	rawdb.WriteHeadBlockHash(db, blocks[len(blocks)-1].Hash())

	// Reopen with KeepRecent and a small window. The tail (0) is behind
	// the target (200-50=150), so startup should fail.
	policy := history.HistoryPolicy{Mode: history.KeepRecent, Window: 50}
	_, err := reopenChain(db, gspec, policy)
	if err == nil {
		t.Fatal("expected error when history not pruned to target, got nil")
	}
}

func TestInitHistoryPruningStaticModeBeyondTarget(t *testing.T) {
	db, gspec, blocks := newTestChain(t, 200)
	defer db.Close()

	// Pre-prune to block 100.
	if _, err := db.TruncateTail(rawdb.ChainFreezerBlockDataGroup, 100); err != nil {
		t.Fatalf("failed to truncate tail: %v", err)
	}

	// Use a static policy with target at block 50 — tail (100) > target (50).
	// Static modes should error.
	policy := history.HistoryPolicy{
		Mode: history.KeepPostMerge,
		Target: &history.PrunePoint{
			BlockNumber: 50,
			BlockHash:   blocks[49].Hash(),
		},
	}
	_, err := reopenChain(db, gspec, policy)
	if err == nil {
		t.Fatal("expected 'pruned beyond' error for static mode, got nil")
	}
}

func TestHistoryPrunerWaitsForUnindexing(t *testing.T) {
	db, gspec, blocks := newTestChain(t, 200)
	defer db.Close()

	chain, err := reopenChain(db, gspec, history.HistoryPolicy{Mode: history.KeepAll})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer chain.Stop()
	defer chain.currentBlock.Store(chain.CurrentBlock()) // Stop persists the head
	chain.currentBlock.Store(blocks[len(blocks)-1].Header())

	// Plug in an idle indexer, so the index tail is only moved by the test.
	indexer := &txIndexer{term: make(chan chan struct{}), closed: make(chan struct{})}
	close(indexer.closed)
	chain.txIndexer = indexer
	pruner := &historyPruner{historyBlocks: 50, chain: chain}

	// The window wants the tail at 200-50=150, but the indexer has only
	// unindexed up to 120, so pruning must stop there.
	rawdb.WriteTxIndexTail(db, 120)
	pruner.prune()
	if tail, _ := db.Tail(rawdb.ChainFreezerBlockDataGroup); tail != 120 {
		t.Fatalf("tail while waiting for unindexing: got %d, want 120", tail)
	}
	// Once the indexer has caught up, pruning reaches the window.
	rawdb.WriteTxIndexTail(db, 151)
	pruner.prune()
	if tail, _ := db.Tail(rawdb.ChainFreezerBlockDataGroup); tail != 150 {
		t.Fatalf("tail after unindexing: got %d, want 150", tail)
	}
	if tail, _ := db.Tail(rawdb.ChainFreezerBALGroup); tail != 150 {
		t.Errorf("block access list tail: got %d, want 150", tail)
	}
}

func TestHistoryPolicyCapsTxIndex(t *testing.T) {
	for _, tt := range []struct {
		configured int64
		want       uint64
	}{
		{0, 50},  // entire chain
		{80, 50}, // more than the window
		{30, 30}, // within the window
	} {
		db, gspec, _ := newTestChain(t, 10)

		cfg := DefaultConfig().WithStateScheme(rawdb.HashScheme)
		cfg.HistoryPolicy = history.HistoryPolicy{Mode: history.KeepRecent, Window: 50}
		cfg.TxLookupLimit = tt.configured
		chain, err := NewBlockChain(db, gspec, beacon.New(ethash.NewFaker()), cfg)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if chain.txIndexer.limit != tt.want {
			t.Errorf("limit %d: indexer limit %d, want %d", tt.configured, chain.txIndexer.limit, tt.want)
		}
		chain.Stop()
		db.Close()
	}
}
