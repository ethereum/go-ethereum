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

// Package core implements the Ethereum consensus protocol.
package core

import (
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"
	"github.com/ethereum/go-ethereum/common/mclock"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
)

const (
	queueCapacity        = 8 // size of block data pre-fetch queue
	rawReceiptsCacheSize = 8
	logFrequency         = time.Second * 20 // log info frequency during long indexing/unindexing process
	headLogDelay         = time.Second      // head indexing log info delay (do not log if finished faster)

	enableIndexStats = true
)

// Indexer implementations registered to the blockchain receive synchronous
// updates of the canonical chain head and can also request historical chain
// data.
// Note that the interface functions are called while the chain mutex is held,
// which allows the index to stay in sync with the canonical chain and be sure
// that the delivered historical data are always consistent with the chain head
// seen by the indexer. The implementation should never block and expensive
// indexing operations should be performed asynchronously.
type Indexer interface {
	// Register passes a guaranteed non-blocking callback function that the
	// indexer can use to request historical block data. Once requestBlock is
	// called for a block number between the latest head and history cutoff
	// point, it is guaranteed that either the block is delivered through
	// AddBlockData or invalidated by Revert or SetHistoryCutoff.
	Register(requestBlock func(uint64) bool)
	// AddBlockData delivers a header and receipts belonging to a block that is
	// either a direct descendant of the latest delivered head or the first one
	// in the last requested range.
	AddBlockData(block *types.Block, receipts types.Receipts)
	// Revert rewinds the index to the given head block. Subsequent AddBlockData
	// calls will deliver blocks starting from this point.
	Revert(header *types.Header)
	// SetHistoryCutoff signals the historical cutoff point to the indexer.
	SetHistoryCutoff(blockNumber uint64)
	// SetFinalized signals the latest finalized block number to the indexer.
	SetFinalized(blockNumber uint64)
	// Suspend signals to the indexer that block processing has started and
	// any non-essential asynchronous tasks of the indexer should be suspended.
	// The next AddBlockData call signals the end of the suspended state.
	Suspend()
	// Stop initiates indexer shutdown. No subsequent calls are made through this
	// interface after Stop.
	Stop()
}

// indexServers operates as a part of BlockChain and can serve multiple chain
// indexers that implement the Indexer interface.
type indexServers struct {
	lock             sync.Mutex
	servers          []*indexServer
	chain            *BlockChain
	rawReceiptsCache *lru.Cache[common.Hash, []*types.Receipt]

	lastHead                  *types.Header
	lastHeadBlock             *types.Block
	lastHeadReceipts          types.Receipts
	finalBlock, historyCutoff uint64

	closeCh chan struct{}
	closeWg sync.WaitGroup
}

// init initializes indexServers.
func (f *indexServers) init(chain *BlockChain) {
	f.lock.Lock()
	defer f.lock.Unlock()

	f.chain = chain
	f.lastHead = chain.CurrentBlock()
	if f.lastHead != nil {
		f.lastHeadBlock = chain.GetBlock(f.lastHead.Hash(), f.lastHead.Number.Uint64())
		f.lastHeadReceipts = chain.GetRawReceipts(f.lastHead.Hash(), f.lastHead.Number.Uint64())
	}
	f.closeCh = make(chan struct{})
	f.rawReceiptsCache = lru.NewCache[common.Hash, []*types.Receipt](rawReceiptsCacheSize)
}

// stop shuts down all registered Indexers and their serving goroutines.
func (f *indexServers) stop() {
	f.lock.Lock()
	defer f.lock.Unlock()

	close(f.closeCh)
	f.closeWg.Wait()
	f.servers = nil
}

// register adds a new Indexer to the chain.
func (f *indexServers) register(indexer Indexer, name string) {
	f.lock.Lock()
	defer f.lock.Unlock()

	server := &indexServer{
		parent:           f,
		indexer:          indexer,
		name:             name,
		revertBlocks:     make(map[uint64]uint64),
		revertCountCh:    make(chan uint64, 1),
		deliveredCountCh: make(chan uint64, 1),
		readSuspendCh:    make(chan bool, 1),
		deliverSuspendCh: make(chan chan struct{}, 1),
		blockRequestCh:   make(chan uint64, queueCapacity),
		blockDataCh:      make(chan blockData, queueCapacity),
	}
	f.closeWg.Add(2)
	if enableIndexStats {
		server.stats = &indexStats{}
		server.stats.total.set(mclock.Now(), true)
		f.closeWg.Add(1)
		go server.printStatsLoop()
	}
	f.servers = append(f.servers, server)
	indexer.Register(server.requestBlock)
	indexer.SetHistoryCutoff(f.historyCutoff)
	indexer.SetFinalized(f.finalBlock)
	if f.lastHeadBlock != nil && f.lastHeadReceipts != nil {
		server.sendHeadBlockData(f.lastHeadBlock, f.lastHeadReceipts)
	}
	go server.historicReadLoop()
	go server.historicDeliverLoop()
}

// cacheRawReceipts caches a set of raw receipts during block processing in order
// to avoid having to read it back from the database during broadcast.
func (f *indexServers) cacheRawReceipts(blockHash common.Hash, blockReceipts types.Receipts) {
	f.rawReceiptsCache.Add(blockHash, blockReceipts)
}

// broadcast sends a new head block to all registered Indexer instances.
func (f *indexServers) broadcast(block *types.Block) {
	f.lock.Lock()
	defer f.lock.Unlock()

	// Note that individual Indexer servers might ignore block bodies and
	// receipts. We still always fetch receipts for simplicity because in the
	// typical case it is cached during block processing and costs nothing.
	blockHash := block.Hash()
	blockReceipts, _ := f.rawReceiptsCache.Get(blockHash)
	if blockReceipts == nil {
		blockReceipts = f.chain.GetRawReceipts(blockHash, block.NumberU64())
		if blockReceipts == nil {
			log.Error("Receipts belonging to new head are missing", "number", block.NumberU64(), "hash", block.Hash())
			return
		}
		f.rawReceiptsCache.Add(blockHash, blockReceipts)
	}
	f.lastHead, f.lastHeadBlock, f.lastHeadReceipts = block.Header(), block, blockReceipts
	for _, server := range f.servers {
		server.sendHeadBlockData(block, blockReceipts)
	}
}

// revert notifies all registered Indexer instances about the chain being rolled
// back to the given head or last common ancestor.
func (f *indexServers) revert(header *types.Header) {
	f.lock.Lock()
	defer f.lock.Unlock()

	for _, server := range f.servers {
		server.revert(header)
	}
}

// setFinalBlock notifies all Indexer instances about the latest finalized block.
func (f *indexServers) setFinalBlock(blockNumber uint64) {
	f.lock.Lock()
	defer f.lock.Unlock()

	if f.finalBlock == blockNumber {
		return
	}
	f.finalBlock = blockNumber
	for _, server := range f.servers {
		server.setFinalBlock(blockNumber)
	}
}

// setHistoryCutoff notifies all Indexer instances about the history cutoff point.
// The indexers cannot expect any data being delivered if needBlocks.First() is
// before this point.
func (f *indexServers) setHistoryCutoff(blockNumber uint64) {
	f.lock.Lock()
	defer f.lock.Unlock()

	if f.historyCutoff == blockNumber {
		return
	}
	f.historyCutoff = blockNumber
	for _, server := range f.servers {
		server.setHistoryCutoff(blockNumber)
	}
}

// setBlockProcessing suspends serving historical blocks requested by the indexers
// while a chain segment is being processed and added to the chain.
func (f *indexServers) setBlockProcessing(processing bool) {
	f.lock.Lock()
	defer f.lock.Unlock()

	for _, server := range f.servers {
		server.setBlockProcessing(processing)
	}
}

// indexServer sends updates to a single Indexer instance. It sends all new heads
// and reorg events, and also sends historical block data upon request.
// It guarantees that Indexer functions are never called concurrently and also
// they always present a consistent view of the chain to the indexer.
type indexServer struct {
	indexerLock sync.Mutex
	parent      *indexServers
	indexer     Indexer // always call under mutex lock; never call after stopped
	stopped     bool

	lastHead                          *types.Header
	deliveredCount                    uint64
	revertCount, lastRevertCount      uint64
	revertBlocks                      map[uint64]uint64
	historyCutoff, missingBlockCutoff uint64

	blockRequestCh   chan uint64    // Indexer => callback -> historicReadLoop (cap=queueCapacity)
	revertCountCh    chan uint64    // indexServer -> historicReadLoop (cap=1)
	deliveredCountCh chan uint64    // historicDeliverLoop -> historicReadLoop (cap=1)
	blockDataCh      chan blockData // historicReadLoop -> historicDeliverLoop => Indexer (cap=queueCapacity)

	readSuspendCh    chan bool          // Indexer => callback -> historicReadLoop (cap=1)
	deliverSuspendCh chan chan struct{} // Indexer => callback -> historicDeliverLoop (cap=1)
	suspended        bool

	testSuspendHookCh       chan struct{} // initialized by test (cap=1)
	name                    string
	processed               uint64
	logged                  bool
	startedAt, lastLoggedAt time.Time
	lastHistoryErrorLog     time.Time
	stats                   *indexStats
}

// blockData represents the indexable data of a single block being sent from the
// reader to the sender goroutine and optionally queued in blockDataCh between.
// It also includes the latest revertCount known before reading the block data,
// which allows the sender to guarantee that all sent block data is always
// consistent with the indexer's canonical chain view while the reading of block
// data can still happen asynchronously.
type blockData struct {
	blockNumber uint64
	valid       bool
	revertCount uint64
	block       *types.Block
	receipts    types.Receipts
}

// sendHeadBlockData immediately sends the latest head block data to the indexer
// and updates the status of the historical block data serving mechanism
// accordingly.
func (s *indexServer) sendHeadBlockData(block *types.Block, receipts types.Receipts) {
	s.indexerLock.Lock()
	defer s.indexerLock.Unlock()

	if s.stopped {
		return
	}
	if block.Hash() == s.lastHead.Hash() {
		return
	}
	s.lastHead = block.Header()
	s.indexer.AddBlockData(block, receipts)
}

// revert immediately reverts the indexer to the given block and updates the
// status of the historical block data serving mechanism accordingly.
func (s *indexServer) revert(header *types.Header) {
	s.indexerLock.Lock()
	defer s.indexerLock.Unlock()

	if s.stopped || s.lastHead == nil {
		return
	}
	if header.Hash() == s.lastHead.Hash() {
		return
	}
	blockNumber := header.Number.Uint64()
	if blockNumber >= s.lastHead.Number.Uint64() {
		panic("invalid indexer revert")
	}
	s.indexer.Revert(header)
	s.revertBlocks[s.revertCount] = blockNumber
	s.revertCount++
	s.lastHead = header
}

func (s *indexServer) requestBlock(blockNumber uint64) bool {
	select {
	case s.blockRequestCh <- blockNumber:
		return true
	default:
		return false
	}
}

func (s *indexServer) historicReadLoop() {
	defer s.parent.closeWg.Done()

	var (
		suspend, suspendBefore       bool
		canDeliver, canDeliverBefore bool
		revertCount                  uint64
		readCount, deliveredCount    uint64
	)
	handleRequest := func(blockNumber uint64) {
		if s.stats != nil {
			now := mclock.Now()
			s.stats.setWaiting(mclock.Now(), suspendBefore, canDeliverBefore, false)
			s.stats.readBlockData.set(now, true)
		}
		s.blockDataCh <- s.readBlockData(blockNumber, revertCount)
		if s.stats != nil {
			s.stats.readBlockData.set(mclock.Now(), false)
		}
		readCount++
	}

	for {
		canDeliver = readCount < deliveredCount+queueCapacity
		waitRequest := canDeliver && !suspend
		if s.stats != nil {
			suspendBefore, canDeliverBefore = suspend, canDeliver
			s.stats.setWaiting(mclock.Now(), suspend, canDeliver, true)
		}
		switch waitRequest {
		case false:
			select {
			case <-s.parent.closeCh:
				return
			case suspend = <-s.readSuspendCh:
			case revertCount = <-s.revertCountCh:
			case deliveredCount = <-s.deliveredCountCh:
			}
		case true:
			select {
			case <-s.parent.closeCh:
				return
			case suspend = <-s.readSuspendCh:
			case revertCount = <-s.revertCountCh:
			case deliveredCount = <-s.deliveredCountCh:
			case req := <-s.blockRequestCh:
				handleRequest(req)
			}
		}
		if s.stats != nil {
			s.stats.setWaiting(mclock.Now(), suspendBefore, canDeliverBefore, false)
		}
	}

}

func (s *indexServer) readBlockData(blockNumber, revertCount uint64) (bd blockData) {
	bd.blockNumber, bd.revertCount = blockNumber, revertCount
	if bd.block = s.parent.chain.GetBlockByNumber(blockNumber); bd.block != nil {
		blockHash := bd.block.Hash()
		bd.receipts, _ = s.parent.rawReceiptsCache.Get(blockHash)
		if bd.receipts == nil {
			// Note: we do not cache historical receipts because the indexer
			// typically requests them once
			bd.receipts = s.parent.chain.GetRawReceipts(blockHash, bd.blockNumber)
		}
		bd.valid = bd.receipts != nil
	}
	return
}

func (s *indexServer) historicDeliverLoop() {
	defer func() {
		s.indexerLock.Lock()
		s.stopped = true
		s.indexer.Stop()
		s.indexerLock.Unlock()
		s.parent.closeWg.Done()
	}()

	var suspended bool
loop:
	for {
		switch suspended {
		case true:
			select {
			case <-s.parent.closeCh:
				return
			case <-s.deliverSuspendCh:
				//fmt.Println("hdl resume")
				suspended = false
			}
		case false:

			select { // always prioritize suspend signal
			case <-s.parent.closeCh:
				return
			case ch := <-s.deliverSuspendCh:
				//fmt.Println("hdl suspend 1")
				close(ch)
				//fmt.Println("hdl suspend 2")
				suspended = true
				continue loop
			default:
			}

			select {
			case <-s.parent.closeCh:
				return
			case ch := <-s.deliverSuspendCh:
				//fmt.Println("hdl suspend 1")
				close(ch)
				//fmt.Println("hdl suspend 2")
				suspended = true
			case bd := <-s.blockDataCh:
				s.deliverBlockData(bd)
			}
		}
	}
}

func (s *indexServer) deliverBlockData(bd blockData) {
	/*var number uint64
	if bd.header != nil {
		number = bd.header.Number.Uint64()
	}
	fmt.Println("*** deliverBlockData", number, bd.header != nil, bd.body != nil, bd.receipts != nil, priority)*/
	s.indexerLock.Lock()
	defer func() {
		s.deliveredCount++
	loop:
		for {
			select {
			case s.deliveredCountCh <- s.deliveredCount:
				break loop
			default:
			}
			select {
			case <-s.deliveredCountCh:
			default:
			}
		}
		s.indexerLock.Unlock()
		//fmt.Println("*** deliverBlockData done", number, bd.header != nil, bd.body != nil, bd.receipts != nil, priority)
	}()

	for i := s.lastRevertCount; i < bd.revertCount; i++ {
		delete(s.revertBlocks, i)
	}
	s.lastRevertCount = bd.revertCount
	for i := bd.revertCount; i < s.revertCount; i++ {
		if s.revertBlocks[i] <= bd.blockNumber {
			return
		}
	}
	if bd.blockNumber < max(s.historyCutoff, s.missingBlockCutoff) ||
		bd.blockNumber > s.lastHead.Number.Uint64() {
		return
	}
	if bd.valid {
		if s.stats != nil {
			s.stats.indexerProcessing.set(mclock.Now(), true)
		}
		s.indexer.AddBlockData(bd.block, bd.receipts)
		if s.stats != nil {
			s.stats.indexerProcessing.set(mclock.Now(), false)
		}
	} else {
		// report error and update missingBlockCutoff in order to
		// avoid spinning forever on the same error.
		if time.Since(s.lastHistoryErrorLog) >= time.Second*10 {
			s.lastHistoryErrorLog = time.Now()
			if bd.block == nil {
				log.Error("Historical block is missing", "number", bd.blockNumber, "hash", bd.block.Hash())
			} else if bd.receipts == nil {
				log.Error("Historical receipts are missing", "number", bd.blockNumber, "hash", bd.block.Hash())
			}
		}
		s.missingBlockCutoff = max(s.missingBlockCutoff, bd.blockNumber+1)
		s.indexer.SetHistoryCutoff(max(s.historyCutoff, s.missingBlockCutoff))
	}
}

// setBlockProcessing suspends serving historical blocks requested by the indexer
// while a chain segment is being processed and added to the chain.
func (s *indexServer) setBlockProcessing(suspend bool) {
	if s.suspended == suspend {
		return
	}
	//fmt.Println("setBlockProcessing", suspend)
	s.suspended = suspend
	// suspend read loop asynchronously
	select {
	case <-s.readSuspendCh:
	default:
	}
	s.readSuspendCh <- suspend
	// block until delivery loop is suspended (Suspend needs indexerLock anyway)
	if suspend {
		ch := make(chan struct{})
		//fmt.Println(" suspend 1")
		s.deliverSuspendCh <- ch
		if s.testSuspendHookCh != nil {
			select {
			case s.testSuspendHookCh <- struct{}{}:
			default:
			}
		}
		//fmt.Println(" suspend 2")
		<-ch
		//fmt.Println(" suspend 3")
		s.indexerLock.Lock()
		s.indexer.Suspend()
		s.indexerLock.Unlock()
	} else {
		s.deliverSuspendCh <- nil
	}
}

// logDelivered periodically prints log messages that report the current state
// of the indexing process. If should be called after processing each new block.
func (s *indexServer) logDelivered(position uint64) {
	if s.processed == 0 {
		s.startedAt = time.Now()
	}
	s.processed++
	if s.logged {
		if time.Since(s.lastLoggedAt) < logFrequency {
			return
		}
	} else {
		if time.Since(s.startedAt) < headLogDelay {
			return
		}
		s.logged = true
	}
	s.lastLoggedAt = time.Now()
	log.Info("Generating "+s.name, "block", position, "processed", s.processed, "elapsed", time.Since(s.startedAt))
}

// logFinished prints a log message that report the end of the indexing process.
// Note that any log message is only printed if the process took longer than
// headLogDelay.
func (s *indexServer) logFinished() {
	if s.logged {
		log.Info("Finished "+s.name, "processed", s.processed, "elapsed", time.Since(s.startedAt))
		s.logged = false
	}
	s.processed = 0
}

// setFinalBlock notifies the Indexer instance about the latest finalized block.
func (s *indexServer) setFinalBlock(blockNumber uint64) {
	s.indexerLock.Lock()
	defer s.indexerLock.Unlock()

	if s.stopped {
		return
	}
	s.indexer.SetFinalized(blockNumber)
}

// setHistoryCutoff notifies the Indexer instance about the history cutoff point.
// The indexer cannot expect any data being delivered if needBlocks.First() is
// before this point.
// Note that if some historical block data could not be loaded from the database
// then the historical cutoff point reported to the indexer might be modified by
// missingBlockCutoff. This workaround ensures that the indexing process does not
// get stuck permanently in case of missing data.
func (s *indexServer) setHistoryCutoff(blockNumber uint64) {
	s.indexerLock.Lock()
	defer s.indexerLock.Unlock()

	if s.stopped {
		return
	}
	s.historyCutoff = blockNumber
	s.indexer.SetHistoryCutoff(max(s.historyCutoff, s.missingBlockCutoff))
}

func (s *indexServer) printStatsLoop() {
	defer s.parent.closeWg.Done()
	for {
		select {
		case <-s.parent.closeCh:
			return
		case <-time.After(time.Second * 10):
			s.stats.printAndReset()
		}
	}
}
