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
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
)

// lazyList caches an account's nonce-sorted transactions in the form Pending
// returns them, with the fee caps and gas limits its filter reads decoded once.
type lazyList struct {
	txs  []*txpool.LazyTransaction
	fees []lazyFees // the values txs[i] point to
}

type lazyFees struct {
	feeCap, tipCap uint256.Int
	gas            uint64
}

func newLazyList(pool txpool.LazyResolver, txs types.Transactions) *lazyList {
	l := &lazyList{
		txs:  make([]*txpool.LazyTransaction, len(txs)),
		fees: make([]lazyFees, len(txs)),
	}
	backing := make([]txpool.LazyTransaction, len(txs))
	for i, tx := range txs {
		f := &l.fees[i]
		*f = feesOf(tx)
		backing[i] = txpool.LazyTransaction{
			Pool:      pool,
			Hash:      tx.Hash(),
			Tx:        tx,
			Time:      tx.Time(),
			GasFeeCap: &f.feeCap,
			GasTipCap: &f.tipCap,
			Gas:       f.gas,
			BlobGas:   tx.BlobGas(),
			Nonce:     tx.Nonce(),
		}
		l.txs[i] = &backing[i]
	}
	return l
}

func feesOf(tx *types.Transaction) lazyFees {
	feeCap, feeOverflow := tx.GasFeeCapUint256()
	tipCap, tipOverflow := tx.GasTipCapUint256()
	if feeOverflow || tipOverflow {
		panic("fee cap overflows uint256")
	}
	return lazyFees{feeCap: feeCap, tipCap: tipCap, gas: tx.Gas()}
}

// slice returns the transactions at positions [from, to), sharing l's arrays.
func (l *lazyList) slice(from, to int) *lazyList {
	return &lazyList{txs: l.txs[from:to], fees: l.fees[from:to]}
}

// pending returns how many of the leading transactions pass filter's minimum
// tip and gas limit.
func (l *lazyList) pending(filter txpool.PendingFilter) int {
	if filter.MinTip == nil && filter.GasLimitCap == 0 {
		return len(l.fees)
	}
	for i := range l.fees {
		if !l.fees[i].passes(filter) {
			return i
		}
	}
	return len(l.fees)
}

// passes reports whether the transaction passes filter's minimum tip and gas
// limit.
func (f *lazyFees) passes(filter txpool.PendingFilter) bool {
	if filter.MinTip != nil && f.tipCmp(filter.MinTip, filter.BaseFee) < 0 {
		return false
	}
	return filter.GasLimitCap == 0 || f.gas <= filter.GasLimitCap
}

// tipCmp compares the tip the transaction pays at baseFee, min(tipCap,
// feeCap-baseFee), with tip, as EffectiveGasTipIntCmp does: a fee cap below the
// base fee pays a negative tip, below any tip.
func (f *lazyFees) tipCmp(tip, baseFee *uint256.Int) int {
	if baseFee == nil {
		return f.tipCap.Cmp(tip)
	}
	if f.feeCap.Lt(baseFee) {
		return -1
	}
	var paid uint256.Int
	paid.Sub(&f.feeCap, baseFee)
	if f.tipCap.Lt(&paid) {
		paid = f.tipCap
	}
	return paid.Cmp(tip)
}
