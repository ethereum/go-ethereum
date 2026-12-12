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
	"fmt"
	"math/big"
	"math/rand"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
)

// Tests that transactions can be added to strict lists and list contents and
// nonce boundaries are correctly maintained.
func TestStrictListAdd(t *testing.T) {
	// Generate a list of transactions to insert
	key, _ := crypto.GenerateKey()

	txs := make(types.Transactions, 1024)
	for i := 0; i < len(txs); i++ {
		txs[i] = transaction(uint64(i), 0, key)
	}
	// Insert the transactions in a random order
	list := newList(true)
	for _, v := range rand.Perm(len(txs)) {
		list.Add(txs[v], DefaultConfig.PriceBump)
	}
	// Verify internal state
	if len(list.txs.items) != len(txs) {
		t.Errorf("transaction count mismatch: have %d, want %d", len(list.txs.items), len(txs))
	}
	for i, tx := range txs {
		if list.txs.items[tx.Nonce()] != tx {
			t.Errorf("item %d: transaction mismatch: have %v, want %v", i, list.txs.items[tx.Nonce()], tx)
		}
	}
}

// TestListAddVeryExpensive tests adding txs which exceed 256 bits in cost. It is
// expected that the list does not panic.
func TestListAddVeryExpensive(t *testing.T) {
	key, _ := crypto.GenerateKey()
	list := newList(true)
	for i := 0; i < 3; i++ {
		value := big.NewInt(100)
		gasprice, _ := new(big.Int).SetString("0xffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff", 0)
		gaslimit := uint64(i)
		tx, _ := types.SignTx(types.NewTransaction(uint64(i), common.Address{}, value, gaslimit, gasprice, nil), types.HomesteadSigner{}, key)
		t.Logf("cost: %x bitlen: %d\n", tx.Cost(), tx.Cost().BitLen())
		list.Add(tx, DefaultConfig.PriceBump)
	}
}

// TestPriceHeapCmp tests that the price heap comparison function works as intended.
// It also tests combinations where the basefee is higher than the gas fee cap, which
// are useful to sort in the mempool to support basefee changes.
func TestPriceHeapCmp(t *testing.T) {
	key, _ := crypto.GenerateKey()
	txs := []*types.Transaction{
		// nonce, gaslimit, gasfee, gastip
		dynamicFeeTx(0, 1000, big.NewInt(2), big.NewInt(1), key),
		dynamicFeeTx(0, 1000, big.NewInt(1), big.NewInt(2), key),
		dynamicFeeTx(0, 1000, big.NewInt(1), big.NewInt(1), key),
		dynamicFeeTx(0, 1000, big.NewInt(1), big.NewInt(0), key),
	}

	// create priceHeap
	ph := &priceHeap{}

	// now set the basefee on the heap
	for _, basefee := range []uint64{0, 1, 2, 3} {
		ph.baseFee = uint256.NewInt(basefee)

		for i := 0; i < len(txs); i++ {
			for j := 0; j < len(txs); j++ {
				switch {
				case i == j:
					if c := ph.cmp(txs[i], txs[j]); c != 0 {
						t.Errorf("tx %d should be equal priority to tx %d with basefee %d (cmp=%d)", i, j, basefee, c)
					}
				case i < j:
					if c := ph.cmp(txs[i], txs[j]); c != 1 {
						t.Errorf("tx %d vs tx %d comparison inconsistent with basefee %d (cmp=%d)", i, j, basefee, c)
					}
				}
			}
		}
	}
}

// rebuildByComparing is rebuild without heapsByTip: heap.Init and heap.Pop on
// the urgent priceHeap, which computes the effective tips at every comparison.
func rebuildByComparing(l *pricedList, txs []*types.Transaction) {
	floatingCount := len(txs) * floatingRatio / (urgentRatio + floatingRatio)
	l.urgent.list = txs
	heap.Init(&l.urgent)
	l.floating.list = make([]*types.Transaction, floatingCount)
	for i := range l.floating.list {
		l.floating.list[i] = heap.Pop(&l.urgent).(*types.Transaction)
	}
	heap.Init(&l.floating)
}

// randomPricedTxs makes n transactions of the types the pool holds, with small
// fee caps and tips, so that prices and nonces tie often. One in nine has a fee
// cap at the uint256 limit, and one in nine a gas price just above 2^64.
func randomPricedTxs(rng *rand.Rand, n int) []*types.Transaction {
	txs := make([]*types.Transaction, n)
	for i := range txs {
		var (
			nonce  = uint64(rng.Intn(4))
			feeCap = uint64(1 + rng.Intn(12))
			tip    = rng.Uint64() % (feeCap + 1)
		)
		switch rng.Intn(9) {
		case 0:
			txs[i] = types.NewTx(&types.SetCodeTx{Nonce: nonce, GasFeeCap: new(uint256.Int).SetAllOne(), GasTipCap: uint256.NewInt(tip), Gas: 21000})
		case 1:
			txs[i] = types.NewTx(&types.SetCodeTx{Nonce: nonce, GasFeeCap: uint256.NewInt(feeCap), GasTipCap: uint256.NewInt(tip), Gas: 21000})
		case 2:
			txs[i] = types.NewTx(&types.LegacyTx{Nonce: nonce, GasPrice: new(big.Int).SetUint64(feeCap), Gas: 21000})
		case 3:
			txs[i] = types.NewTx(&types.AccessListTx{Nonce: nonce, GasPrice: new(big.Int).SetUint64(feeCap), Gas: 21000})
		case 4:
			price := new(big.Int).Lsh(big.NewInt(1), 64)
			txs[i] = types.NewTx(&types.LegacyTx{Nonce: nonce, GasPrice: price.Add(price, new(big.Int).SetUint64(feeCap)), Gas: 21000})
		default:
			txs[i] = types.NewTx(&types.DynamicFeeTx{Nonce: nonce, GasFeeCap: new(big.Int).SetUint64(feeCap), GasTipCap: new(big.Int).SetUint64(tip), Gas: 21000})
		}
	}
	return txs
}

// TestReheapByTip checks that rebuild, which computes each transaction's
// effective tip once, makes the heaps that comparing the transactions makes,
// entry for entry from the same input order. It runs without a base fee, at
// zero, and at base fees among and above the fee caps.
func TestReheapByTip(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for _, baseFee := range []*uint256.Int{nil, uint256.NewInt(0), uint256.NewInt(3), uint256.NewInt(7), uint256.NewInt(20), new(uint256.Int).Lsh(uint256.NewInt(1), 64)} {
		for _, n := range []int{0, 1, 5, 64, 500} {
			txs := randomPricedTxs(rng, n)
			comparing, byTip := newPricedList(newLookup()), newPricedList(newLookup())
			comparing.urgent.baseFee, byTip.urgent.baseFee = baseFee, baseFee
			rebuildByComparing(comparing, slices.Clone(txs))
			byTip.rebuild(slices.Clone(txs))
			if !slices.Equal(comparing.urgent.list, byTip.urgent.list) || !slices.Equal(comparing.floating.list, byTip.floating.list) {
				t.Fatalf("base fee %v, %d transactions: the heaps differ", baseFee, n)
			}
		}
	}
}

func BenchmarkListAdd(b *testing.B) {
	// Generate a list of transactions to insert
	key, _ := crypto.GenerateKey()

	txs := make(types.Transactions, 100000)
	for i := 0; i < len(txs); i++ {
		txs[i] = transaction(uint64(i), 0, key)
	}
	// Insert the transactions in a random order
	priceLimit := uint256.NewInt(DefaultConfig.PriceLimit)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		list := newList(true)
		for _, v := range rand.Perm(len(txs)) {
			list.Add(txs[v], DefaultConfig.PriceBump)
			list.Filter(priceLimit, DefaultConfig.PriceBump)
		}
	}
}

func BenchmarkListCapOneTx(b *testing.B) {
	// Generate a list of transactions to insert
	key, _ := crypto.GenerateKey()

	txs := make(types.Transactions, 32)
	for i := 0; i < len(txs); i++ {
		txs[i] = transaction(uint64(i), 0, key)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		list := newList(true)
		// Insert the transactions in a random order
		for _, v := range rand.Perm(len(txs)) {
			list.Add(txs[v], DefaultConfig.PriceBump)
		}
		b.StartTimer()
		list.Cap(list.Len() - 1)
		b.StopTimer()
	}
}

// BenchmarkReheap rebuilds the price heaps of a full pool of the default size
// and of one ten times as large: dynamic-fee transactions with every fee cap
// above the base fee and with about a fifth below it, and set-code transactions
// with about a fifth below it.
func BenchmarkReheap(b *testing.B) {
	const baseFee = 20_000_000_000
	full := int(DefaultConfig.GlobalSlots + DefaultConfig.GlobalQueue)
	cases := []struct {
		name           string
		below, setCode bool
	}{
		{"above", false, false},
		{"fifth-below", true, false},
		{"setcode-fifth-below", true, true},
	}
	for _, n := range []int{full, 10 * full} {
		for _, c := range cases {
			rng := rand.New(rand.NewSource(1))
			all := newLookup()
			for range n {
				feeCap := baseFee + rng.Int63n(100_000_000_000)
				if c.below {
					feeCap = 1_000_000_000 + rng.Int63n(100_000_000_000)
				}
				nonce, tip := uint64(rng.Intn(16)), rng.Int63n(feeCap/4)
				if c.setCode {
					all.Add(types.NewTx(&types.SetCodeTx{Nonce: nonce, GasFeeCap: uint256.NewInt(uint64(feeCap)), GasTipCap: uint256.NewInt(uint64(tip)), Gas: 21000}))
				} else {
					all.Add(types.NewTx(&types.DynamicFeeTx{Nonce: nonce, GasFeeCap: big.NewInt(feeCap), GasTipCap: big.NewInt(tip), Gas: 21000}))
				}
			}
			b.Run(fmt.Sprintf("%d/%s", n, c.name), func(b *testing.B) {
				l := newPricedList(all)
				l.urgent.baseFee = uint256.NewInt(baseFee)
				b.ReportAllocs()
				for b.Loop() {
					l.Reheap()
				}
			})
		}
	}
}
