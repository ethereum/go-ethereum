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
	"fmt"
	"math/rand"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

var testParams = &Params{
	tableLevels: []uint64{0x1, 0x10, 0x100, 0x1000},
}

type tableUpdateTester struct {
	params                           *Params
	tu                               *tableUpdater
	regTokenCh                       chan chan struct{}
	lock                             sync.Mutex
	headBlock, tailBlock, finalBlock uint64
	complete, partial                tableSet
	blockTableReqCh                  chan uint64
	expectedBlockTables              common.RangeSet[uint64]
}

func TestTableUpdater(t *testing.T) {
	threadCount := 4
	tt := &tableUpdateTester{
		params:          testParams,
		complete:        testParams.newTableSet(),
		partial:         testParams.newTableSet(),
		regTokenCh:      make(chan chan struct{}, threadCount+1),
		blockTableReqCh: make(chan uint64, 8),
		headBlock:       1000,
		finalBlock:      900,
	}
	go tt.tokenLoop()
	defer close(tt.regTokenCh)
	go tt.blockRequestLoop()
	defer close(tt.blockTableReqCh)
	tt.tu = newTableUpdater(testParams, threadCount, tt.getTables, tt.getChainRange, tt.createTable, tt.deleteTable, tt.mergeTable, tt.requestBlockTable)
	tt.tu.testFinishedHook = make(chan struct{})
	tt.tu.start()
	tt.tu.trigger()
	<-tt.tu.testFinishedHook
	fmt.Println("*** finished")
	exp := tt.params.rangeTarget(tt.complete, tt.headBlock, tt.tailBlock, tt.finalBlock)
	tt.lock.Lock()
	defer tt.lock.Unlock()
	if !tt.complete.equals(exp) {
		t.Fatalf("Incorrect final table set (expected %v, got %v)", exp, tt.complete)
	}
	if tt.partial.count() != 0 {
		t.Fatalf("Unexpected partial tables in final state: %v", tt.partial)
	}
}

func (tt *tableUpdateTester) tokenLoop() {
	var tokenCh []chan struct{}
	for {
		var (
			readIndex int
			readCh    chan struct{}
		)
		if len(tokenCh) > 0 {
			readIndex = rand.Intn(len(tokenCh))
			readCh = tokenCh[readIndex]
		}
		select {
		case ch, ok := <-tt.regTokenCh:
			if !ok {
				return
			}
			tokenCh = append(tokenCh, ch)
			fmt.Println("+++", len(tokenCh))
		case _, ok := <-readCh:
			if !ok {
				tokenCh[readIndex] = tokenCh[len(tokenCh)-1]
				tokenCh = tokenCh[:len(tokenCh)-1]
				fmt.Println("---", len(tokenCh))
			}
		}
	}
}

func (tt *tableUpdateTester) blockRequestLoop() {
	for number := range tt.blockTableReqCh {
		tokenCh := make(chan struct{}, 1)
		tt.regTokenCh <- tokenCh
		tokenCh <- struct{}{}
		close(tokenCh)
		tt.tu.deliveredBlockData(number)
	}
}

func (tt *tableUpdateTester) getTables() (tableSet, tableSet, bool) {
	tt.lock.Lock()
	defer tt.lock.Unlock()

	return tt.complete, tt.partial, false
}

func (tt *tableUpdateTester) getChainRange() (uint64, uint64, uint64) {
	tt.lock.Lock()
	defer tt.lock.Unlock()

	return tt.headBlock, tt.tailBlock, tt.finalBlock
}

func (tt *tableUpdateTester) createTable(blockNumber uint64) error {
	tt.lock.Lock()
	defer tt.lock.Unlock()

	if !tt.expectedBlockTables.Includes(blockNumber) {
		return errTableNotFound
	}
	t := common.SingleRangeSet[uint64](common.NewRange[uint64](blockNumber, 1))
	tt.expectedBlockTables = tt.expectedBlockTables.Difference(t)
	tt.complete[0] = tt.complete[0].Union(t)
	return nil
}

func (tt *tableUpdateTester) deleteTable(id tableID) error {
	tt.lock.Lock()
	defer tt.lock.Unlock()

	t := common.SingleRangeSet[uint64](common.NewRange[uint64](id.index, 1))
	switch {
	case tt.complete.includes(id):
		tt.complete[id.level] = tt.complete[id.level].Difference(t)
	case tt.partial.includes(id):
		tt.partial[id.level] = tt.partial[id.level].Difference(t)
	default:
		return errTableNotFound
	}
	fmt.Println("t4", tt.complete, tt.partial)
	return nil
}

func (tt *tableUpdateTester) mergeTable(id tableID, stop func() bool) error {
	tt.lock.Lock()
	sourceIndices := shiftRangeLevel(common.NewRange[uint64](id.index, 1), tt.params.tableLevels[id.level], tt.params.tableLevels[id.level-1], false)
	for index := range sourceIndices.Iter() {
		if !tt.complete[id.level-1].Includes(index) {
			return errTableNotFound
		}
	}
	t := common.SingleRangeSet[uint64](common.NewRange[uint64](id.index, 1))
	tt.partial[id.level] = tt.partial[id.level].Union(t)
	fmt.Println("t2", tt.complete, tt.partial)
	tt.lock.Unlock()
	tokenCh := make(chan struct{}, 1)
	defer close(tokenCh)
	tt.regTokenCh <- tokenCh
	for rand.Int63n(int64(tt.params.tableLevels[id.level])) != 0 {
		tokenCh <- struct{}{}
		if stop() {
			return nil
		}
	}
	tt.lock.Lock()
	tt.partial[id.level] = tt.partial[id.level].Difference(t)
	tt.complete[id.level] = tt.complete[id.level].Union(t)
	fmt.Println("t3", tt.complete, tt.partial)
	tt.lock.Unlock()
	return nil
}

func (tt *tableUpdateTester) requestBlockTable(blockNumber uint64) (common.RangeSet[uint64], bool) {
	tt.lock.Lock()
	defer tt.lock.Unlock()

	var sent bool
	select {
	case tt.blockTableReqCh <- blockNumber:
		sent = true
		tt.expectedBlockTables = tt.expectedBlockTables.Union(common.SingleRangeSet[uint64](common.NewRange[uint64](blockNumber, 1)))
	default:
	}
	return tt.expectedBlockTables, sent
}
