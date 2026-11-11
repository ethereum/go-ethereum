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

package legacypool

import (
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/metrics"
)

var (
	// New pending transactions: announcable at once, withheld for their fee cap,
	// or withheld behind an earlier one of their account.
	announceReadyMeter   = metrics.NewRegisteredMeter("txpool/announce/feed/ready", nil)
	announceLowFeeMeter  = metrics.NewRegisteredMeter("txpool/announce/feed/lowfee", nil)
	announceBlockedMeter = metrics.NewRegisteredMeter("txpool/announce/feed/blocked", nil)

	// Pending transactions listed to a joining peer, and those left out.
	syncReadyMeter    = metrics.NewRegisteredMeter("txpool/announce/sync/ready", nil)
	syncWithheldMeter = metrics.NewRegisteredMeter("txpool/announce/sync/withheld", nil)

	// At the last head: the pending transactions withheld, by cause, and
	// announced, and how many it released.
	withheldLowFeeGauge  = metrics.NewRegisteredGauge("txpool/announce/withheld/lowfee", nil)
	withheldBlockedGauge = metrics.NewRegisteredGauge("txpool/announce/withheld/blocked", nil)
	announcedGauge       = metrics.NewRegisteredGauge("txpool/announce/announced", nil)
	releaseHistogram     = metrics.NewRegisteredHistogram("txpool/announce/release", nil, metrics.NewExpDecaySample(1028, 0.015))

	// How long withheld transactions waited, by how the wait ended.
	waitReleasedTimer = metrics.NewRegisteredTimer("txpool/announce/wait/released", nil)
	waitReplacedTimer = metrics.NewRegisteredTimer("txpool/announce/wait/replaced", nil)
	waitEvictedTimer  = metrics.NewRegisteredTimer("txpool/announce/wait/evicted", nil)
	waitStaleTimer    = metrics.NewRegisteredTimer("txpool/announce/wait/stale", nil)
	waitDemotedTimer  = metrics.NewRegisteredTimer("txpool/announce/wait/demoted", nil)
	waitDroppedTimer  = metrics.NewRegisteredTimer("txpool/announce/wait/dropped", nil)
)

// announceThreshold is how many fee jumps, factors of 1.125, a transaction's
// fee cap can be below the next block's base fee for the transaction to be
// announced, counted negative as in the blob pool's threshold of the same name.
// At -1, a fee cap of 8/9 of the next block's base fee or more is announced:
// after a head with a base fee, the next block pays at least about that, whether
// it is built on the head or on the head's parent, which pays the head's own
// base fee, as a block raises the base fee by about an eighth at most.
// At 0, only a fee cap the next block on the head can include is announced.
const announceThreshold = -1

// withinReach reports whether a transaction's fee cap is within
// announceThreshold fee jumps of the next block's base fee.
func (pool *LegacyPool) withinReach(tx *types.Transaction) bool {
	if pool.reachBaseFee == nil {
		return true
	}
	return tx.GasFeeCapIntCmp(pool.reachBaseFee) >= 0
}

// track marks a newly pending transaction for the next review, if
// announcements are delayed.
func (pool *LegacyPool) track(hash common.Hash) {
	if pool.config.DelayAnnounce {
		pool.all.withhold(hash, time.Time{})
	}
}

// settle forgets the mark of a transaction that leaves the pending set,
// noting on the timer how long it was withheld.
func (pool *LegacyPool) settle(hash common.Hash, timer *metrics.Timer) {
	if !pool.config.DelayAnnounce {
		return
	}
	if since, ok := pool.all.release(hash); ok && !since.IsZero() {
		timer.UpdateSince(since)
	}
}

// review collects the transactions to announce and the counts of a review.
type review struct {
	now                       time.Time
	announce                  []*types.Transaction
	lowfee, blocked, released int
}

// reviewTx releases a withheld transaction whose fee cap is within reach and
// whose predecessor is announced, and withholds a new one otherwise. It returns
// whether the transaction is announced, and whether its mark changed.
func (pool *LegacyPool) reviewTx(tx *types.Transaction, prev bool, r *review) (bool, bool) {
	hash := tx.Hash()
	since, withheld := pool.all.withheldSince(hash)
	if !withheld {
		return true, false
	}
	reach := pool.withinReach(tx)
	if prev && reach {
		pool.all.release(hash)
		if since.IsZero() {
			announceReadyMeter.Mark(1)
		} else {
			waitReleasedTimer.UpdateSince(since)
			r.released++
		}
		r.announce = append(r.announce, tx)
		return true, true
	}
	if reach {
		r.blocked++
	} else {
		r.lowfee++
	}
	if !since.IsZero() {
		return false, false
	}
	// First look at the transaction, start the clock
	pool.all.withhold(hash, r.now)
	if reach {
		announceBlockedMeter.Mark(1)
	} else {
		announceLowFeeMeter.Mark(1)
	}
	return false, true
}

// reviewAllAnnouncements reviews every pending transaction, at a new head. The
// caller holds pool.mu.
func (pool *LegacyPool) reviewAllAnnouncements() []*types.Transaction {
	var (
		r       = &review{now: time.Now()}
		pending int
	)
	for _, list := range pool.pending {
		prev := true
		for _, tx := range list.txs.flatten() {
			prev, _ = pool.reviewTx(tx, prev, r)
		}
		pending += list.Len()
	}
	withheldLowFeeGauge.Update(int64(r.lowfee))
	withheldBlockedGauge.Update(int64(r.blocked))
	announcedGauge.Update(int64(pending - r.lowfee - r.blocked))
	releaseHistogram.Update(int64(r.released))
	return r.announce
}

// reviewAnnouncementsOf reviews new pending transactions between heads. The
// base fee hasn't moved, so a walk from each new one stops at the first
// transaction whose mark doesn't change. The caller holds pool.mu.
func (pool *LegacyPool) reviewAnnouncementsOf(events map[common.Address]*SortedMap, promoted []*types.Transaction) []*types.Transaction {
	news := make(map[common.Address][]uint64, len(events))
	for addr, set := range events {
		for _, tx := range set.Flatten() {
			news[addr] = append(news[addr], tx.Nonce())
		}
	}
	for _, tx := range promoted {
		addr, _ := types.Sender(pool.signer, tx)
		news[addr] = append(news[addr], tx.Nonce())
	}
	r := &review{now: time.Now()}
	for addr, nonces := range news {
		list := pool.pending[addr]
		if list == nil {
			continue
		}
		slices.Sort(nonces)

		var next uint64 // First nonce not looked at by the walks so far
		for i, nonce := range nonces {
			if i > 0 && nonce < next {
				continue
			}
			prev := true
			if nonce > 0 {
				if tx := list.txs.Get(nonce - 1); tx != nil {
					_, withheld := pool.all.withheldSince(tx.Hash())
					prev = !withheld
				}
			}
			for next = nonce; ; next++ {
				tx := list.txs.Get(next)
				if tx == nil {
					break
				}
				var changed bool
				if prev, changed = pool.reviewTx(tx, prev, r); !changed && next > nonce {
					next++
					break
				}
			}
		}
	}
	return r.announce
}

// announcedPrefix returns the number of transactions before the first
// withheld one.
func (pool *LegacyPool) announcedPrefix(txs []*txpool.LazyTransaction) int {
	for i, tx := range txs {
		if _, withheld := pool.all.withheldSince(tx.Hash); withheld {
			return i
		}
	}
	return len(txs)
}

// withhold marks a pending transaction as not announced since the given time.
// The zero time marks a transaction that has just become pending, for which
// nothing was decided yet.
func (t *lookup) withhold(hash common.Hash, since time.Time) {
	t.lock.Lock()
	defer t.lock.Unlock()

	t.unannounced[hash] = since
}

// withheldSince returns whether a transaction is marked as not announced, and
// since when.
func (t *lookup) withheldSince(hash common.Hash) (time.Time, bool) {
	t.lock.RLock()
	defer t.lock.RUnlock()

	since, ok := t.unannounced[hash]
	return since, ok
}

// release removes the mark of a transaction, returning whether it had one and
// since when.
func (t *lookup) release(hash common.Hash) (time.Time, bool) {
	t.lock.Lock()
	defer t.lock.Unlock()

	since, ok := t.unannounced[hash]
	delete(t.unannounced, hash)
	return since, ok
}
