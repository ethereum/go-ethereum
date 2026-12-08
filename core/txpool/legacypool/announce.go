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
	"math/big"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/metrics"
)

var (
	// At the last head: the pending transactions withheld, by cause, and
	// announced, and how many it released.
	withheldLowFeeGauge  = metrics.NewRegisteredGauge("txpool/announce/withheld/lowfee", nil)
	withheldBlockedGauge = metrics.NewRegisteredGauge("txpool/announce/withheld/blocked", nil)
	announcedGauge       = metrics.NewRegisteredGauge("txpool/announce/announced", nil)
	releaseHistogram     = metrics.NewRegisteredHistogram("txpool/announce/release", nil, metrics.NewExpDecaySample(1028, 0.015))

	// How long withheld transactions waited before their release, and before
	// they went stale: a block took their nonce, or their sender can no longer
	// send.
	waitReleasedTimer = metrics.NewRegisteredTimer("txpool/announce/wait/released", nil)
	waitStaleTimer    = metrics.NewRegisteredTimer("txpool/announce/wait/stale", nil)
)

// announceHeadstart is the number of blocks after the next one whose lowest
// base fee a transaction's fee cap must reach for it to be announced, the next
// block being built on the head or on the head's parent. At 0, a fee cap the
// next block can include is announced, and nothing less. At 1, a transaction
// held back for its fee cap at one head and released at the head's child is
// announced at least a block before a block can include it.
const announceHeadstart = 0

// withinReach reports whether a transaction's fee cap reaches the lowest base
// fee a block can have announceHeadstart blocks after the next one.
func (pool *LegacyPool) withinReach(tx *types.Transaction) bool {
	if pool.reachBaseFee == nil {
		return true
	}
	return tx.GasFeeCapIntCmp(pool.reachBaseFee) >= 0
}

// track marks a newly pending transaction for the next review, if
// announcements are delayed.
func (pool *LegacyPool) track(hash common.Hash) {
	if !pool.config.NoDelayAnnounce {
		pool.all.withhold(hash, time.Time{})
	}
}

// settle forgets the mark of a transaction that leaves the pending set,
// noting on the timer, if any, how long it was withheld.
func (pool *LegacyPool) settle(hash common.Hash, timer *metrics.Timer) {
	if pool.config.NoDelayAnnounce {
		return
	}
	if since, ok := pool.all.release(hash); ok && !since.IsZero() && timer != nil {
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
// whose predecessor is announced, and withholds one otherwise: a new one, or
// an announced one, which is then announced again once it is back within
// reach. It returns whether the transaction is announced, and whether its mark
// changed.
func (pool *LegacyPool) reviewTx(tx *types.Transaction, prev bool, r *review) (bool, bool) {
	hash := tx.Hash()
	since, withheld := pool.all.withheldSince(hash)
	reach := pool.withinReach(tx)
	if prev && reach {
		if !withheld {
			return true, false
		}
		pool.all.release(hash)
		if !since.IsZero() {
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
	if withheld && !since.IsZero() {
		return false, false
	}
	// First look at the transaction, or it was announced and is held back now:
	// start the clock
	pool.all.withhold(hash, r.now)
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

// Withheld implements txpool.SubPool, telling the status of a transaction and,
// if it is pending, whether it is withheld from peers and why, and if its fee
// cap is too low, the base fee it must reach.
func (pool *LegacyPool) Withheld(hash common.Hash) (txpool.TxStatus, txpool.Withholding, []txpool.Fees) {
	pool.mu.RLock()
	defer pool.mu.RUnlock()

	// Under the lock, the lists hold what the lookup holds
	tx := pool.all.Get(hash)
	if tx == nil {
		return txpool.TxStatusUnknown, txpool.NotWithheld, nil
	}
	from, _ := types.Sender(pool.signer, tx) // already validated

	list := pool.pending[from]
	if list == nil || list.txs.items[tx.Nonce()] == nil {
		return txpool.TxStatusQueued, txpool.NotWithheld, nil
	}
	if _, withheld := pool.all.withheldSince(hash); !withheld {
		return txpool.TxStatusPending, txpool.NotWithheld, nil
	}
	if !pool.withinReach(tx) {
		return txpool.TxStatusPending, txpool.WithheldLowFee, []txpool.Fees{{BaseFee: new(big.Int).Set(pool.reachBaseFee)}}
	}
	if tx.Nonce() > 0 {
		if prev := list.txs.items[tx.Nonce()-1]; prev != nil {
			if _, withheld := pool.all.withheldSince(prev.Hash()); withheld {
				return txpool.TxStatusPending, txpool.WithheldBlocked, nil
			}
		}
	}
	// A newly pending transaction, not looked at yet
	return txpool.TxStatusPending, txpool.WithheldReview, nil
}
