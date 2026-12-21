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
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
)

// ErrDeferredBlockWrite indicates a local write failure or an import blocked by one.
var ErrDeferredBlockWrite = errors.New("deferred block write failed")

// blockWrite commits a validated block and its state exactly once.
type blockWrite func() error

// pendingBlockWrite lets readers wait without keeping the StateDB alive.
type pendingBlockWrite struct {
	hash   common.Hash
	number uint64
	done   chan struct{}
	err    error
}

func newPendingBlockWrite(block *types.Block) *pendingBlockWrite {
	return &pendingBlockWrite{
		hash:   block.Hash(),
		number: block.NumberU64(),
		done:   make(chan struct{}),
	}
}

// InsertBlockWithoutSetHeadDeferred validates a block and schedule its write.
// at the background. Callers that need the block or its state must wait with
// WaitBlockWrite.
func (bc *BlockChain) InsertBlockWithoutSetHeadDeferred(ctx context.Context, block *types.Block) error {
	// Fallback to regular mode if the tracer hooks have been registered,
	// ensuring the hooks such as OnBlockEnd and OnStateUpdate can be called
	// with accurate information.
	if bc.logger != nil {
		_, err := bc.InsertBlockWithoutSetHead(ctx, block, false)
		return err
	}

	// The writer inherits chainmu only after a successful handoff.
	if !bc.chainmu.TryLock() {
		return errChainStopped
	}
	handedOver := false
	defer func() {
		if !handedOver {
			bc.chainmu.Unlock()
		}
	}()

	// Short circuit if the write of previous block is failed
	if failed := bc.pendingWrite.Load(); failed != nil {
		hash := block.Hash()
		if hash == failed.hash {
			return failed.err
		}
		return fmt.Errorf("cannot import block %s: %w for previous block %s", hash, ErrDeferredBlockWrite, failed.hash)
	}

	// Insert the block with defer write required
	result, err := bc.insertChain(ctx, types.Blocks{block}, insertOptions{deferWrite: true})
	if err != nil {
		return err
	}
	// Short circuit if nothing to write, such as known block
	if result.write == nil {
		return nil
	}
	// Hand the write task to the background thread
	pending := newPendingBlockWrite(block)
	bc.pendingWrite.Store(pending)
	handedOver = true
	go bc.finishBlockWrite(result.write, pending)
	return nil
}

// finishBlockWrite owns the chain mutex until the block and its state are written.
func (bc *BlockChain) finishBlockWrite(write blockWrite, pending *pendingBlockWrite) {
	defer bc.chainmu.Unlock()
	defer close(pending.done)

	if err := write(); err != nil {
		pending.err = fmt.Errorf("%w for %s: %w", ErrDeferredBlockWrite, pending.hash, err)
		log.Error("Failed to write validated block", "number", pending.number, "hash", pending.hash, "err", err)
		return
	}
	bc.pendingWrite.Store(nil)
}

// WaitBlockWrite returns the result of the pending write for hash, or nil if
// there is no matching write. Canceling the wait leaves the write running.
func (bc *BlockChain) WaitBlockWrite(ctx context.Context, hash common.Hash) error {
	pending := bc.pendingWrite.Load()
	if pending == nil || pending.hash != hash {
		return nil
	}
	select {
	case <-pending.done:
		return pending.err
	case <-ctx.Done():
		return ctx.Err()
	}
}
