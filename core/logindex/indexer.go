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

package logindex

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
)

const (
	headCacheSize      = 4
	maxUpdateThreads   = 6 // should be even
	maxExpectedBlocks  = 8 // >= core.queueCapacity
	mergeEntryPrefetch = 20000

	debugTableInfo = true
)

// Config contains the configuration options for NewIndexer.
type Config struct {
	History  uint64 // number of historical blocks to index (0 means index everything)
	Disabled bool   // disables indexing completely
}

type Params struct {
	tableLevels                []uint64
	fileStorageThresholdHeight uint
	topLevelMinUnique          uint
	baseTableThreshold         uint64
}

var DefaultParams = &Params{
	tableLevels:                []uint64{0x1, 0x10, 0x100, 0x1000, 0x10000, 0x100000, 0x400000},
	fileStorageThresholdHeight: 12,
	topLevelMinUnique:          3, //TODO config
}

// Indexer implements core.Indexer.
type Indexer struct {
	lock         sync.Mutex
	params       *Params
	config       Config
	requestBlock func(uint64) bool

	files                                  *tableFiles
	storage                                *tableStorage
	tableUpdater                           *tableUpdater
	expectedBlockTables, receivedBlockData common.RangeSet[uint64]
	blockData                              map[uint64]*cachedBlockData
	headBlock, finalBlock, cutoffBlock     uint64
	headBlockHash                          common.Hash
	requestedInitBlock                     uint64
	recentHeads                            *lru.Cache[common.Hash, *cachedBlockData]
	debugPrintCounter                      int

	shutdown           bool
	storageInitialized bool
}

type cachedBlockData struct {
	block          *types.Block
	receipts       types.Receipts
	canonicalUntil uint64
}

// NewIndexer creates a new Indexer instance.
func NewIndexer(params *Params, config Config, path string) *Indexer {
	params.init()
	fmt.Println("*** PATH", path)
	files, err := newTableFiles(path, 2000000000, 16) //TODO config
	if err != nil {
		log.Crit("Could not open index table file manager", "error", err)
	}
	storage, err := newTableStorage(params, files)
	if err != nil {
		log.Crit("Could not open index table storage", "error", err)
	}
	ix := &Indexer{
		params:             params,
		config:             config,
		files:              files,
		storage:            storage,
		recentHeads:        lru.NewCache[common.Hash, *cachedBlockData](headCacheSize),
		requestedInitBlock: math.MaxUint64,
		blockData:          make(map[uint64]*cachedBlockData),
	}
	ix.tableUpdater = newTableUpdater(
		params,
		maxUpdateThreads,
		storage.tables,
		ix.getChainRange,
		ix.createBlockTable,
		storage.deleteTable,
		ix.mergeTable,
		ix.requestBlockTable,
	)
	return ix
}

// Register implements core.Indexer.
func (ix *Indexer) Register(requestBlock func(uint64) bool) {
	ix.lock.Lock()
	defer ix.lock.Unlock()

	if ix.shutdown {
		return
	}
	ix.requestBlock = requestBlock
	if !ix.storageInitialized {
		ix.requestInitBlock()
	}
}

// AddBlockData implements core.Indexer.
func (ix *Indexer) AddBlockData(block *types.Block, receipts types.Receipts) {
	ix.lock.Lock()
	defer ix.lock.Unlock()

	if ix.shutdown {
		return
	}
	ix.tableUpdater.suspend(false)
	blockNumber := block.NumberU64()
	if ix.requestedInitBlock == blockNumber {
		ix.requestedInitBlock = math.MaxUint64
		if ix.storage.deliverInitBlockHash(blockNumber, block.Hash()) {
			ix.storageInitialized = true
			ix.tableUpdater.start()
		} else {
			ix.requestInitBlock()
		}
	}
	cachedBd := &cachedBlockData{block: block, receipts: receipts, canonicalUntil: blockNumber}
	if blockNumber >= ix.headBlock {
		ix.headBlock = blockNumber
		ix.headBlockHash = block.Hash()
		ix.recentHeads.Add(ix.headBlockHash, cachedBd)
	}
	expected := ix.expectedBlockTables.Includes(blockNumber)
	blockRs := common.SingleRangeSet[uint64](common.NewRange[uint64](blockNumber, 1))
	if ix.tableUpdater.discardDeliveredBlocks() {
		if expected {
			ix.expectedBlockTables = ix.expectedBlockTables.Difference(blockRs)
		}
		return
	}
	if blockNumber == ix.headBlock && !expected {
		ix.expectedBlockTables = ix.expectedBlockTables.Union(blockRs)
		expected = true
	}
	//fmt.Println("AddBlockData", blockNumber, "head", ix.headBlock, "expected", expected, "ebt", ix.expectedBlockTables)
	if !expected {
		//fmt.Println(" unexpected", blockNumber, "required", ix.requiredBlockTables)
		return
	}
	ix.blockData[blockNumber] = cachedBd
	ix.receivedBlockData = ix.receivedBlockData.Union(blockRs)
	ix.tableUpdater.deliveredBlockData(blockNumber) // guaranteed non-blocking
	if debugTableInfo {
		ix.debugPrintCounter++
	}
	if ix.debugPrintCounter == 1000 {
		ix.debugPrintCounter = 0
		completeSet, partialSet, _ := ix.storage.tables()
		fmt.Println("---------------------------------------")
		fmt.Println("+ tables: complete", completeSet.count(), "partial", partialSet.count())
		fmt.Println("+  complete:", completeSet)
		fmt.Println("+  partial:", partialSet)
		fmt.Println("+  expectedBlockTables:", ix.expectedBlockTables.Count(), ix.expectedBlockTables)
		fmt.Println("+  receivedBlockData:", ix.receivedBlockData.Count(), ix.receivedBlockData)
		fmt.Println("---------------------------------------")
	}
}

// Revert implements core.Indexer.
func (ix *Indexer) Revert(header *types.Header) {
	ix.lock.Lock()
	defer ix.lock.Unlock()

	if ix.shutdown {
		return
	}
	ix.tableUpdater.suspend(false)
	blockNumber := header.Number.Uint64()
	if blockNumber >= ix.headBlock {
		log.Error("Invalid indexer revert", "from", ix.headBlock, "to", blockNumber)
		return
	}
	ix.headBlock = blockNumber
	ix.headBlockHash = header.Hash()
	//ix.recentHeads.Add(blockHash, cachedBlockData{header: header, body: body, receipts: receipts, canonicalUntil: blockNumber})
	ix.cutoffBlock = min(ix.cutoffBlock, ix.headBlock+1)
	ix.deleteReceivedBlocksFrom(blockNumber + 1)
	ix.storage.deleteTablesFromBlock(blockNumber + 1)
	for _, key := range ix.recentHeads.Keys() {
		bd, _ := ix.recentHeads.Get(key)
		if bd.canonicalUntil > blockNumber {
			bd.canonicalUntil = blockNumber
		}
	}
	if ix.requestedInitBlock != math.MaxUint64 && ix.requestedInitBlock > blockNumber {
		ix.storage.deliverInitBlockHash(ix.requestedInitBlock, common.Hash{})
		ix.requestedInitBlock = math.MaxUint64
		ix.requestInitBlock()
	}
	ix.tableUpdater.trigger()
}

func (ix *Indexer) deleteReceivedBlocksFrom(blockNumber uint64) {
	remove := common.SingleRangeSet(common.NewRange[uint64](blockNumber, math.MaxUint64-blockNumber))
	for i := range ix.receivedBlockData.Intersection(remove).Iter() {
		delete(ix.blockData, i)
	}
	ix.receivedBlockData = ix.receivedBlockData.Difference(remove)
	ix.expectedBlockTables = ix.expectedBlockTables.Difference(remove)
}

func (ix *Indexer) deleteReceivedBlocksBefore(blockNumber uint64) {
	remove := common.SingleRangeSet(common.NewRange[uint64](0, blockNumber))
	for i := range ix.receivedBlockData.Intersection(remove).Iter() {
		delete(ix.blockData, i)
	}
	ix.receivedBlockData = ix.receivedBlockData.Difference(remove)
	ix.expectedBlockTables = ix.expectedBlockTables.Difference(remove)
}

// SetHistoryCutoff implements core.Indexer.
func (ix *Indexer) SetHistoryCutoff(blockNumber uint64) {
	ix.lock.Lock()
	defer ix.lock.Unlock()

	if ix.shutdown {
		return
	}
	ix.cutoffBlock = min(blockNumber, ix.headBlock+1)
	ix.deleteReceivedBlocksBefore(blockNumber)
	if ix.requestedInitBlock < blockNumber {
		ix.storage.deliverInitBlockHash(ix.requestedInitBlock, common.Hash{})
		ix.requestedInitBlock = math.MaxUint64
		ix.requestInitBlock()
	}
	ix.tableUpdater.trigger()
}

// SetFinalized implements core.Indexer.
func (ix *Indexer) SetFinalized(blockNumber uint64) {
	ix.lock.Lock()
	defer ix.lock.Unlock()

	if ix.shutdown {
		return
	}
	ix.finalBlock = blockNumber
	ix.tableUpdater.trigger()
}

// Suspend implements core.Indexer.
func (ix *Indexer) Suspend() {
	ix.lock.Lock()
	defer ix.lock.Unlock()

	ix.tableUpdater.suspend(true)
}

// Stop implements core.Indexer.
func (ix *Indexer) Stop() {
	fmt.Println("Stop")
	ix.lock.Lock()
	if ix.shutdown {
		ix.lock.Unlock()
		return
	}
	ix.shutdown = true
	ix.lock.Unlock()
	if ix.storageInitialized {
		ix.tableUpdater.stop()
		fmt.Println(" updater stopped")
	}
	ix.storage.close()
	fmt.Println(" table storage stopped")
	ix.files.close()
	fmt.Println(" closed table file manager")
}

// GetRangeReaders implements logquery.logIndex.
func (ix *Indexer) GetRangeReaders(refBlockHash common.Hash, blockRange common.Range[uint64]) []*TableReader {
	ix.lock.Lock()
	defer ix.lock.Unlock()

	//fmt.Println("GetRangeReaders", blockRange, refBlockHash)
	refBd, ok := ix.recentHeads.Get(refBlockHash) //TODO give useful error message
	if !ok {
		return nil
	}
	if refBd.canonicalUntil < blockRange.Last() {
		blockRange.SetLast(refBd.canonicalUntil) //TODO keep non-canonical tables for a short time?
	}
	if blockRange.IsEmpty() {
		return nil
	}
	return ix.storage.getRangeReaders(blockRange)
}

func (ix *Indexer) requestInitBlock() {
	if ix.requestedInitBlock != math.MaxUint64 {
		panic("already waiting for requested init block")
	}
	if ix.storageInitialized {
		return
	}
	reqNumber, ok := ix.storage.requestInitBlockHash()
	if !ok {
		_, _, initPhase := ix.storage.tables()
		if !initPhase {
			ix.storageInitialized = true
			ix.tableUpdater.start()
			return
		}
		panic("cannot initialize index table storage")
	}
	fmt.Println("requesting init block", reqNumber)
	if ix.requestBlock != nil && ix.requestBlock(reqNumber) {
		ix.requestedInitBlock = reqNumber
	}
	return
}

func (ix *Indexer) getChainRange() (head, tail, final uint64) {
	ix.lock.Lock()
	defer ix.lock.Unlock()

	return ix.headBlock, ix.tailBlock(), ix.finalBlock
}

func (ix *Indexer) tailBlock() uint64 {
	return max(ix.cutoffBlock, max(ix.headBlock, ix.config.History-1)-ix.config.History+1)
}

func (ix *Indexer) requestBlockTable(blockNumber uint64) (common.RangeSet[uint64], bool) {
	ix.lock.Lock()
	defer ix.lock.Unlock()

	sent := ix.expectedBlockTables.Count() < maxExpectedBlocks && ix.requestBlock != nil && ix.requestBlock(blockNumber)
	if sent {
		ix.expectedBlockTables = ix.expectedBlockTables.Union(common.SingleRangeSet[uint64](common.NewRange[uint64](blockNumber, 1)))
	}
	//fmt.Println("+++ requestBlockTable", blockNumber, sent, ix.expectedBlockTables)
	return ix.expectedBlockTables, sent // never modified, can return without copying
}

func (ix *Indexer) createBlockTable(blockNumber uint64) error {
	ix.lock.Lock()
	bd := ix.blockData[blockNumber]
	ix.lock.Unlock()
	if bd == nil {
		return errors.New("block data not found in received set")
	}
	block, receipts := bd.block, bd.receipts

	defer func() {
		ix.lock.Lock()
		delete(ix.blockData, blockNumber)
		blockRs := common.SingleRangeSet[uint64](common.NewRange[uint64](blockNumber, 1))
		ix.expectedBlockTables = ix.expectedBlockTables.Difference(blockRs)
		ix.receivedBlockData = ix.receivedBlockData.Difference(blockRs)
		ix.lock.Unlock()
	}()

	id := tableID{level: 0, index: blockNumber}
	complete, partial, initPhase := ix.storage.tables()
	if initPhase {
		return nil
	}
	if partial.includes(id) {
		panic("partial block table already exists")
	}
	if complete.includes(id) {
		return nil
	}
	entries := getBlockEntries(blockNumber, block.ParentHash(), block.Transactions(), receipts)
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Compare(&entries[j]) < 0
	})
	tw, err := ix.storage.addNewTableWriter(id, uint64(len(entries)))
	if err != nil {
		/*complete, partial, _ := ix.storage.tables()
		fmt.Println(" complete", complete[0], "partial", partial[0])*/
		return err
	}
	for _, entry := range entries {
		if err := tw.addEntry(&entry); err != nil {
			return err
		}
	}
	tw.setMeta(TableMeta{
		LastBlockNumber: blockNumber,
		BlockCount:      1,
		LastBlockHash:   block.Hash(),
		ParentHash:      block.ParentHash(),
	})
	for {
		done, err := tw.finalize()
		if err != nil {
			return err
		}
		if done {
			break
		}
	}
	ix.lock.Lock()
	bd = ix.blockData[blockNumber]
	ix.lock.Unlock()
	if bd == nil {
		return ErrTableDeleted // make sure that table is not finalized if source block has been reverted
	}
	if err := ix.storage.finalizeTableWriter(tableID{level: 0, index: blockNumber}); err != nil {
		return err
	}
	return nil
}

func getBlockEntries(blockNumber uint64, parentHash common.Hash, txs types.Transactions, receipts types.Receipts) IndexEntries {
	entryCount := len(txs) + 1
	for _, receipt := range receipts {
		for _, log := range receipt.Logs {
			entryCount += len(log.Topics) + 1
		}
	}

	entries := make(IndexEntries, 0, entryCount)

	if blockNumber > 0 {
		entries = append(entries, IndexEntry{
			IndexValue: IndexValue{
				EntryType: IeBlock,
				Value:     ([32]byte)(parentHash),
			},
			IndexPosition: IndexPosition{
				BlockNumber: blockNumber - 1,
			},
		})
	}
	var cli uint32
	for txi, tx := range txs {
		entries = append(entries, IndexEntry{
			IndexValue: IndexValue{
				EntryType: IeTransaction,
				Value:     ([32]byte)(tx.Hash()),
			},
			IndexPosition: IndexPosition{
				BlockNumber: blockNumber,
				TxIndex:     uint32(txi),
				LogIndex:    cli,
			},
		})
		cli += uint32(len(receipts[txi].Logs))
	}
	for txi, receipt := range receipts {
		for li, log := range receipt.Logs {
			var addr32 [32]byte
			copy(addr32[32-common.AddressLength:], log.Address[:])
			entries = append(entries, IndexEntry{
				IndexValue: IndexValue{
					EntryType: IeAddress,
					Value:     addr32,
				},
				IndexPosition: IndexPosition{
					BlockNumber: blockNumber,
					TxIndex:     uint32(txi),
					LogIndex:    uint32(li),
				},
			})
			for ti, topic := range log.Topics {
				entries = append(entries, IndexEntry{
					IndexValue: IndexValue{
						EntryType: IeTopic0 + uint16(ti),
						Value:     ([32]byte)(topic),
					},
					IndexPosition: IndexPosition{
						BlockNumber: blockNumber,
						TxIndex:     uint32(txi),
						LogIndex:    uint32(li),
					},
				})
			}
		}
	}
	return entries
}

func (ix *Indexer) mergeTable(id tableID, stopFn func() bool) error {
	//fmt.Println("mergeTable", id)
	if id.level == 0 {
		panic("cannot merge table on the lowest level")
	}
	sourceIndices := shiftRangeLevel(common.NewRange[uint64](id.index, 1), ix.params.tableLevels[id.level], ix.params.tableLevels[id.level-1], false)
	readers := make([]*TableReader, sourceIndices.Count())
	var entryCount uint64
	for i := range readers {
		tr, err := ix.storage.getTableReader(tableID{level: id.level - 1, index: sourceIndices.First() + uint64(i)})
		if err != nil {
			return err
		}
		entryCount += tr.EntryCount
		readers[i] = tr
	}
	tw, err := ix.storage.getTableWriter(id)
	/*if err == nil && id.level > 4 {
		fmt.Println("*** Resuming merge", id)
		ix.mergeStatTime -= mclock.Now()
	}*/
	if err == errTableNotFound {
		/*if id.level > 4 {
			fmt.Println("*** Starting merge", id)
			ix.mergeStatTime = -mclock.Now()
			ix.mergeStatCount = 0
		}*/
		tw, err = ix.storage.addNewTableWriter(id, entryCount)
		if err != nil {
			return err
		}
		// initialize table metadata
		r := ix.params.blockRange(id)
		tw.setMeta(TableMeta{
			LastBlockNumber: r.Last(),
			BlockCount:      r.Count(),
			LastBlockHash:   readers[len(readers)-1].Meta.LastBlockHash,
			ParentHash:      readers[0].Meta.ParentHash,
		})
	}
	if err != nil {
		return err
	}
	if tw.entryCount != entryCount {
		return errors.New("entry count mismatch")
	}
	lastEntry, nextEntry := tw.lastAndNextEntry()
	if tw.getPhase() == wpWriteEntries && nextEntry != entryCount {
		if lastEntry == nil {
			//fmt.Println("lastAndNextEntry", "nil", nextEntry)
		} else {
			//fmt.Println("lastAndNextEntry", *lastEntry, nextEntry)
		}
		nextReadPosition := make([]uint64, len(readers))
		nextReadEntries := make([]IndexEntries, len(readers))
		if nextEntry != 0 {
			// find next read position in each source reader
			if lastEntry == nil {
				return errors.New("last entry not found")
			}
			var checkNextEntry uint64
			for i, tr := range readers {
				pos, found, err := tr.SeekEntry(lastEntry, false)
				if err != nil {
					return err
				}
				if found {
					pos++
				}
				nextReadPosition[i] = pos
				checkNextEntry += pos
				//fmt.Println(" reader", i, "pos", pos)
			}
			if checkNextEntry != nextEntry {
				//fmt.Println(" checkNextEntry", checkNextEntry)
				panic("xxx")
				return errors.New("next entry mismatch")
			}
		}
		for i, tr := range readers {
			if nextReadPosition[i] < tr.EntryCount {
				var err error
				nextReadEntries[i], err = tr.getEntries(common.NewRange[uint64](nextReadPosition[i], min(mergeEntryPrefetch, tr.EntryCount-nextReadPosition[i])))
				if err != nil {
					return err
				}
			}
		}
		for nextEntry < entryCount {
			if nextEntry%10000 == 0 && stopFn() {
				return nil
			}
			var (
				bestIndex int
				bestEntry *IndexEntry
			)
			for i, entries := range nextReadEntries {
				if len(entries) > 0 && (bestEntry == nil || entries[0].Compare(bestEntry) < 0) {
					bestIndex, bestEntry = i, &entries[0]
				}
			}
			if err := tw.addEntry(bestEntry); err != nil {
				return err
			}
			//ix.mergeStatCount++
			nextEntry++
			nextReadPosition[bestIndex]++
			if tr, pos := readers[bestIndex], nextReadPosition[bestIndex]; pos < tr.EntryCount {
				nextReadEntries[bestIndex] = nextReadEntries[bestIndex][1:]
				if len(nextReadEntries[bestIndex]) == 0 {
					var err error
					nextReadEntries[bestIndex], err = tr.getEntries(common.NewRange[uint64](pos, min(mergeEntryPrefetch, tr.EntryCount-pos)))
					if err != nil {
						return err
					}
				}
			} else {
				nextReadEntries[bestIndex] = nil
			}
			//fmt.Println("merge", id, "write", nextEntry, "read", nextReadPosition, "entry", *bestEntry)
		}
	}
	for {
		if stopFn() {
			return nil
		}
		done, err := tw.finalize()
		if err != nil {
			return err
		}
		if done {
			break
		}
	}
	if tw.getPhase() != wpFinalized {
		panic("invalid table write phase")
	}
	for _, tr := range readers {
		if tr.IsDeleted() {
			return ErrTableDeleted // ensure that merged table is not finalized if a source table has been reverted
		}
	}
	return ix.storage.finalizeTableWriter(id)
}
