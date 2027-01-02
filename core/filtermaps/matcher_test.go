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

package filtermaps

import (
	"context"
	crand "crypto/rand"
	"errors"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestMatcher(t *testing.T) {
	ts := newTestSetup(t)
	defer ts.close()

	ts.chain.addBlocks(100, 10, 10, 4, true)
	ts.setHistory(0, false)
	ts.fm.WaitIdle()

	for i := 0; i < 2000; i++ {
		bhash := ts.chain.canonical[rand.Intn(len(ts.chain.canonical))]
		receipts := ts.chain.receipts[bhash]
		if len(receipts) == 0 {
			continue
		}
		receipt := receipts[rand.Intn(len(receipts))]
		if len(receipt.Logs) == 0 {
			continue
		}
		log := receipt.Logs[rand.Intn(len(receipt.Logs))]
		var ok bool
		addresses := make([]common.Address, rand.Intn(3))
		for i := range addresses {
			crand.Read(addresses[i][:])
		}
		if len(addresses) > 0 {
			addresses[rand.Intn(len(addresses))] = log.Address
			ok = true
		}
		topics := make([][]common.Hash, rand.Intn(len(log.Topics)+1))
		for j := range topics {
			topics[j] = make([]common.Hash, rand.Intn(3))
			for i := range topics[j] {
				crand.Read(topics[j][i][:])
			}
			if len(topics[j]) > 0 {
				topics[j][rand.Intn(len(topics[j]))] = log.Topics[j]
				ok = true
			}
		}
		if !ok {
			continue // cannot search for match-all pattern
		}
		mb := ts.fm.NewMatcherBackend()
		logs, err := GetPotentialMatches(context.Background(), mb, 0, 1000, addresses, topics)
		mb.Close()
		if err != nil {
			t.Fatalf("Log search error: %v", err)
		}
		var found bool
		for _, l := range logs {
			if l == log {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("Log search did not return expected log (addresses: %v, topics: %v, expected log: %v)", addresses, topics, *log)
		}
	}
}

// hookBackend forwards every request to the wrapped backend, optionally calling
// a hook first. Once armed, it counts the requests that were served without an
// error.
type hookBackend struct {
	MatcherBackend
	beforeGetFilterMapRows func()
	beforeGetLogByLvIndex  func()

	armed                  atomic.Bool
	servedRows, servedLogs atomic.Int32 // requests started after arming and served successfully
}

func (b *hookBackend) GetFilterMapRows(ctx context.Context, mapIndices []uint32, rowIndex uint32, baseLayerOnly bool) ([]FilterRow, error) {
	if b.beforeGetFilterMapRows != nil {
		b.beforeGetFilterMapRows()
	}
	armed := b.armed.Load()
	rows, err := b.MatcherBackend.GetFilterMapRows(ctx, mapIndices, rowIndex, baseLayerOnly)
	if armed && err == nil {
		b.servedRows.Add(1)
	}
	return rows, err
}

func (b *hookBackend) GetLogByLvIndex(ctx context.Context, lvIndex uint64) (*types.Log, error) {
	if b.beforeGetLogByLvIndex != nil {
		b.beforeGetLogByLvIndex()
	}
	armed := b.armed.Load()
	log, err := b.MatcherBackend.GetLogByLvIndex(ctx, lvIndex)
	if armed && err == nil {
		b.servedLogs.Add(1)
	}
	return log, err
}

// newMatcherTestSetup creates an indexed test chain and returns a matcher backend
// along with an address filter matching at least one of its logs.
func newMatcherTestSetup(t *testing.T) (*testSetup, *FilterMapsMatcherBackend, []common.Address) {
	ts := newTestSetup(t)
	ts.chain.addBlocks(100, 10, 10, 4, true)
	ts.setHistory(0, false)
	ts.fm.WaitIdle()

	for _, bhash := range ts.chain.canonical {
		for _, receipt := range ts.chain.receipts[bhash] {
			if len(receipt.Logs) > 0 {
				return ts, ts.fm.NewMatcherBackend(), []common.Address{receipt.Logs[0].Address}
			}
		}
	}
	ts.close()
	t.Fatal("Test chain has no logs")
	return nil, nil, nil
}

// waitSearch waits for a log search to return its error.
func waitSearch(t *testing.T, errCh chan error) error {
	select {
	case err := <-errCh:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Log search did not return")
		return nil
	}
}

// TestMatcherCancel checks that a cancelled search returns with the context
// error and does not process any further requests.
func TestMatcherCancel(t *testing.T) {
	ts, mb, addresses := newMatcherTestSetup(t)
	defer ts.close()
	defer mb.Close()

	// search with an already cancelled context
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := GetPotentialMatches(ctx, mb, 0, 1000, addresses, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Search with cancelled context returned error %v, want %v", err, context.Canceled)
	}

	// cancel the search when it first accesses the filter maps
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()

	var (
		backend = &hookBackend{MatcherBackend: mb}
		once    sync.Once
		errCh   = make(chan error, 1)
	)
	backend.beforeGetFilterMapRows = func() {
		once.Do(func() {
			cancel()
			backend.armed.Store(true)
		})
	}
	go func() {
		_, err := GetPotentialMatches(ctx, backend, 0, 1000, addresses, nil)
		errCh <- err
	}()
	if err := waitSearch(t, errCh); !errors.Is(err, context.Canceled) {
		t.Fatalf("Cancelled search returned error %v, want %v", err, context.Canceled)
	}
	if rows, logs := backend.servedRows.Load(), backend.servedLogs.Load(); rows != 0 || logs != 0 {
		t.Fatalf("Cancelled search kept running (rows served: %d, logs served: %d)", rows, logs)
	}
}

// TestMatcherCancelWhileWaitingForIndexLock checks that log lookups waiting for
// the indexer to release the index lock do not proceed once the lock is
// released if the search has been cancelled in the meantime.
func TestMatcherCancelWhileWaitingForIndexLock(t *testing.T) {
	ts, mb, addresses := newMatcherTestSetup(t)
	defer ts.close()
	defer mb.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		backend = &hookBackend{MatcherBackend: mb}
		once    sync.Once
		locked  = make(chan struct{})
		errCh   = make(chan error, 1)
	)
	backend.beforeGetLogByLvIndex = func() {
		once.Do(func() {
			// stand in for the indexer writing a batch of rendered maps
			ts.fm.indexLock.Lock()
			backend.armed.Store(true)
			close(locked)
		})
	}
	go func() {
		_, err := GetPotentialMatches(ctx, backend, 0, 1000, addresses, nil)
		errCh <- err
	}()
	select {
	case <-locked:
	case err := <-errCh:
		t.Fatalf("Search finished without a log lookup (error: %v)", err)
	}
	cancel()
	ts.fm.indexLock.Unlock()

	if err := waitSearch(t, errCh); !errors.Is(err, context.Canceled) {
		t.Fatalf("Cancelled search returned error %v, want %v", err, context.Canceled)
	}
	if logs := backend.servedLogs.Load(); logs != 0 {
		t.Fatalf("Cancelled search looked up %d logs after the index lock was released", logs)
	}
}

func newTempRangeTestSetup(t *testing.T) (*testSetup, func() (<-chan struct{}, func())) {
	t.Helper()
	// Use mapHeight > rowsPerBatch (1024) so writeFinishedMaps yields mid-write
	// with hasTempRange=true, headIndexed=false, and indexLock unlocked — the
	// same state reached on head-map rewrites with DefaultParams whenever >= 1024
	// rows are written (e.g. a new head map, a busy block batch, or cold cache).
	ts := newTestSetup(t)
	ts.params = Params{
		logMapHeight:       11, // 2048 rows > rowsPerBatch (1024)
		logMapWidth:        24,
		logMapsPerEpoch:    4,
		logValuesPerMap:    11, // 2048 log values per map
		baseRowGroupSize:   4,
		baseRowLengthRatio: 8,
		logLayerDiff:       4,
	}
	t.Cleanup(ts.close)

	armPause := func() (<-chan struct{}, func()) {
		paused := make(chan struct{})
		resume := make(chan struct{})
		var once sync.Once
		release := func() { once.Do(func() { close(resume) }) }
		t.Cleanup(release)
		hookFired := false
		ts.fm.testProcessEventsHook = func() {
			if !hookFired && ts.fm.hasTempRange {
				hookFired = true
				close(paused)
				<-resume
			}
		}
		return paused, release
	}
	return ts, armPause
}

func waitForTempRange(t *testing.T, paused <-chan struct{}) {
	t.Helper()
	select {
	case <-paused:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tempRange")
	}
}

func TestMatcherTempRangeBoundaryBlock(t *testing.T) {
	ts, armPause := newTempRangeTestSetup(t)

	ts.chain.addBlocks(30, 10, 2, 4, false)
	ts.setHistory(0, false)
	ts.fm.WaitIdle()

	lastMap := ts.fm.indexedRange.maps.Last()
	if lastMap == 0 {
		t.Fatal("expected at least 2 rendered maps")
	}
	boundaryBlock, _, err := ts.fm.getLastBlockOfMap(lastMap - 1)
	if err != nil {
		t.Fatalf("getLastBlockOfMap: %v", err)
	}
	victimBlock := boundaryBlock - 1
	headBlock := ts.fm.indexedRange.blocks.Last()

	victimReceipts := ts.chain.GetReceiptsByHash(ts.chain.GetCanonicalHash(victimBlock))
	if len(victimReceipts) == 0 || len(victimReceipts[0].Logs) == 0 {
		t.Fatalf("expected logs in block %d", victimBlock)
	}
	targetLog := victimReceipts[0].Logs[0]
	topics := [][]common.Hash{{targetLog.Topics[0]}}

	ctx := context.Background()
	mb := ts.fm.NewMatcherBackend()
	defer mb.Close()

	sr1, err := mb.SyncLogIndex(ctx)
	if err != nil {
		t.Fatalf("initial SyncLogIndex failed: %v", err)
	}
	if !sr1.IndexedBlocks.Includes(victimBlock) || !sr1.IndexedBlocks.Includes(headBlock) {
		t.Fatalf("expected [%d, %d] inside IndexedBlocks %v", victimBlock, headBlock, sr1.IndexedBlocks)
	}

	paused, release := armPause()
	// Cross into a new head map (not yet in filterMapCache) so writeFinishedMaps
	// writes > rowsPerBatch (1024) rows and yields with indexedRange.blocks =
	// [0, boundaryBlock) and headIndexed = false.
	ts.chain.addBlocks(10, 20, 2, 4, false)
	waitForTempRange(t, paused)

	matches, err := GetPotentialMatches(ctx, mb, victimBlock, headBlock, nil, topics)
	release()
	if err != nil {
		t.Fatalf("GetPotentialMatches during tempRange failed: %v", err)
	}

	sr2, err := mb.SyncLogIndex(ctx)
	if err != nil {
		t.Fatalf("post-search SyncLogIndex failed: %v", err)
	}
	if !sr2.ValidBlocks.Includes(victimBlock) {
		t.Fatalf("expected block %d to remain in ValidBlocks %v", victimBlock, sr2.ValidBlocks)
	}
	var found bool
	for _, l := range matches {
		if l.BlockNumber == victimBlock && l.TxIndex == targetLog.TxIndex && l.Index == targetLog.Index {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("block %d log was dropped during tempRange while declared valid in ValidBlocks %v", victimBlock, sr2.ValidBlocks)
	}
}

func TestGetBlockLvPointerEmptyTempRange(t *testing.T) {
	ts, armPause := newTempRangeTestSetup(t)

	// Stay within map 0 initially so rewriting from map 0 produces tempRange.blocks = [0, 0).
	ts.chain.addBlocks(2, 1, 1, 1, false)
	ts.setHistory(0, false)
	ts.fm.WaitIdle()
	if ts.fm.indexedRange.maps.Last() != 0 {
		t.Fatalf("expected single map 0, got %v", ts.fm.indexedRange.maps)
	}

	ctx := context.Background()
	mb := ts.fm.NewMatcherBackend()
	defer mb.Close()

	sr1, err := mb.SyncLogIndex(ctx)
	if err != nil {
		t.Fatalf("initial SyncLogIndex failed: %v", err)
	}

	paused, release := armPause()
	// Spill into map 1 while rewriting map 0 so > rowsPerBatch (1024) rows are
	// written during tempRange with indexedRange.blocks = [0, 0).
	ts.chain.addBlocks(10, 20, 2, 4, false)
	waitForTempRange(t, paused)

	ptr, err := mb.GetBlockLvPointer(ctx, sr1.IndexedBlocks.AfterLast())
	release()
	if err != nil {
		t.Fatalf("GetBlockLvPointer during empty tempRange failed: %v", err)
	}
	if ptr != 0 {
		t.Fatalf("expected lvPointer 0 during empty tempRange, got %d", ptr)
	}
	sr2, err := mb.SyncLogIndex(ctx)
	if err != nil {
		t.Fatalf("post-search SyncLogIndex failed: %v", err)
	}
	if !sr2.ValidBlocks.IsEmpty() {
		t.Fatalf("expected empty ValidBlocks after map 0 tempRange, got %v", sr2.ValidBlocks)
	}
}

type invertedLvPointerBackend struct {
	MatcherBackend
	first uint64
	last  uint64
	calls int
}

func (b *invertedLvPointerBackend) GetBlockLvPointer(ctx context.Context, blockNumber uint64) (uint64, error) {
	b.calls++
	if b.calls == 1 {
		return b.first, nil
	}
	return b.last, nil
}

func TestGetPotentialMatchesInvertedRange(t *testing.T) {
	ts, _ := newTempRangeTestSetup(t)
	ts.chain.addBlocks(10, 5, 2, 2, false)
	ts.setHistory(0, false)
	ts.fm.WaitIdle()

	mb := ts.fm.NewMatcherBackend()
	defer mb.Close()

	for _, tc := range []struct {
		name  string
		first uint64
		last  uint64
	}{
		{name: "empty_temp_range_zero_end", first: 4955, last: 0},
		{name: "equal_pointers", first: 4955, last: 4955},
		{name: "reorg_lower_end", first: 4955, last: 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := &invertedLvPointerBackend{
				MatcherBackend: mb,
				first:          tc.first,
				last:           tc.last,
			}
			matches, err := GetPotentialMatches(context.Background(), wrapped, 5, 9, nil, [][]common.Hash{{common.Hash{1}}})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(matches) != 0 {
				t.Fatalf("expected no matches for inverted range [%d, %d), got %d", tc.first, tc.last, len(matches))
			}
		})
	}
}
