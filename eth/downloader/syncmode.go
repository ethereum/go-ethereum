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

package downloader

import (
	"sync"

	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/log"
)

// syncModer is responsible for managing the downloader's sync mode. It takes the
// user's preference at startup and then determines the appropriate sync mode
// based on the current chain status.
type syncModer struct {
	mode  ethconfig.SyncMode
	chain BlockChain
	disk  ethdb.KeyValueReader
	lock  sync.Mutex
}

func newSyncModer(mode ethconfig.SyncMode, chain BlockChain, disk ethdb.KeyValueReader) *syncModer {
	if mode == ethconfig.FullSync {
		// The database seems empty as the current block is the genesis. Yet the snap
		// block is ahead, so snap sync was enabled for this node at a certain point.
		// The scenarios where this can happen is
		// * if an internal reset (a fork config change or corruption recovery)
		//   rolled a snap sync node back below the sync point.
		// * the last snap sync is not finished while user specifies a full sync this
		//   time. But we don't have any recent state for full sync.
		// In these cases however it's safe to reenable snap sync.
		fullBlock, snapBlock := chain.CurrentBlock(), chain.CurrentSnapBlock()
		if fullBlock.Number.Uint64() == 0 && snapBlock.Number.Uint64() > 0 {
			mode = ethconfig.SnapSync
			log.Warn("Switching from full-sync to snap-sync", "reason", "snap-sync incomplete")
		} else if !chain.HasState(fullBlock.Root) {
			if chain.ArchiveMode() {
				// Snap sync would purge the state history of an archive node,
				// refuse to switch and leave the recovery to the operator.
				log.Error("Refusing to switch archive node to snap-sync, it would delete the state history", "reason", "head state missing", "head", fullBlock.Number, "hash", fullBlock.Hash())
			} else {
				mode = ethconfig.SnapSync
				log.Warn("Switching from full-sync to snap-sync", "reason", "head state missing")
			}
		} else {
			// Grant the full sync mode
			log.Info("Enabled full-sync", "head", fullBlock.Number, "hash", fullBlock.Hash())
		}
	} else {
		head := chain.CurrentBlock()
		if head.Number.Uint64() > 0 && chain.HasState(head.Root) {
			mode = ethconfig.FullSync
			log.Info("Switching from snap-sync to full-sync", "reason", "snap-sync complete")
		} else {
			// If snap sync was requested and our database is empty, grant it
			log.Info("Enabled snap-sync", "head", head.Number, "hash", head.Hash())
		}
	}
	return &syncModer{
		mode:  mode,
		chain: chain,
		disk:  disk,
	}
}

// get retrieves the current sync mode, either explicitly set, or derived
// from the chain status.
func (m *syncModer) get(report bool) ethconfig.SyncMode {
	m.lock.Lock()
	defer m.lock.Unlock()

	// If we're in snap sync mode, return that directly
	if m.mode == ethconfig.SnapSync {
		return ethconfig.SnapSync
	}
	logger := log.Debug
	if report {
		logger = log.Info
	}
	// We are probably in full sync, but an internal reset may have rewound the
	// chain below the snap sync pivot, check if we should re-enable snap sync.
	head := m.chain.CurrentBlock()
	if pivot := rawdb.ReadLastPivotNumber(m.disk); pivot != nil {
		if head.Number.Uint64() < *pivot {
			if m.chain.ArchiveMode() {
				m.refuseSnap(report, "chain is lagging behind the pivot", head)
				return ethconfig.FullSync
			}
			logger("Reenabled snap-sync as chain is lagging behind the pivot", "head", head.Number, "pivot", pivot)
			return ethconfig.SnapSync
		}
	}
	// We are in a full sync, but the associated head state is missing. To complete
	// the head state, forcefully rerun the snap sync. Note it doesn't mean the
	// persistent state is corrupted, just mismatch with the head block.
	if !m.chain.HasState(head.Root) {
		if m.chain.ArchiveMode() {
			m.refuseSnap(report, "chain is stateless", head)
			return ethconfig.FullSync
		}
		logger("Reenabled snap-sync as chain is stateless")
		return ethconfig.SnapSync
	}
	// Nope, we're really full syncing
	return ethconfig.FullSync
}

// refuseSnap logs that an archive node is not switched back to snap sync. Snap
// sync purges the state history once it completes, which would silently destroy
// the archive; it's better to keep full syncing and let the operator decide.
func (m *syncModer) refuseSnap(report bool, reason string, head *types.Header) {
	logger := log.Debug
	if report {
		logger = log.Error
	}
	logger("Refusing to reenable snap-sync on archive node, it would delete the state history", "reason", reason, "head", head.Number, "hash", head.Hash())
}

// disableSnap disables the snap sync mode and reports whether the mode was
// actually flipped.
func (m *syncModer) disableSnap() bool {
	m.lock.Lock()
	defer m.lock.Unlock()

	if m.mode == ethconfig.FullSync {
		return false
	}
	m.mode = ethconfig.FullSync
	return true
}
