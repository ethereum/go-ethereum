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

package downloader

import (
	"testing"

	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
)

// TestSyncModeArchiveNoSnapFallback tests that a full-syncing archive node is
// never switched back to snap sync, as snap sync would purge its state history,
// while a non-archive node still is.
func TestSyncModeArchiveNoSnapFallback(t *testing.T) {
	for _, archive := range []bool{false, true} {
		db := rawdb.NewMemoryDatabase()
		cfg := core.DefaultConfig().WithStateScheme(rawdb.PathScheme).WithArchive(archive)
		chain, err := core.NewBlockChain(db, testGspec, ethash.NewFaker(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		_, blocks, _ := core.GenerateChainWithGenesis(testGspec, ethash.NewFaker(), 8, nil)
		if _, err := chain.InsertChain(blocks); err != nil {
			t.Fatal(err)
		}
		moder := newSyncModer(ethconfig.FullSync, chain, db)
		if mode := moder.get(true); mode != ethconfig.FullSync {
			t.Fatalf("archive=%v: initial sync mode: have %v, want %v", archive, mode, ethconfig.FullSync)
		}
		// Pretend the chain was rewound below an earlier snap sync pivot.
		rawdb.WriteLastPivotNumber(db, chain.CurrentBlock().Number.Uint64()+1)

		want := ethconfig.SnapSync
		if archive {
			want = ethconfig.FullSync
		}
		if mode := moder.get(true); mode != want {
			t.Fatalf("archive=%v: sync mode behind pivot: have %v, want %v", archive, mode, want)
		}
		chain.Stop()
	}
}
