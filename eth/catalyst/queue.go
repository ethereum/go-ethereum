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

package catalyst

import (
	"slices"
	"sync"

	"github.com/ethereum/go-ethereum/beacon/engine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/miner"
)

// maxTrackedPayloads is the maximum number of prepared payloads the execution
// engine tracks before evicting old ones. Ideally we should only ever track the
// latest one; but have a slight wiggle room for non-ideal conditions.
const maxTrackedPayloads = 10

// maxTrackedHeaders is the maximum number of executed payloads the execution
// engine tracks before evicting old ones. These are tracked outside the chain
// during initial sync to allow ForkchoiceUpdate to reference past blocks via
// hashes only. For the sync target it would be enough to track only the latest
// header, but snap sync also needs the latest finalized height for the ancient
// limit.
const maxTrackedHeaders = 96

const (
	// maxStashedBlocks is the maximum number of side blocks the execution engine
	// holds back for a later forkchoice update before evicting old ones. It has
	// to cover the blocks a beacon client delivers between two forkchoice updates
	// while it syncs a side branch.
	maxStashedBlocks = 256

	// maxStashedSize is the maximum total size of the held back side blocks.
	maxStashedSize = 128 * 1024 * 1024
)

// payloadQueueItem represents an id->payload tuple to store until it's retrieved
// or evicted.
type payloadQueueItem struct {
	id      engine.PayloadID
	payload *miner.Payload
}

// payloadQueue tracks the latest handful of constructed payloads to be retrieved
// by the beacon chain if block production is requested.
type payloadQueue struct {
	payloads []*payloadQueueItem
	lock     sync.RWMutex
}

// newPayloadQueue creates a pre-initialized queue with a fixed number of slots
// all containing empty items.
func newPayloadQueue() *payloadQueue {
	return &payloadQueue{
		payloads: make([]*payloadQueueItem, maxTrackedPayloads),
	}
}

// put inserts a new payload into the queue at the given id.
func (q *payloadQueue) put(id engine.PayloadID, payload *miner.Payload) {
	q.lock.Lock()
	defer q.lock.Unlock()

	copy(q.payloads[1:], q.payloads)
	q.payloads[0] = &payloadQueueItem{
		id:      id,
		payload: payload,
	}
}

// get retrieves a previously stored payload item or nil if it does not exist.
func (q *payloadQueue) get(id engine.PayloadID, full bool) *engine.ExecutionPayloadEnvelope {
	q.lock.RLock()
	defer q.lock.RUnlock()

	for _, item := range q.payloads {
		if item == nil {
			return nil // no more items
		}
		if item.id == id {
			if !full {
				return item.payload.Resolve()
			}
			return item.payload.ResolveFull()
		}
	}
	return nil
}

// getWithDetails returns the tracked local payload with the given state root,
// along with the block construction details.
//
// The state root is used as the key because the consensus client may mutate
// the returned payload externally by modifying fields (such as Extra), which
// would otherwise change the block hash.
func (q *payloadQueue) getWithDetails(root common.Hash) (*types.Block, []*types.Receipt, []*types.Transaction, []uint32) {
	q.lock.RLock()
	defer q.lock.RUnlock()

	for _, item := range q.payloads {
		if item == nil {
			return nil, nil, nil, nil // no more items
		}
		block, receipts, revertedTxs, revertedIdx := item.payload.FullBlockAndReceipts()
		if block != nil && block.Root() == root {
			return block, receipts, revertedTxs, revertedIdx
		}
	}
	return nil, nil, nil, nil
}

// has checks if a particular payload is already tracked.
func (q *payloadQueue) has(id engine.PayloadID) bool {
	q.lock.RLock()
	defer q.lock.RUnlock()

	for _, item := range q.payloads {
		if item == nil {
			return false
		}
		if item.id == id {
			return true
		}
	}
	return false
}

// headerQueueItem represents an hash->header tuple to store until it's retrieved
// or evicted.
type headerQueueItem struct {
	hash   common.Hash
	header *types.Header
}

// headerQueue tracks the latest handful of constructed headers to be retrieved
// by the beacon chain if block production is requested.
type headerQueue struct {
	headers []*headerQueueItem
	lock    sync.RWMutex
}

// newHeaderQueue creates a pre-initialized queue with a fixed number of slots
// all containing empty items.
func newHeaderQueue() *headerQueue {
	return &headerQueue{
		headers: make([]*headerQueueItem, maxTrackedHeaders),
	}
}

// put inserts a new header into the queue at the given hash.
func (q *headerQueue) put(hash common.Hash, data *types.Header) {
	q.lock.Lock()
	defer q.lock.Unlock()

	copy(q.headers[1:], q.headers)
	q.headers[0] = &headerQueueItem{
		hash:   hash,
		header: data,
	}
}

// get retrieves a previously stored header item or nil if it does not exist.
func (q *headerQueue) get(hash common.Hash) *types.Header {
	q.lock.RLock()
	defer q.lock.RUnlock()

	for _, item := range q.headers {
		if item == nil {
			return nil // no more items
		}
		if item.hash == hash {
			return item.header
		}
	}
	return nil
}

// blockStash tracks side blocks that could not be executed when they were
// delivered, because the state of their fork point is not live anymore. They
// are kept in memory, outside the chain, until a forkchoice update asks for
// their branch to be adopted.
type blockStash struct {
	blocks map[common.Hash]*types.Block
	order  []common.Hash // Hashes of the tracked blocks, oldest first
	size   uint64        // Total size of the tracked blocks
	lock   sync.Mutex
}

// newBlockStash creates an empty block stash.
func newBlockStash() *blockStash {
	return &blockStash{
		blocks: make(map[common.Hash]*types.Block),
	}
}

// put tracks the given block, evicting the oldest ones if the stash is full.
func (s *blockStash) put(block *types.Block) {
	s.lock.Lock()
	defer s.lock.Unlock()

	if _, ok := s.blocks[block.Hash()]; ok {
		return
	}
	s.blocks[block.Hash()] = block
	s.order = append(s.order, block.Hash())
	s.size += block.Size()

	for len(s.order) > maxStashedBlocks || (s.size > maxStashedSize && len(s.order) > 1) {
		s.size -= s.blocks[s.order[0]].Size()
		delete(s.blocks, s.order[0])
		s.order = s.order[1:]
	}
}

// get retrieves a previously tracked block or nil if it does not exist.
func (s *blockStash) get(hash common.Hash) *types.Block {
	s.lock.Lock()
	defer s.lock.Unlock()

	return s.blocks[hash]
}

// remove drops the given blocks from the stash.
func (s *blockStash) remove(blocks types.Blocks) {
	s.lock.Lock()
	defer s.lock.Unlock()

	for _, block := range blocks {
		if _, ok := s.blocks[block.Hash()]; ok {
			s.size -= block.Size()
			delete(s.blocks, block.Hash())
		}
	}
	s.order = slices.DeleteFunc(s.order, func(hash common.Hash) bool {
		_, ok := s.blocks[hash]
		return !ok
	})
}
