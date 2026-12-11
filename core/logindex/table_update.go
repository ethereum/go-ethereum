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
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/log"
)

type tableUpdater struct {
	threadCount       int
	params            *Params
	getTables         func() (tableSet, tableSet, bool)
	getChainRange     func() (uint64, uint64, uint64)
	createTable       func(number uint64) error
	deleteTable       func(id tableID) error
	mergeTable        func(id tableID, stop func() bool) error
	requestBlockTable func(blockNumber uint64) (common.RangeSet[uint64], bool)

	suspended           bool
	expectedBlockTables common.RangeSet[uint64]
	threads             []updaterThread
	stoppedTaskCh       chan stoppedTask
	triggerCh           chan struct{}

	lock              sync.Mutex
	receivedBlockData common.RangeSet[uint64]
	discardBlocks     uint32 //atomic

	shutdownCh chan struct{}
	shutdownWg sync.WaitGroup

	testFinishedHook chan struct{} // closed and removed when no further operations are needed
}

func newTableUpdater(
	params *Params,
	threadCount int,
	getTables func() (tableSet, tableSet, bool),
	getChainRange func() (uint64, uint64, uint64),
	createTable func(number uint64) error,
	deleteTable func(id tableID) error,
	mergeTable func(id tableID, stop func() bool) error,
	requestBlockTable func(blockNumber uint64) (common.RangeSet[uint64], bool),
) *tableUpdater {
	tu := &tableUpdater{
		threadCount:       threadCount,
		params:            params,
		getTables:         getTables,
		getChainRange:     getChainRange,
		createTable:       createTable,
		deleteTable:       deleteTable,
		mergeTable:        mergeTable,
		requestBlockTable: requestBlockTable,

		shutdownCh:    make(chan struct{}),
		stoppedTaskCh: make(chan stoppedTask, threadCount),
		triggerCh:     make(chan struct{}, 1),
		threads:       make([]updaterThread, threadCount),
	}
	for i := range tu.threads {
		tu.threads[i].startTaskCh = make(chan tableOperation, 1)
		tu.threads[i].suspendCh = make(chan bool, 1)
	}
	return tu
}

func (tu *tableUpdater) start() {
	tu.shutdownWg.Add(tu.threadCount + 1)
	for i := range tu.threads {
		go tu.threadLoop(i)
	}
	go tu.controlLoop()
}

func (tu *tableUpdater) stop() {
	close(tu.shutdownCh)
	tu.shutdownWg.Wait()
}

type updaterThread struct {
	currentOp, lastOp tableOperation
	startTaskCh       chan tableOperation
	suspendCh         chan bool
}

type stoppedTask struct {
	threadIndex int
	op          tableOperation
}

func (ut *updaterThread) canStartTask() bool {
	return ut.lastOp == (tableOperation{})
}

func (ut *updaterThread) runningTask(op tableOperation) bool {
	return ut.currentOp == op || ut.lastOp == op
}

func (ut *updaterThread) startTask(op tableOperation) {
	select {
	case removed := <-ut.startTaskCh:
		if removed != ut.currentOp {
			panic("unknown tableOperation removed")
		}
		ut.currentOp = tableOperation{}
	default:
	}
	ut.startTaskCh <- op
	ut.lastOp, ut.currentOp = ut.currentOp, op
}

func (ut *updaterThread) stoppedTask(op tableOperation) {
	switch op {
	case ut.lastOp:
		ut.lastOp = tableOperation{}
	case ut.currentOp:
		if ut.lastOp != (tableOperation{}) {
			panic("tableOperation stopped out of order")
		}
		ut.currentOp = tableOperation{}
	default:
		panic("unknown tableOperation stopped")
	}
}

func (ut *updaterThread) suspend(active bool) {
	select {
	case <-ut.suspendCh:
	default:
	}
	ut.suspendCh <- active
}

func (tu *tableUpdater) update() {
	completeSet, partialSet, initPhase := tu.getTables()
	if initPhase {
		panic("merge control loop started before tableStorage initialized")
	}
	headBlock, tailBlock, finalBlock := tu.getChainRange()
	var targetSet tableSet
	if headBlock == 0 {
		targetSet = tu.params.newTableSet()
	} else {
		targetSet = tu.params.rangeTarget(completeSet, headBlock, tailBlock, finalBlock)
	}
	tableCountTotal := completeSet.count() + partialSet.count()
	tableCountThreshold := tu.params.tableCountThreshold(tailBlock, headBlock)
	// determine priority of available operations
	tu.lock.Lock()
	rbd := tu.receivedBlockData
	tu.lock.Unlock()
	tableOps, requiredBlockTables := tu.params.nextTableOperations(completeSet, partialSet, targetSet, rbd, tu.threadCount)
	if tu.testFinishedHook != nil && len(tableOps) == 0 && requiredBlockTables.IsEmpty() {
		close(tu.testFinishedHook)
		tu.testFinishedHook = nil
	}
	//fmt.Println("updateTableOperations   complete", completeSet.count(), "partial", partialSet.count(), "target", targetSet.count())
	suspendRequests := tableCountTotal >= tableCountThreshold && len(tableOps) != 0
	if tableCountTotal > tableCountThreshold+maxExpectedBlocks && len(tableOps) != 0 {
		atomic.StoreUint32(&tu.discardBlocks, 1)
	} else {
		atomic.StoreUint32(&tu.discardBlocks, 0)
	}
	if !suspendRequests {
		// request more blocks for indexing
		request := requiredBlockTables.Difference(tu.expectedBlockTables)
		for !request.IsEmpty() {
			var sent bool
			tu.expectedBlockTables, sent = tu.requestBlockTable(request.Last())
			if !sent {
				break
			}
			//fmt.Println("requesting table block", request.Last())
			requested := common.SingleRangeSet[uint64](common.NewRange[uint64](request.Last(), 1))
			request = request.Difference(requested)
		}
	}
	// start table operations
	threadPriority := make([]int, tu.threadCount) // higher is better; 0 means cannot start new operation
	for i, ut := range tu.threads {
		if ut.canStartTask() {
			if ut.currentOp == (tableOperation{}) {
				threadPriority[i] = math.MaxInt // best case: thread is idle
				continue
			}
			threadPriority[i] = math.MaxInt - 1 // second best case: thread is running something that is not on the current priority list
		innerLoop:
			for j, op := range tableOps { // iterate in order of decreasing priority
				if op == ut.currentOp {
					threadPriority[i] = j // stop lowest priority task if necessary
					break innerLoop
				}
			}
		}
	}
	for _, op := range tableOps { // iterate in order of decreasing priority
		var bestThread, bestPri int
	innerLoop2:
		for i, ut := range tu.threads {
			if ut.runningTask(op) {
				bestPri = 0 // already running, do not start anywhere
				break innerLoop2
			}
			if pri := threadPriority[i]; pri > bestPri {
				bestThread, bestPri = i, pri
			}
		}
		if bestPri > 0 {
			tu.threads[bestThread].startTask(op)
			threadPriority[bestThread] = 0
		}
	}
}

func (tu *tableUpdater) trigger() {
	select {
	case tu.triggerCh <- struct{}{}:
	default:
	}
}

func (tu *tableUpdater) suspend(suspend bool) {
	if suspend == tu.suspended {
		return
	}
	tu.suspended = suspend
	for _, ut := range tu.threads {
		ut.suspend(suspend)
	}
}

func (tu *tableUpdater) controlLoop() {
	defer tu.shutdownWg.Done()

	for {
		select {
		case st := <-tu.stoppedTaskCh:
			tu.threads[st.threadIndex].stoppedTask(st.op)
		case <-tu.triggerCh:
		case <-tu.shutdownCh:
			return
		}
		tu.update()
	}
}

func (tu *tableUpdater) threadLoop(threadIndex int) {
	defer tu.shutdownWg.Done()

	ut := &tu.threads[threadIndex]
	var startOp tableOperation
	for {
		for startOp == (tableOperation{}) {
			select {
			case startOp = <-ut.startTaskCh:
			case suspend := <-ut.suspendCh:
				if suspend {
				suspendLoop:
					for {
						select {
						case suspend := <-ut.suspendCh:
							if !suspend {
								break suspendLoop
							}
						case <-tu.shutdownCh:
							return
						}
					}
				}
			case <-tu.shutdownCh:
				return
			}
		}
		currentOp := startOp
		startOp = tableOperation{}
		switch currentOp.operation {
		case opDelete:
			if err := tu.deleteTable(currentOp.id); err != nil {
				r := tu.params.blockRange(currentOp.id)
				log.Error("Failed to delete index table", "start", r.First(), "count", r.Count(), "error", err)
			}
		case opCreate:
			if currentOp.id.level != 0 {
				panic("can only create single block table on level 0")
			}
			if err := tu.createTable(currentOp.id.index); err != nil {
				tu.deleteTable(currentOp.id)
				if err != ErrTableDeleted && err != errTableNotFound { // might be caused by revert
					log.Error("Failed to add block data to log index", "number", currentOp.id.index, "error", err)
				}
			}
			tu.lock.Lock()
			tu.receivedBlockData = tu.receivedBlockData.Difference(common.SingleRangeSet[uint64](common.NewRange[uint64](currentOp.id.index, 1)))
			tu.lock.Unlock()
		case opMerge:
			err := tu.mergeTable(currentOp.id, func() bool {
				for {
					select {
					case startOp = <-ut.startTaskCh:
						return true
					case suspend := <-ut.suspendCh:
						if suspend {
						suspendLoop2:
							for {
								select {
								case suspend := <-ut.suspendCh:
									if !suspend {
										break suspendLoop2
									}
								case <-tu.shutdownCh:
									return true
								}
							}
						}
					case <-tu.shutdownCh:
						return true
					default:
						return false
					}
				}
			})
			if err != nil {
				tu.deleteTable(currentOp.id)
				r := tu.params.blockRange(currentOp.id)
				if err != ErrTableDeleted && err != errTableNotFound { // might be caused by revert
					log.Error("Failed to merge index table", "start", r.First(), "count", r.Count(), "error", err)
				}
			}
		}
		tu.stoppedTaskCh <- stoppedTask{threadIndex: threadIndex, op: currentOp}
	}
}

func (tu *tableUpdater) deliveredBlockData(blockNumber uint64) {
	tu.lock.Lock()
	tu.receivedBlockData = tu.receivedBlockData.Union(common.SingleRangeSet[uint64](common.NewRange[uint64](blockNumber, 1)))
	tu.lock.Unlock()
	tu.trigger()
}

func (tu *tableUpdater) discardDeliveredBlocks() bool {
	return atomic.LoadUint32(&tu.discardBlocks) != 0
}

type tableSet []common.RangeSet[uint64]

type tableID struct {
	level int
	index uint64
}

func (p *Params) newTableSet() tableSet {
	return make(tableSet, len(p.tableLevels))
}

func (ts tableSet) add(id tableID) {
	ts[id.level] = ts[id.level].Union(common.SingleRangeSet[uint64](common.NewRange[uint64](id.index, 1)))
}

func (ts tableSet) remove(id tableID) {
	ts[id.level] = ts[id.level].Difference(common.SingleRangeSet[uint64](common.NewRange[uint64](id.index, 1)))
}

func (ts tableSet) includes(id tableID) bool {
	return ts[id.level].Includes(id.index)
}

func (ts tableSet) isEmpty() bool {
	for _, rs := range ts {
		if !rs.IsEmpty() {
			return false
		}
	}
	return true
}

func (ts tableSet) count() uint64 {
	var count uint64
	for _, rs := range ts {
		count += rs.Count()
	}
	return count
}

func (ts tableSet) equals(ts2 tableSet) bool {
	if len(ts) != len(ts2) {
		return false
	}
	for i, row := range ts {
		if !slices.Equal(row, ts2[i]) {
			return false
		}
	}
	return true
}

func (p *Params) blockRange(id tableID) common.Range[uint64] {
	return common.NewRange[uint64](p.tableLevels[id.level]*id.index, p.tableLevels[id.level])
}

func (p *Params) rangeID(r common.Range[uint64]) (tableID, bool) {
	for i, tl := range p.tableLevels {
		if tl == r.Count() {
			if r.First()%tl != 0 {
				return tableID{}, false
			}
			return tableID{level: i, index: r.First() / tl}, true
		}
	}
	return tableID{}, false
}

func (p *Params) init() {
	if p.tableLevels[0] != 1 {
		panic("invalid table level 0 size")
	}
	p.baseTableThreshold = 0
	for i := range len(p.tableLevels) - 1 {
		if p.tableLevels[i+1]%p.tableLevels[i] != 0 {
			panic("invalid table level size ratio")
		}
		step := p.tableLevels[i+1] / p.tableLevels[i]
		p.baseTableThreshold += step * 3
	}
}

func (p *Params) tableCountThreshold(tail, head uint64) uint64 {
	if tail > head {
		tail = head
	}
	topLevelSize := p.tableLevels[len(p.tableLevels)-1]
	return p.baseTableThreshold + head/topLevelSize + 1 - tail/topLevelSize
}

const (
	opNone = iota
	opMerge
	opCreate
	opDelete
)

type tableOperation struct {
	operation int
	id        tableID
}

func (p *Params) compareOps(a, b tableOperation, lowLevelFirst bool) int {
	switch {
	case a.operation > b.operation:
		return 1
	case a.operation < b.operation:
		return -1
	}
	if lowLevelFirst {
		switch {
		case a.id.level < b.id.level:
			return 1
		case a.id.level > b.id.level:
			return -1
		}
	}
	aa := p.blockRange(a.id).First()
	bb := p.blockRange(b.id).First()
	switch {
	case aa > bb:
		return 1
	case aa < bb:
		return -1
	}
	if !lowLevelFirst {
		switch {
		case a.id.level < b.id.level:
			return 1
		case a.id.level > b.id.level:
			return -1
		}
	}
	return 0
}

func (p *Params) addToOps(ops *[]tableOperation, newOp tableOperation, maxThreads int, lowLevelFirst bool) bool {
	pos := len(*ops)
loop:
	for i, op := range *ops {
		switch p.compareOps(newOp, op, lowLevelFirst) {
		case 0:
			return true
		case 1:
			pos = i
			break loop
		}
	}
	if pos >= maxThreads {
		return false
	}
	if len(*ops) < maxThreads {
		*ops = append(*ops, tableOperation{})
	}
	copy((*ops)[pos+1:len(*ops)], (*ops)[pos:len(*ops)-1])
	(*ops)[pos] = newOp
	return true
}

func (p *Params) nextTableOperations(complete, partial, target tableSet, receivedBlockData common.RangeSet[uint64], threadCount int) ([]tableOperation, common.RangeSet[uint64]) {
	var (
		bestLowLevelOps, bestOps []tableOperation
		required                 common.RangeSet[uint64]
	)
	for i := len(p.tableLevels) - 1; i >= 0; i-- {
		required = required.Union(target[i])
		//fmt.Println("level", i, "complete", complete[i], "partial", partial[i], "target", target[i], "required", required)
		if remove := complete[i].Union(partial[i]).Difference(required); !remove.IsEmpty() {
			//fmt.Println(" remove", remove)
			// Note that we deliberately only add one delete operation candidate
			// per level in order to avoid delete operations always interrupting
			// all merge operations
			op := tableOperation{
				operation: opDelete,
				id: tableID{
					level: i,
					index: remove.Last(),
				},
			}
			p.addToOps(&bestLowLevelOps, op, threadCount/2, true)
			p.addToOps(&bestOps, op, threadCount, false)
		}
		required = required.Difference(complete[i])
		if i > 0 {
			merge := required.Intersection(shiftRangeSetLevel(complete[i-1], p.tableLevels[i-1], p.tableLevels[i], false))
			for !merge.IsEmpty() {
				//fmt.Println(" merge", merge)
				op := tableOperation{
					operation: opMerge,
					id: tableID{
						level: i,
						index: merge.Last(),
					},
				}
				add1 := p.addToOps(&bestLowLevelOps, op, threadCount/2, true)
				add2 := p.addToOps(&bestOps, op, threadCount, false)
				if !add1 && !add2 {
					break
				}
				merge = merge.Difference(common.SingleRangeSet[uint64](common.NewRange[uint64](merge.Last(), 1)))
			}
			required = shiftRangeSetLevel(required /*.Difference(merge)*/, p.tableLevels[i], p.tableLevels[i-1], false)
		}
	}
	for blockNumber := range receivedBlockData.IterReverse() {
		op := tableOperation{
			operation: opCreate,
			id: tableID{
				level: 0,
				index: blockNumber,
			},
		}
		add1 := p.addToOps(&bestLowLevelOps, op, threadCount/2, true)
		add2 := p.addToOps(&bestOps, op, threadCount, false)
		if !add1 && !add2 {
			break
		}
	}
	//fmt.Println("nextTableOperations  best", bestOps, "bestLL", bestLowLevelOps, "required blocks", required)
	ops := bestLowLevelOps
	for _, op := range bestOps {
		if !p.addToOps(&ops, op, threadCount, true) {
			break
		}
	}
	//fmt.Println(" final", ops)
	return ops, required
}

// TODO partial helyett vmi jobb nev
func shiftRangeSetLevel(rs common.RangeSet[uint64], from, to uint64, includePartial bool) (result common.RangeSet[uint64]) {
	for _, r := range rs {
		rr := shiftRangeLevel(r, from, to, includePartial)
		if !rr.IsEmpty() {
			result = result.Union(common.SingleRangeSet[uint64](rr))
		}
	}
	return result
}

func shiftRangeLevel(r common.Range[uint64], from, to uint64, includePartial bool) common.Range[uint64] {
	first := r.First() * from
	if !includePartial {
		first += to - 1
	}
	first /= to
	afterLast := r.AfterLast() * from
	if includePartial {
		afterLast += to - 1
	}
	afterLast /= to
	if afterLast <= first {
		return common.Range[uint64]{}
	}
	return common.NewRange[uint64](first, afterLast-first)
}

func (p *Params) rangeTarget(avail tableSet, headBlock, tailBlock, finalBlock uint64) tableSet {
	target := p.newTableSet()
	var coveredRange common.RangeSet[uint64]
	for i := len(p.tableLevels) - 1; i >= 0; i-- {
		mergeAfter := p.tableLevels[i] / 4
		rangeEnd := max(tailBlock, finalBlock+1, max(headBlock+1, mergeAfter)-mergeAfter)
		blockRange := common.SingleRangeSet(common.NewRange[uint64](tailBlock, rangeEnd-tailBlock)).Difference(coveredRange)
		fullTables := shiftRangeSetLevel(blockRange, p.tableLevels[0], p.tableLevels[i], false)
		partialTables := shiftRangeSetLevel(blockRange, p.tableLevels[0], p.tableLevels[i], true)
		target[i] = fullTables.Union(partialTables.Intersection(avail[i]))
		coveredRange = coveredRange.Union(shiftRangeSetLevel(target[i], p.tableLevels[i], p.tableLevels[0], false))
	}
	return target
}
