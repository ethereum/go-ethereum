// Copyright 2020 The go-ethereum Authors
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
	"testing"

	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
)

// TestSnapSyncComplete verifies that both sync protocols reactivate the trie
// database and that snap/2 adopts the downloaded flat state immediately.
func TestSnapSyncComplete(t *testing.T) {
	for _, isSnapV2 := range []bool{false, true} {
		_, _, chain, err := newCanonical(ethash.NewFaker(), 8, true)
		if err != nil {
			t.Fatalf("failed to create chain: %v", err)
		}
		defer chain.Stop()

		// Use the existing chain state as the result of the sync.
		head := chain.CurrentBlock()
		if err := chain.triedb.Commit(head.Root, false); err != nil {
			t.Fatal(err)
		}
		if err := chain.SnapSyncStart(); err != nil {
			t.Fatalf("failed to start snap sync: %v", err)
		}
		if rawdb.ReadSnapSyncStatusFlag(chain.db) != rawdb.StateSyncRunning {
			t.Fatal("sync flag should be set during snap sync")
		}

		// Both sync protocols should make the new head available.
		if err := chain.SnapSyncComplete(head.Hash(), isSnapV2); err != nil {
			t.Fatalf("failed to complete snap sync (v2=%v): %v", isSnapV2, err)
		}
		if rawdb.ReadSnapSyncStatusFlag(chain.db) != rawdb.StateSyncFinished {
			t.Fatal("sync flag should be cleared after snap sync")
		}
		if !chain.HasState(head.Root) {
			t.Fatal("head state unavailable after snap sync")
		}

		// Snap/1 may still be rebuilding its snapshot in the background.
		if isSnapV2 {
			if err := chain.triedb.VerifyState(head.Root); err != nil {
				t.Fatalf("adopted snapshot not immediately usable: %v", err)
			}
		}
	}
}
