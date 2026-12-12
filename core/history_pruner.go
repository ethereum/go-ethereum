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
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/history"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
)

var (
	historyPruneTimer = metrics.NewRegisteredResettingTimer("chain/history/prune", nil)
	historyTailGauge  = metrics.NewRegisteredGauge("chain/history/tail", nil)
	historyLagGauge   = metrics.NewRegisteredGauge("chain/history/lag", nil) // blocks behind the window, waiting for unindexing
)

// pruneChainHistory prunes block bodies, receipts and block access lists below
// the given target block.
//
// Transaction index entries are not removed here. They are unindexed by the
// transaction indexer, which needs the block bodies to find them, so the target
// must not exceed the tail of the transaction index.
func (bc *BlockChain) pruneChainHistory(target uint64) error {
	tail, err := bc.db.Tail(rawdb.ChainFreezerBlockDataGroup)
	if err != nil {
		return err
	}
	if tail >= target {
		return nil
	}
	start := time.Now()
	if _, err := bc.db.TruncateTail(rawdb.ChainFreezerBlockDataGroup, target); err != nil {
		return err
	}
	// Block access lists are kept in their own tail group, as they only exist
	// after EIP-7928, but they are no more useful than the bodies beyond the window.
	if _, err := bc.db.TruncateTail(rawdb.ChainFreezerBALGroup, target); err != nil {
		return err
	}
	bc.updateHistoryPrunePoint(target)

	historyPruneTimer.UpdateSince(start)
	historyTailGauge.Update(int64(target))
	log.Info("Pruned chain history", "from", tail, "to", target, "elapsed", common.PrettyDuration(time.Since(start)))
	return nil
}

// updateHistoryPrunePoint updates the atomic prune point on the blockchain.
func (bc *BlockChain) updateHistoryPrunePoint(blockNumber uint64) {
	hash := bc.GetCanonicalHash(blockNumber)
	bc.historyPrunePoint.Store(&history.PrunePoint{
		BlockNumber: blockNumber,
		BlockHash:   hash,
	})
}

// historyPruner continuously prunes old block bodies and receipts, maintaining
// a rolling window of recent blocks.
type historyPruner struct {
	historyBlocks uint64
	chain         *BlockChain
	term          chan chan struct{}
	closed        chan struct{}
}

// newHistoryPruner creates a new history pruner and starts its background loop.
func newHistoryPruner(historyBlocks uint64, chain *BlockChain) *historyPruner {
	pruner := &historyPruner{
		historyBlocks: historyBlocks,
		chain:         chain,
		term:          make(chan chan struct{}),
		closed:        make(chan struct{}),
	}
	go pruner.loop()
	log.Info("Initialized rolling history pruner", "window", historyBlocks)
	return pruner
}

// loop is the main background goroutine that periodically checks if pruning is needed.
func (p *historyPruner) loop() {
	defer close(p.closed)

	// Fire immediately on first run
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-timer.C:
			p.prune()
			timer.Reset(3 * time.Hour)

		case ch := <-p.term:
			close(ch)
			return
		}
	}
}

// prune performs a single round of pruning if needed.
func (p *historyPruner) prune() {
	head := p.chain.CurrentBlock()
	if head == nil {
		return
	}
	headNum := head.Number.Uint64()
	if headNum <= p.historyBlocks {
		return
	}
	target := headNum - p.historyBlocks

	// Sanity check that target has been frozen.
	frozen, err := p.chain.db.Ancients()
	if err != nil {
		log.Error("Failed to retrieve frozen range", "err", err)
		return
	}
	if target > frozen {
		log.Error("Rolling pruner target exceeds frozen range", "target", target, "frozen", frozen, "head", headNum, "window", p.historyBlocks)
		return
	}
	// The transaction indexer unindexes the blocks leaving the window, reading
	// their bodies to do so. Never prune past its progress, otherwise the index
	// entries of the pruned blocks could not be removed anymore.
	want := target
	if p.chain.txIndexer != nil {
		if tail := rawdb.ReadTxIndexTail(p.chain.db); tail != nil && *tail < target {
			log.Info("Rolling history pruning waits for transaction unindexing", "target", target, "indextail", *tail)
			target = *tail
		}
	}
	if err := p.chain.pruneChainHistory(target); err != nil {
		log.Error("Failed to prune chain history", "err", err, "target", target)
		return
	}
	historyLagGauge.Update(int64(want - target))
}

// close signals the pruner to stop and waits for it to exit.
func (p *historyPruner) close() {
	ch := make(chan struct{})
	select {
	case p.term <- ch:
		<-ch
	case <-p.closed:
	}
}
