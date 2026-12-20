// Copyright 2025 The go-ethereum Authors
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
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/rawdb"
)

// TestHistoryIndexerShortenDeadlock tests that a call to shorten does not
// deadlock when the indexer is active. This specifically targets the case where
// signal.result must be sent to unblock the caller.
func TestHistoryIndexerShortenDeadlock(t *testing.T) {
	// log.SetDefault(log.NewLogger(log.NewTerminalHandlerWithLevel(os.Stderr, log.LevelDebug, true)))
	db := rawdb.NewMemoryDatabase()
	freezer, _ := rawdb.NewStateFreezer(t.TempDir(), false)
	defer freezer.Close()

	histories := makeStateHistories(100)
	for i, h := range histories {
		accountData, storageData, accountIndex, storageIndex := h.encode()
		rawdb.WriteStateHistory(freezer, uint64(i+1), h.meta.encode(), accountIndex, storageIndex, accountData, storageData)
	}
	// As a workaround, assign a future block to keep the initer running indefinitely
	indexer := newHistoryIndexer(db, freezer, 200, typeStateHistory, true)
	defer indexer.close()

	done := make(chan error, 1)
	go func() {
		done <- indexer.shorten(200)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shorten returned an unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for shorten to complete, potential deadlock")
	}
}

func TestHistoryIndexerShorten(t *testing.T) {
	for _, tc := range []struct {
		name    string
		indexed uint64
	}{
		{name: "indexed head", indexed: 2},
		{name: "unindexed head", indexed: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				db        = rawdb.NewMemoryDatabase()
				histories = makeStateHistories(2)
			)
			defer db.Close()

			freezer, err := rawdb.NewStateFreezer(t.TempDir(), false)
			if err != nil {
				t.Fatal(err)
			}
			defer freezer.Close()

			storeIndexMetadata(db, typeStateHistory, 0)
			for i, h := range histories {
				id := uint64(i + 1)
				a, s, ai, si := h.encode()
				if err := rawdb.WriteStateHistory(freezer, id, h.meta.encode(), ai, si, a, s); err != nil {
					t.Fatal(err)
				}
				if id <= tc.indexed {
					if err := indexSingle(id, db, freezer, typeStateHistory); err != nil {
						t.Fatal(err)
					}
				}
			}
			// Start while syncing so the initializer still handles rollbacks.
			indexer := newHistoryIndexer(db, freezer, 2, typeStateHistory, false)
			defer indexer.close()

			// Shorten removes the old head from the index if it was indexed.
			if err := indexer.shorten(2); err != nil {
				t.Fatal(err)
			}
			if metadata := loadIndexMetadata(db, typeStateHistory); metadata == nil || metadata.Last != 1 {
				t.Fatalf("unexpected index progress after rollback: %+v", metadata)
			}
			for elem := range histories[1].forEach() {
				if len(readStateIndex(elem.key(), db)) != 0 {
					t.Fatalf("stale entry for %s", elem.key())
				}
			}
			if remain := indexer.initer.remain(); remain != 0 {
				t.Fatalf("unexpected remaining history count: %d", remain)
			}
			// Rolling back the final record clears the index. The initializer
			// can still accept a replacement history at ID 1.
			if err := indexer.shorten(1); err != nil {
				t.Fatal(err)
			}
			if metadata := loadIndexMetadata(db, typeStateHistory); metadata != nil {
				t.Fatalf("unexpected index progress for empty history: %+v", metadata)
			}
			if err := indexer.extend(1); err != nil {
				t.Fatal(err)
			}
		})
	}
}
