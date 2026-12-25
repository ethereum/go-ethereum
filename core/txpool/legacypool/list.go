// Copyright 2016 The go-ethereum Authors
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

package legacypool

import (
	"container/heap"
	"math"
	"math/big"
	"math/bits"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
)

// nonceHeap is a heap.Interface implementation over 64bit unsigned integers for
// retrieving sorted transactions from the possibly gapped future queue.
type nonceHeap []uint64

func (h nonceHeap) Len() int           { return len(h) }
func (h nonceHeap) Less(i, j int) bool { return h[i] < h[j] }
func (h nonceHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }

func (h *nonceHeap) Push(x interface{}) {
	*h = append(*h, x.(uint64))
}

func (h *nonceHeap) Pop() interface{} {
	old := *h
	n := len(old)
	x := old[n-1]
	old[n-1] = 0
	*h = old[0 : n-1]
	return x
}

// SortedMap is a nonce->transaction hash map with a heap based index to allow
// iterating over the contents in a nonce-incrementing way.
type SortedMap struct {
	items   map[uint64]*types.Transaction // Hash map storing the transaction data
	index   *nonceHeap                    // Heap of nonces of all the stored transactions (non-strict mode)
	cache   types.Transactions            // Cache of the transactions already sorted
	lazy    *lazyList                     // Cache of the sorted transactions as Pending serves them
	cacheMu sync.Mutex                    // Mutex covering the caches
}

// NewSortedMap creates a new nonce-sorted transaction map.
func NewSortedMap() *SortedMap {
	return &SortedMap{
		items: make(map[uint64]*types.Transaction),
		index: new(nonceHeap),
	}
}

// Get retrieves the current transactions associated with the given nonce.
func (m *SortedMap) Get(nonce uint64) *types.Transaction {
	return m.items[nonce]
}

// Put inserts a new transaction into the map, also updating the map's nonce
// index. If a transaction already exists with the same nonce, it's overwritten.
func (m *SortedMap) Put(tx *types.Transaction) {
	nonce := tx.Nonce()
	if m.items[nonce] == nil {
		heap.Push(m.index, nonce)
	}
	m.cacheMu.Lock()
	m.items[nonce], m.cache, m.lazy = tx, nil, nil
	m.cacheMu.Unlock()
}

// Forward removes all transactions from the map with a nonce lower than the
// provided threshold. Every removed transaction is returned for any post-removal
// maintenance.
func (m *SortedMap) Forward(threshold uint64) types.Transactions {
	var removed types.Transactions

	// Pop off heap items until the threshold is reached
	for m.index.Len() > 0 && (*m.index)[0] < threshold {
		nonce := heap.Pop(m.index).(uint64)
		removed = append(removed, m.items[nonce])
		delete(m.items, nonce)
	}
	// If we had a cached order, shift the front
	if len(removed) > 0 {
		m.cacheMu.Lock()
		if m.cache != nil {
			m.cache = m.cache[len(removed):]
		}
		if m.lazy != nil {
			m.lazy = m.lazy.slice(len(removed), len(m.lazy.txs))
		}
		m.cacheMu.Unlock()
	}
	return removed
}

// Filter iterates over the list of transactions and removes all of them for which
// the specified function evaluates to true.
// Filter, as opposed to 'filter', re-initialises the heap after the operation is done.
// If you want to do several consecutive filterings, it's therefore better to first
// do a .filter(func1) followed by .Filter(func2) or reheap()
func (m *SortedMap) Filter(filter func(*types.Transaction) bool) types.Transactions {
	removed := m.filter(filter)
	// If transactions were removed, the heap and cache are ruined
	if len(removed) > 0 {
		m.reheap()
	}
	return removed
}

func (m *SortedMap) reheap() {
	*m.index = make([]uint64, 0, len(m.items))
	for nonce := range m.items {
		*m.index = append(*m.index, nonce)
	}
	heap.Init(m.index)
	m.cacheMu.Lock()
	m.cache, m.lazy = nil, nil
	m.cacheMu.Unlock()
}

// filter is identical to Filter, but **does not** regenerate the heap. This method
// should only be used if followed immediately by a call to Filter or reheap()
func (m *SortedMap) filter(filter func(*types.Transaction) bool) types.Transactions {
	var removed types.Transactions

	// Collect all the transactions to filter out
	for nonce, tx := range m.items {
		if filter(tx) {
			removed = append(removed, tx)
			delete(m.items, nonce)
		}
	}
	if len(removed) > 0 {
		m.cacheMu.Lock()
		m.cache, m.lazy = nil, nil
		m.cacheMu.Unlock()
	}
	return removed
}

// Cap places a hard limit on the number of items, returning all transactions
// exceeding that limit.
func (m *SortedMap) Cap(threshold int) types.Transactions {
	// Short circuit if the number of items is under the limit
	if len(m.items) <= threshold {
		return nil
	}
	// Otherwise gather and drop the highest nonce'd transactions
	var drops types.Transactions
	slices.Sort(*m.index)
	for size := len(m.items); size > threshold; size-- {
		drops = append(drops, m.items[(*m.index)[size-1]])
		delete(m.items, (*m.index)[size-1])
	}
	*m.index = (*m.index)[:threshold]
	// The sorted m.index slice is still a valid heap, so there is no need to
	// reheap after deleting tail items.

	// If we had a cache, shift the back
	m.cacheMu.Lock()
	if m.cache != nil {
		m.cache = m.cache[:len(m.cache)-len(drops)]
	}
	if m.lazy != nil {
		m.lazy = m.lazy.slice(0, len(m.lazy.txs)-len(drops))
	}
	m.cacheMu.Unlock()
	return drops
}

// Remove deletes a transaction from the maintained map, returning whether the
// transaction was found.
func (m *SortedMap) Remove(nonce uint64) bool {
	// Short circuit if no transaction is present
	_, ok := m.items[nonce]
	if !ok {
		return false
	}
	// Otherwise delete the transaction and fix the heap index
	for i := 0; i < m.index.Len(); i++ {
		if (*m.index)[i] == nonce {
			heap.Remove(m.index, i)
			break
		}
	}
	delete(m.items, nonce)
	m.cacheMu.Lock()
	m.cache, m.lazy = nil, nil
	m.cacheMu.Unlock()

	return true
}

// Ready retrieves a sequentially increasing list of transactions starting at the
// provided nonce that is ready for processing. The returned transactions will be
// removed from the list.
//
// Note, all transactions with nonces lower than start will also be returned to
// prevent getting into an invalid state. This is not something that should ever
// happen but better to be self correcting than failing!
func (m *SortedMap) Ready(start uint64) types.Transactions {
	// Short circuit if no transactions are available
	if m.index.Len() == 0 || (*m.index)[0] > start {
		return nil
	}
	// Otherwise start accumulating incremental transactions
	var ready types.Transactions
	for next := (*m.index)[0]; m.index.Len() > 0 && (*m.index)[0] == next; next++ {
		ready = append(ready, m.items[next])
		delete(m.items, next)
		heap.Pop(m.index)
	}
	m.cacheMu.Lock()
	m.cache, m.lazy = nil, nil
	m.cacheMu.Unlock()

	return ready
}

// Len returns the length of the transaction map.
func (m *SortedMap) Len() int {
	return len(m.items)
}

func (m *SortedMap) flatten() types.Transactions {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	return m.flattenLocked()
}

// flattenLocked is flatten with cacheMu held.
func (m *SortedMap) flattenLocked() types.Transactions {
	// If the sorting was not cached yet, create and cache it
	if m.cache == nil {
		m.cache = make(types.Transactions, 0, len(m.items))
		for _, tx := range m.items {
			m.cache = append(m.cache, tx)
		}
		sort.Sort(types.TxByNonce(m.cache))
	}
	return m.cache
}

// Flatten creates a nonce-sorted slice of transactions based on the loosely
// sorted internal representation. The result of the sorting is cached in case
// it's requested again before any modifications are made to the contents.
func (m *SortedMap) Flatten() types.Transactions {
	cache := m.flatten()
	// Copy the cache to prevent accidental modification
	txs := make(types.Transactions, len(cache))
	copy(txs, cache)
	return txs
}

// lazyPending returns the leading transactions that pass filter. It caches the
// lazy list only when the filter passes all of it: a sender can change its
// rejected transactions for free, so a list the filter rejects or cuts short
// gets lazy transactions only up to those returned, again on every read.
func (m *SortedMap) lazyPending(pool txpool.LazyResolver, filter txpool.PendingFilter) []*txpool.LazyTransaction {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	if m.lazy != nil {
		n := m.lazy.pending(filter)
		return m.lazy.txs[:n:n]
	}
	txs := m.flattenLocked()
	n := 0
	for n < len(txs) {
		if f := feesOf(txs[n]); !f.passes(filter) {
			break
		}
		n++
	}
	switch {
	case n == 0:
		return nil
	case n < len(txs):
		return newLazyList(pool, txs[:n]).txs
	}
	m.lazy = newLazyList(pool, txs)
	return m.lazy.txs
}

// lazies returns the nonce-sorted transactions as Pending serves them,
// resolvable through pool. The result is cached until the contents change, and
// shared: callers must not modify it.
func (m *SortedMap) lazies(pool txpool.LazyResolver) *lazyList {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	if m.lazy == nil {
		m.lazy = newLazyList(pool, m.flattenLocked())
	}
	return m.lazy
}

// LastElement returns the last element of a flattened list, thus, the
// transaction with the highest nonce
func (m *SortedMap) LastElement() *types.Transaction {
	cache := m.flatten()
	return cache[len(cache)-1]
}

// list is a "list" of transactions belonging to an account, sorted by account
// nonce. The same type can be used both for storing contiguous transactions for
// the executable/pending queue; and for storing gapped transactions for the non-
// executable/future queue, with minor behavioral changes.
type list struct {
	strict bool       // Whether nonces are strictly continuous or not
	txs    *SortedMap // Heap indexed sorted hash map of the transactions

	costcap   *uint256.Int // Price of the highest costing transaction (reset only if exceeds balance)
	gascap    uint64       // Gas limit of the highest spending transaction (reset only if exceeds block limit)
	totalcost *uint256.Int // Total cost of all transactions in the list

	size *pendingSize   // Counter of the pool's pending transactions (pending lists only)
	addr common.Address // Account of the list, for size
}

// newPendingList creates the pending list of addr, which reports the changes
// of its length to size.
func newPendingList(addr common.Address, size *pendingSize) *list {
	l := newList(true)
	l.addr, l.size = addr, size
	return l
}

// resized reports the list's change of length to its counter; queued lists
// have none.
func (l *list) resized(before int) {
	if l.size != nil {
		l.size.update(l.addr, before, l.Len())
	}
}

// pendingSize counts the pool's pending transactions, as the pending lists
// report their changes, and keeps the accounts that have more than slots of
// them: truncatePending reads these instead of visiting every account. Like
// the lists, it is guarded by the pool's mu. slots is the pool's AccountSlots,
// which doesn't change once the pool is created.
type pendingSize struct {
	slots uint64                      // Pending transactions an account can have without being heavy
	total int                         // All pending transactions
	heavy map[common.Address]struct{} // Accounts with more than slots pending transactions
}

func newPendingSize(slots uint64) *pendingSize {
	return &pendingSize{slots: slots, heavy: make(map[common.Address]struct{})}
}

// update records that the pending list of addr went from before to after
// transactions.
func (s *pendingSize) update(addr common.Address, before, after int) {
	s.total += after - before
	switch {
	case uint64(after) > s.slots:
		s.heavy[addr] = struct{}{}
	case uint64(before) > s.slots:
		delete(s.heavy, addr)
	}
}

// newList creates a new transaction list for maintaining nonce-indexable fast,
// gapped, sortable transaction lists.
func newList(strict bool) *list {
	return &list{
		strict:    strict,
		txs:       NewSortedMap(),
		costcap:   new(uint256.Int),
		totalcost: new(uint256.Int),
	}
}

// Contains returns whether the  list contains a transaction
// with the provided nonce.
func (l *list) Contains(nonce uint64) bool {
	return l.txs.Get(nonce) != nil
}

// Add tries to insert a new transaction into the list, returning whether the
// transaction was accepted, and if yes, any previous transaction it replaced.
//
// If the new transaction is accepted into the list, the lists' cost and gas
// thresholds are also potentially updated.
func (l *list) Add(tx *types.Transaction, priceBump uint64) (bool, *types.Transaction) {
	defer l.resized(l.Len())
	// If there's an older better transaction, abort
	old := l.txs.Get(tx.Nonce())
	if old != nil {
		if old.GasFeeCapCmp(tx) >= 0 || old.GasTipCapCmp(tx) >= 0 {
			return false, nil
		}
		// thresholdFeeCap = oldFC  * (100 + priceBump) / 100
		a := big.NewInt(100 + int64(priceBump))
		aFeeCap := new(big.Int).Mul(a, old.GasFeeCap())
		aTip := a.Mul(a, old.GasTipCap())

		// thresholdTip    = oldTip * (100 + priceBump) / 100
		b := big.NewInt(100)
		thresholdFeeCap := aFeeCap.Div(aFeeCap, b)
		thresholdTip := aTip.Div(aTip, b)

		// We have to ensure that both the new fee cap and tip are higher than the
		// old ones as well as checking the percentage threshold to ensure that
		// this is accurate for low (Wei-level) gas price replacements.
		if tx.GasFeeCapIntCmp(thresholdFeeCap) < 0 || tx.GasTipCapIntCmp(thresholdTip) < 0 {
			return false, nil
		}
	}
	// Add new tx cost to totalcost
	cost, overflow := uint256.FromBig(tx.Cost())
	if overflow {
		return false, nil
	}
	total, overflow := new(uint256.Int).AddOverflow(l.totalcost, cost)
	if overflow {
		return false, nil
	}
	l.totalcost = total

	// Old is being replaced, subtract old cost
	if old != nil {
		l.subTotalCost([]*types.Transaction{old})
	}

	// Otherwise overwrite the old transaction with the current one
	l.txs.Put(tx)
	if l.costcap.Cmp(cost) < 0 {
		l.costcap = cost
	}
	if gas := tx.Gas(); l.gascap < gas {
		l.gascap = gas
	}
	return true, old
}

// Forward removes all transactions from the list with a nonce lower than the
// provided threshold. Every removed transaction is returned for any post-removal
// maintenance.
func (l *list) Forward(threshold uint64) types.Transactions {
	defer l.resized(l.Len())
	txs := l.txs.Forward(threshold)
	l.subTotalCost(txs)
	return txs
}

// Filter removes all transactions from the list with a cost or gas limit higher
// than the provided thresholds. Every removed transaction is returned for any
// post-removal maintenance. Strict-mode invalidated transactions are also
// returned.
//
// This method uses the cached costcap and gascap to quickly decide if there's even
// a point in calculating all the costs or if the balance covers all. If the threshold
// is lower than the costgas cap, the caps will be reset to a new high after removing
// the newly invalidated transactions.
func (l *list) Filter(costLimit *uint256.Int, gasLimit uint64) (types.Transactions, types.Transactions) {
	defer l.resized(l.Len())
	// If all transactions are below the threshold, short circuit
	if l.costcap.Cmp(costLimit) <= 0 && l.gascap <= gasLimit {
		return nil, nil
	}
	l.costcap = new(uint256.Int).Set(costLimit) // Lower the caps to the thresholds
	l.gascap = gasLimit

	// Filter out all the transactions above the account's funds
	removed := l.txs.Filter(func(tx *types.Transaction) bool {
		return tx.Gas() > gasLimit || tx.Cost().Cmp(costLimit.ToBig()) > 0
	})

	if len(removed) == 0 {
		return nil, nil
	}
	var invalids types.Transactions
	// If the list was strict, filter anything above the lowest nonce
	if l.strict {
		lowest := uint64(math.MaxUint64)
		for _, tx := range removed {
			if nonce := tx.Nonce(); lowest > nonce {
				lowest = nonce
			}
		}
		invalids = l.txs.filter(func(tx *types.Transaction) bool { return tx.Nonce() > lowest })
	}
	// Reset total cost
	l.subTotalCost(removed)
	l.subTotalCost(invalids)
	l.txs.reheap()
	return removed, invalids
}

// Cap places a hard limit on the number of items, returning all transactions
// exceeding that limit.
func (l *list) Cap(threshold int) types.Transactions {
	defer l.resized(l.Len())
	txs := l.txs.Cap(threshold)
	l.subTotalCost(txs)
	return txs
}

// Remove deletes a transaction from the maintained list, returning whether the
// transaction was found, and also returning any transaction invalidated due to
// the deletion (strict mode only).
func (l *list) Remove(tx *types.Transaction) (bool, types.Transactions) {
	defer l.resized(l.Len())
	// Remove the transaction from the set
	nonce := tx.Nonce()
	if removed := l.txs.Remove(nonce); !removed {
		return false, nil
	}
	l.subTotalCost([]*types.Transaction{tx})
	// In strict mode, filter out non-executable transactions
	if l.strict {
		txs := l.txs.Filter(func(tx *types.Transaction) bool { return tx.Nonce() > nonce })
		l.subTotalCost(txs)
		return true, txs
	}
	return true, nil
}

// Ready retrieves a sequentially increasing list of transactions starting at the
// provided nonce that is ready for processing. The returned transactions will be
// removed from the list.
//
// Note, all transactions with nonces lower than start will also be returned to
// prevent getting into an invalid state. This is not something that should ever
// happen but better to be self correcting than failing!
func (l *list) Ready(start uint64) types.Transactions {
	defer l.resized(l.Len())
	txs := l.txs.Ready(start)
	l.subTotalCost(txs)
	return txs
}

// Len returns the length of the transaction list.
func (l *list) Len() int {
	return l.txs.Len()
}

// Empty returns whether the list of transactions is empty or not.
func (l *list) Empty() bool {
	return l.Len() == 0
}

// Flatten creates a nonce-sorted slice of transactions based on the loosely
// sorted internal representation. The result of the sorting is cached in case
// it's requested again before any modifications are made to the contents.
func (l *list) Flatten() types.Transactions {
	return l.txs.Flatten()
}

// LastElement returns the last element of a flattened list, thus, the
// transaction with the highest nonce
func (l *list) LastElement() *types.Transaction {
	return l.txs.LastElement()
}

// subTotalCost subtracts the cost of the given transactions from the
// total cost of all transactions.
func (l *list) subTotalCost(txs []*types.Transaction) {
	for _, tx := range txs {
		_, underflow := l.totalcost.SubOverflow(l.totalcost, uint256.MustFromBig(tx.Cost()))
		if underflow {
			panic("totalcost underflow")
		}
	}
}

// pricedList is a price-sorted index of the pool's transactions, to evict the
// cheapest when the pool fills up.
//
// It keeps two sets: the urgent set, ordered by effective tip at the next
// block's base fee, and the floating set, ordered by fee cap. New transactions
// join the urgent set. Each new head restores the floating set to the cheapest
// fifth of the transactions by the urgent order, and Discard moves the urgent
// set's cheapest over to keep it at most four times the floating set, before
// it evicts the floating set's cheapest. In some cases (during a congestion,
// when blocks are full) the urgent set can provide better candidates for
// inclusion while in other cases (at the top of the baseFee peak) the floating
// set is better.
//
// A transaction's effective tip at base fee b, min(tipCap, feeCap-b), is its
// tip cap while b is below its kink, feeCap-tipCap, and falls one for one from
// there. Two transactions both below their kinks are thus ordered by tip cap at
// any base fee, and two at or above them by fee cap. Each set is kept as two
// heaps, one per group, with keys that don't depend on the base fee, and its
// cheapest is the cheaper of the two heads. A new base fee moves only the
// transactions whose kinks it crossed to their other group, then restores the
// cheapest fifth by moving only the transactions on the wrong side of it.
//
// Transactions leave the list as they leave the pool (lookup.Remove). Admission
// compares prices only. For eviction, of two transactions of the same price the
// one with the higher nonce is the cheaper, and of two with the same nonce too,
// the one with the lower hash.
//
// Callers must hold the pool's lock.
type pricedList struct {
	all     *lookup                      // Pointer to the map of all transactions
	baseFee *uint256.Int                 // Base fee of the urgent order, nil until set: the fee cap's order
	entries map[common.Hash]*pricedEntry // The listed transactions with their caps

	heaps  [2][2]*entryHeap // By set (urgent, floating) and group (tip-bound, fee-bound)
	kinks  [2]*entryHeap    // By group: tip-bound by kink ascending, fee-bound descending
	evict  *entryHeap       // The floating set by fee cap, for Discard
	counts [2]int           // Transactions per set
}

const (
	// urgentRatio : floatingRatio is the capacity ratio of the two queues
	urgentRatio   = 4
	floatingRatio = 1
)

const (
	urgentSet   = 0
	floatingSet = 1

	tipBound = 0 // the base fee is below the kink: the effective tip is the tip cap
	feeBound = 1 // at or above it: the fee cap less the base fee

	posPrice = 0 // position in the heap of the entry's set and group
	posKink  = 1 // in the heap of its group by kink
	posEvict = 2 // in the floating set's heap by fee cap
)

// pricedEntry is a listed transaction with its caps.
type pricedEntry struct {
	tx             *types.Transaction
	fee, tip, kink uint256.Int // the caps, and the fee cap less the tip cap (zero if below)
	nonce          uint64
	set, group     uint8
	listed         bool   // false while Discard holds it out
	pos            [3]int // positions in the heaps, -1 if not in one
}

func newPricedEntry(tx *types.Transaction) *pricedEntry {
	e := &pricedEntry{tx: tx, nonce: tx.Nonce(), pos: [3]int{-1, -1, -1}}
	// The pool doesn't admit caps beyond 256 bits; such a cap counts as the largest.
	var overflow bool
	if e.fee, overflow = tx.GasFeeCapUint256(); overflow {
		e.fee.SetAllOne()
	}
	if e.tip, overflow = tx.GasTipCapUint256(); overflow {
		e.tip.SetAllOne()
	}
	if e.fee.Gt(&e.tip) {
		e.kink.Sub(&e.fee, &e.tip)
	}
	return e
}

// newPricedList creates an empty price list over the pool's lookup, which
// reports every removal to it.
func newPricedList(all *lookup) *pricedList {
	l := &pricedList{all: all}
	l.reset()
	all.onRemove = l.remove
	return l
}

// reset empties the list.
func (l *pricedList) reset() {
	l.entries = make(map[common.Hash]*pricedEntry)
	for set := range l.heaps {
		for group := range l.heaps[set] {
			less := l.less
			if set == floatingSet {
				less = func(a, b *pricedEntry) bool { return l.less(b, a) } // dearest first
			}
			l.heaps[set][group] = &entryHeap{slot: posPrice, less: less}
		}
	}
	l.kinks[tipBound] = &entryHeap{slot: posKink, less: func(a, b *pricedEntry) bool { return a.kink.Lt(&b.kink) }}
	l.kinks[feeBound] = &entryHeap{slot: posKink, less: func(a, b *pricedEntry) bool { return a.kink.Gt(&b.kink) }}
	l.evict = &entryHeap{slot: posEvict, less: lessByFee}
	l.counts = [2]int{}
}

// groupOf returns the group of e at the current base fee. Without a base fee
// every transaction is ordered by fee cap, as the fee-bound group is.
func (l *pricedList) groupOf(e *pricedEntry) uint8 {
	if l.baseFee != nil && l.baseFee.Lt(&e.kink) {
		return tipBound
	}
	return feeBound
}

// cmp orders two entries in their groups by effective tip at the current base
// fee, signed, then by fee cap, then by tip cap.
func (l *pricedList) cmp(a, b *pricedEntry) int {
	if l.baseFee != nil {
		var c int
		switch {
		case a.group == tipBound && b.group == tipBound:
			c = a.tip.Cmp(&b.tip)
		case a.group == feeBound && b.group == feeBound:
			c = a.fee.Cmp(&b.fee)
		case a.group == tipBound: // a.tip against b.fee-baseFee
			c = cmpSum(&a.tip, l.baseFee, &b.fee)
		default:
			c = -cmpSum(&b.tip, l.baseFee, &a.fee)
		}
		if c != 0 {
			return c
		}
	}
	return cmpByFee(a, b)
}

// cmpByFee orders two entries by fee cap, then by tip cap.
func cmpByFee(a, b *pricedEntry) int {
	if c := a.fee.Cmp(&b.fee); c != 0 {
		return c
	}
	return a.tip.Cmp(&b.tip)
}

// cmpSum compares x+y with z, without overflowing.
func cmpSum(x, y, z *uint256.Int) int {
	var s uint256.Int
	if _, overflow := s.AddOverflow(x, y); overflow {
		return 1
	}
	return s.Cmp(z)
}

// less reports whether a is cheaper than b by the urgent order.
func (l *pricedList) less(a, b *pricedEntry) bool {
	if c := l.cmp(a, b); c != 0 {
		return c < 0
	}
	return tieLess(a, b)
}

// lessByFee reports whether a is cheaper than b by fee cap, then by tip cap.
func lessByFee(a, b *pricedEntry) bool {
	if c := cmpByFee(a, b); c != 0 {
		return c < 0
	}
	return tieLess(a, b)
}

// tieLess orders two entries of the same price: the higher nonce first, then
// the lower hash.
func tieLess(a, b *pricedEntry) bool {
	if a.nonce != b.nonce {
		return a.nonce > b.nonce
	}
	return a.tx.Hash().Cmp(b.tx.Hash()) < 0
}

// attach lists e in set, in its group at the current base fee.
func (l *pricedList) attach(e *pricedEntry, set uint8) {
	e.set, e.group, e.listed = set, l.groupOf(e), true
	heap.Push(l.heaps[set][e.group], e)
	heap.Push(l.kinks[e.group], e)
	if set == floatingSet {
		heap.Push(l.evict, e)
	}
	l.counts[set]++
}

// detach takes e out of every heap. The entry is kept until its transaction
// leaves the pool.
func (l *pricedList) detach(e *pricedEntry) {
	if !e.listed {
		return
	}
	heap.Remove(l.heaps[e.set][e.group], e.pos[posPrice])
	heap.Remove(l.kinks[e.group], e.pos[posKink])
	if e.set == floatingSet {
		heap.Remove(l.evict, e.pos[posEvict])
	}
	l.counts[e.set]--
	e.listed = false
}

func (l *pricedList) move(e *pricedEntry, set uint8) {
	l.detach(e)
	l.attach(e, set)
}

// Put inserts a new transaction into the urgent set, or puts back one that
// Discard took out.
func (l *pricedList) Put(tx *types.Transaction) {
	hash := tx.Hash()
	e := l.entries[hash]
	if e == nil {
		e = newPricedEntry(tx)
		l.entries[hash] = e
	}
	if !e.listed {
		l.attach(e, urgentSet)
	}
}

// remove forgets a transaction that left the pool.
func (l *pricedList) remove(tx *types.Transaction) {
	hash := tx.Hash()
	if e := l.entries[hash]; e != nil {
		l.detach(e)
		delete(l.entries, hash)
	}
}

// cheapestUrgent returns the urgent set's cheapest transaction.
func (l *pricedList) cheapestUrgent() *pricedEntry {
	a, b := l.heaps[urgentSet][tipBound].top(), l.heaps[urgentSet][feeBound].top()
	if a == nil || (b != nil && l.less(b, a)) {
		return b
	}
	return a
}

// dearestFloating returns the floating set's dearest transaction by the urgent
// order.
func (l *pricedList) dearestFloating() *pricedEntry {
	a, b := l.heaps[floatingSet][tipBound].top(), l.heaps[floatingSet][feeBound].top()
	if a == nil || (b != nil && l.less(a, b)) {
		return b
	}
	return a
}

// Underpriced checks whether a transaction is cheaper than (or as cheap as) the
// cheapest transaction of each non-empty set, by the set's own order. If both
// sets are empty then nothing is underpriced.
func (l *pricedList) Underpriced(tx *types.Transaction) bool {
	urgent, floating := l.counts[urgentSet] > 0, l.counts[floatingSet] > 0
	if !urgent && !floating {
		return false
	}
	e := newPricedEntry(tx)
	e.group = l.groupOf(e)
	if urgent && l.cmp(l.cheapestUrgent(), e) < 0 {
		return false
	}
	return !floating || cmpByFee(l.evict.top(), e) >= 0
}

// Discard finds a number of most underpriced transactions, takes them out of
// the priced list and returns them for further removal from the entire pool.
// If there aren't enough to free the slots, it puts them back in the urgent
// set. The caller removes the returned transactions from the pool, or puts them
// back, before the next head.
func (l *pricedList) Discard(slots int) (types.Transactions, bool) {
	drop := make(types.Transactions, 0, slots) // Remote underpriced transactions to drop
	for slots > 0 {
		if l.counts[urgentSet]*floatingRatio > l.counts[floatingSet]*urgentRatio {
			l.move(l.cheapestUrgent(), floatingSet)
			continue
		}
		if l.counts[floatingSet] == 0 {
			// Stop if both sets are empty
			break
		}
		e := l.evict.top()
		l.detach(e)
		drop = append(drop, e.tx)
		slots -= numSlots(e.tx)
	}
	// If we still can't make enough room for the new transaction
	if slots > 0 {
		for _, tx := range drop {
			l.Put(tx)
		}
		return nil, false
	}
	return drop, true
}

// Reheap rebuilds the list from the pool's transactions.
func (l *pricedList) Reheap() {
	start := time.Now()
	l.rebuild()
	reheapTimer.Update(time.Since(start))
}

// SetBaseFee updates the base fee: the transactions whose kinks it crossed
// change group, then the cheapest fifth is restored. Where that would take more
// moves than headBudget allows, the list is rebuilt instead.
func (l *pricedList) SetBaseFee(baseFee *big.Int) {
	if !l.update(baseFee) {
		l.Reheap()
	}
}

// update sets the base fee, moves the transactions whose kinks it crossed to
// their other group and restores the cheapest fifth, in at most headBudget
// moves. It reports whether they were enough.
func (l *pricedList) update(baseFee *big.Int) bool {
	l.baseFee = new(uint256.Int)
	if baseFee != nil {
		l.baseFee.SetFromBig(baseFee)
	}
	budget := headBudget(l.counts[urgentSet] + l.counts[floatingSet])
	crossed, ok := l.regroup(budget)
	return ok && l.repartition(budget-crossed)
}

// headBudget returns how many transactions a new head may move in a list of n
// before it rebuilds the list instead. A move takes a few heap operations of
// O(log n), so the budget of about n/log n bounds a head's moves by O(n).
func headBudget(n int) int {
	return n/max(bits.Len(uint(n)), 1) + 8 // bits.Len(0) is 0
}

// regroup moves the transactions whose kinks the base fee crossed to their
// other group, at most budget of them. It returns how many it moved, and
// whether that was all.
func (l *pricedList) regroup(budget int) (int, bool) {
	n := 0
	for group := range l.kinks {
		for e := l.kinks[group].top(); e != nil && l.groupOf(e) != uint8(group); e = l.kinks[group].top() {
			if n == budget {
				return n, false
			}
			l.move(e, e.set)
			n++
		}
	}
	return n, true
}

// repartition restores the cheapest fifth in the floating set, moving only the
// transactions on the wrong side of it, at most budget of them. It reports
// whether that was enough.
func (l *pricedList) repartition(budget int) bool {
	n := l.counts[urgentSet] + l.counts[floatingSet]
	target := n * floatingRatio / (urgentRatio + floatingRatio)
	budget -= max(l.counts[floatingSet]-target, target-l.counts[floatingSet])
	if budget < 0 {
		return false
	}
	for l.counts[floatingSet] > target {
		l.move(l.dearestFloating(), urgentSet)
	}
	for l.counts[floatingSet] < target {
		l.move(l.cheapestUrgent(), floatingSet)
	}
	for l.counts[floatingSet] > 0 && l.counts[urgentSet] > 0 {
		u, f := l.cheapestUrgent(), l.dearestFloating()
		if !l.less(u, f) {
			break
		}
		if budget < 2 {
			return false
		}
		l.move(u, floatingSet)
		l.move(f, urgentSet)
		budget -= 2
	}
	return true
}

// rebuild makes the list again from the pool's transactions, keeping the
// entries it has: it selects the cheapest fifth in expected linear time and
// builds each heap at once.
func (l *pricedList) rebuild() {
	if l.all.Count() == 0 {
		l.reset() // the lookup was cleared, which reports no removals
		return
	}
	es := make([]*pricedEntry, 0, l.all.Count())
	l.all.Range(func(hash common.Hash, tx *types.Transaction) bool {
		e := l.entries[hash]
		if e == nil {
			e = newPricedEntry(tx)
			l.entries[hash] = e
		}
		e.group, e.pos = l.groupOf(e), [3]int{-1, -1, -1}
		es = append(es, e)
		return true
	})
	heaps := []*entryHeap{l.kinks[tipBound], l.kinks[feeBound], l.evict}
	for set := range l.heaps {
		heaps = append(heaps, l.heaps[set][tipBound], l.heaps[set][feeBound])
	}
	for _, h := range heaps {
		clear(h.items)
		h.items = h.items[:0]
	}
	l.counts = [2]int{}

	target := len(es) * floatingRatio / (urgentRatio + floatingRatio)
	selectCheapest(es, target, l.less)
	for i, e := range es {
		set := uint8(urgentSet)
		if i < target {
			set = floatingSet
		}
		e.set, e.listed = set, true
		l.heaps[set][e.group].append(e)
		l.kinks[e.group].append(e)
		if set == floatingSet {
			l.evict.append(e)
		}
		l.counts[set]++
	}
	for _, h := range heaps {
		heap.Init(h)
	}
}

// selectCheapest reorders es so that its first k are the k cheapest by less, a
// strict order. It runs quickselect, in expected linear time, and sorts what is
// left past twice the expected depth, so it is O(n log n) at worst.
func selectCheapest(es []*pricedEntry, k int, less func(a, b *pricedEntry) bool) {
	if k <= 0 || k >= len(es) {
		return
	}
	lo, hi := 0, len(es) // the k-th cheapest lies in es[lo:hi]
	for depth := 2 * bits.Len(uint(len(es))); hi-lo > 1; depth-- {
		if depth == 0 {
			rest := es[lo:hi]
			sort.Slice(rest, func(i, j int) bool { return less(rest[i], rest[j]) })
			return
		}
		// Move the median of three to hi-1 as the pivot
		m := lo + (hi-lo)/2
		if less(es[m], es[lo]) {
			es[m], es[lo] = es[lo], es[m]
		}
		if less(es[hi-1], es[lo]) {
			es[hi-1], es[lo] = es[lo], es[hi-1]
		}
		if less(es[m], es[hi-1]) {
			es[m], es[hi-1] = es[hi-1], es[m]
		}
		pivot, p := es[hi-1], lo
		for i := lo; i < hi-1; i++ {
			if less(es[i], pivot) {
				es[i], es[p] = es[p], es[i]
				p++
			}
		}
		es[p], es[hi-1] = es[hi-1], es[p]
		switch {
		case p == k || p == k-1:
			return
		case p < k:
			lo = p + 1
		default:
			hi = p
		}
	}
}

// entryHeap is a heap of entries that keeps each entry's position in it, at
// pos[slot], so that any entry can be removed.
type entryHeap struct {
	items []*pricedEntry
	slot  int
	less  func(a, b *pricedEntry) bool
}

func (h *entryHeap) Len() int           { return len(h.items) }
func (h *entryHeap) Less(i, j int) bool { return h.less(h.items[i], h.items[j]) }

func (h *entryHeap) Swap(i, j int) {
	h.items[i], h.items[j] = h.items[j], h.items[i]
	h.items[i].pos[h.slot] = i
	h.items[j].pos[h.slot] = j
}

func (h *entryHeap) Push(x any) {
	h.append(x.(*pricedEntry))
}

func (h *entryHeap) Pop() any {
	n := len(h.items)
	e := h.items[n-1]
	h.items[n-1] = nil
	h.items = h.items[:n-1]
	e.pos[h.slot] = -1
	return e
}

// append adds e at the end, without restoring the heap order.
func (h *entryHeap) append(e *pricedEntry) {
	e.pos[h.slot] = len(h.items)
	h.items = append(h.items, e)
}

// top returns the heap's first entry, or nil if it is empty.
func (h *entryHeap) top() *pricedEntry {
	if len(h.items) == 0 {
		return nil
	}
	return h.items[0]
}
