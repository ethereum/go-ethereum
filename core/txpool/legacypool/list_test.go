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
	"cmp"
	"errors"
	"fmt"
	"maps"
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

	// create the price list
	l := &pricedList{}

	// now set the basefee on the list
	for _, basefee := range []uint64{0, 1, 2, 3} {
		l.baseFee = uint256.NewInt(basefee)

		es := make([]*pricedEntry, len(txs))
		for i, tx := range txs {
			es[i] = newPricedEntry(tx)
			es[i].group = l.groupOf(es[i])
		}
		for i := 0; i < len(es); i++ {
			for j := 0; j < len(es); j++ {
				switch {
				case i == j:
					if c := l.cmp(es[i], es[j]); c != 0 {
						t.Errorf("tx %d should be equal priority to tx %d with basefee %d (cmp=%d)", i, j, basefee, c)
					}
				case i < j:
					if c := l.cmp(es[i], es[j]); c != 1 {
						t.Errorf("tx %d vs tx %d comparison inconsistent with basefee %d (cmp=%d)", i, j, basefee, c)
					}
				}
			}
		}
	}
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

// checkPricedList checks every index of the price list against the pool's
// lookup: each transaction listed once, in the heaps of its set and of its group
// at the current base fee, at the positions it records, each heap in order, and
// the counts.
func checkPricedList(l *pricedList) error {
	if n := l.all.Count(); len(l.entries) != n {
		return fmt.Errorf("%d transactions listed, %d in the pool", len(l.entries), n)
	}
	at := func(h *entryHeap, e *pricedEntry) bool {
		i := e.pos[h.slot]
		return i >= 0 && i < h.Len() && h.items[i] == e
	}
	var counts [2]int
	for hash, e := range l.entries {
		switch {
		case l.all.Get(hash) == nil:
			return fmt.Errorf("transaction %x listed, not in the pool", hash)
		case e.tx.Hash() != hash:
			return fmt.Errorf("transaction %x listed as %x", e.tx.Hash(), hash)
		case !e.listed:
			return fmt.Errorf("transaction %x held out", hash)
		case e.group != l.groupOf(e):
			return fmt.Errorf("transaction %x in group %d at base fee %v, kink %v", hash, e.group, l.baseFee, &e.kink)
		case !at(l.heaps[e.set][e.group], e):
			return fmt.Errorf("transaction %x not in the heap of its set and group", hash)
		case !at(l.kinks[e.group], e):
			return fmt.Errorf("transaction %x not in its group's heap by kink", hash)
		case (e.set == floatingSet) != at(l.evict, e):
			return fmt.Errorf("transaction %x in set %d, in the fee cap heap: %v", hash, e.set, at(l.evict, e))
		case e.set == urgentSet && e.pos[posEvict] != -1:
			return fmt.Errorf("urgent transaction %x keeps a position in the fee cap heap", hash)
		}
		counts[e.set]++
	}
	if counts != l.counts {
		return fmt.Errorf("sets of %v transactions, counted as %v", counts, l.counts)
	}
	heaps := []*entryHeap{l.kinks[tipBound], l.kinks[feeBound], l.evict}
	priced := 0
	for set := range l.heaps {
		heaps = append(heaps, l.heaps[set][tipBound], l.heaps[set][feeBound])
		priced += l.heaps[set][tipBound].Len() + l.heaps[set][feeBound].Len()
	}
	for _, h := range heaps {
		for i := 1; i < h.Len(); i++ {
			if h.Less(i, (i-1)/2) {
				return fmt.Errorf("a heap out of order at %d", i)
			}
		}
	}
	if kinks := l.kinks[tipBound].Len() + l.kinks[feeBound].Len(); priced != len(l.entries) || kinks != priced || l.evict.Len() != counts[floatingSet] {
		return fmt.Errorf("heaps of %d by price, %d by kink and %d by fee cap, for %d transactions", priced, kinks, l.evict.Len(), len(l.entries))
	}
	return nil
}

// checkCheapestFifth checks that the floating set holds the cheapest fifth of
// the transactions by the urgent order, as after a new head.
func checkCheapestFifth(l *pricedList) error {
	n := l.counts[urgentSet] + l.counts[floatingSet]
	if want := n * floatingRatio / (urgentRatio + floatingRatio); l.counts[floatingSet] != want {
		return fmt.Errorf("%d of %d transactions floating, want %d", l.counts[floatingSet], n, want)
	}
	if u, f := l.cheapestUrgent(), l.dearestFloating(); u != nil && f != nil && l.less(u, f) {
		return errors.New("an urgent transaction cheaper than a floating one")
	}
	return nil
}

// priceModel is the price list's policy written plainly, with the prices
// computed from the transactions: after a new head the cheapest fifth by the
// urgent order is floating and the rest urgent, new transactions join the
// urgent set, and Discard keeps the urgent set at most four times the floating
// set by moving the urgent set's cheapest over, before it drops the floating
// set's cheapest by fee cap.
type priceModel struct {
	baseFee *big.Int // nil before the first head
	txs     map[common.Hash]*types.Transaction
	sets    map[common.Hash]uint8 // the set of each transaction, except those a discard holds out
}

// cmp orders two transactions by effective tip, then by fee cap and tip cap,
// and before the first head by fee cap and tip cap.
func (m *priceModel) cmp(a, b *types.Transaction) int {
	if m.baseFee != nil {
		if c := a.EffectiveGasTipValue(m.baseFee).Cmp(b.EffectiveGasTipValue(m.baseFee)); c != 0 {
			return c
		}
	}
	return m.cmpByFee(a, b)
}

func (m *priceModel) cmpByFee(a, b *types.Transaction) int {
	if c := a.GasFeeCapCmp(b); c != 0 {
		return c
	}
	return a.GasTipCapCmp(b)
}

// tieLess orders two transactions of the same price: the higher nonce first,
// then the lower hash.
func (m *priceModel) tieLess(a, b *types.Transaction) bool {
	if a.Nonce() != b.Nonce() {
		return a.Nonce() > b.Nonce()
	}
	return a.Hash().Cmp(b.Hash()) < 0
}

func (m *priceModel) less(a, b *types.Transaction) bool {
	if c := m.cmp(a, b); c != 0 {
		return c < 0
	}
	return m.tieLess(a, b)
}

func (m *priceModel) lessByFee(a, b *types.Transaction) bool {
	if c := m.cmpByFee(a, b); c != 0 {
		return c < 0
	}
	return m.tieLess(a, b)
}

func (m *priceModel) add(tx *types.Transaction) {
	m.txs[tx.Hash()], m.sets[tx.Hash()] = tx, urgentSet
}

func (m *priceModel) remove(hash common.Hash) {
	delete(m.txs, hash)
	delete(m.sets, hash)
}

// head sets the base fee of a new head, and makes the cheapest fifth floating.
func (m *priceModel) head(baseFee *big.Int) {
	m.baseFee = new(big.Int)
	if baseFee != nil {
		m.baseFee.Set(baseFee)
	}
	txs := slices.Collect(maps.Values(m.txs))
	slices.SortFunc(txs, func(a, b *types.Transaction) int {
		switch {
		case m.less(a, b):
			return -1
		case m.less(b, a):
			return 1
		}
		return 0
	})
	floating := len(txs) * floatingRatio / (urgentRatio + floatingRatio)
	for i, tx := range txs {
		m.sets[tx.Hash()] = urgentSet
		if i < floating {
			m.sets[tx.Hash()] = floatingSet
		}
	}
}

func (m *priceModel) count(set uint8) int {
	n := 0
	for _, s := range m.sets {
		if s == set {
			n++
		}
	}
	return n
}

func (m *priceModel) cheapest(set uint8, less func(a, b *types.Transaction) bool) *types.Transaction {
	var cheapest *types.Transaction
	for hash, s := range m.sets {
		if s == set && (cheapest == nil || less(m.txs[hash], cheapest)) {
			cheapest = m.txs[hash]
		}
	}
	return cheapest
}

// underpriced reports whether tx is no dearer than the cheapest transaction of
// each set that isn't empty, by the set's own order.
func (m *priceModel) underpriced(tx *types.Transaction) bool {
	u, f := m.cheapest(urgentSet, m.less), m.cheapest(floatingSet, m.lessByFee)
	if u == nil && f == nil {
		return false
	}
	if u != nil && m.cmp(u, tx) < 0 {
		return false
	}
	return f == nil || m.cmpByFee(f, tx) >= 0
}

// discard frees slots as Discard does, holding its victims out of the sets, or
// puts them back into the urgent set if they are too few.
func (m *priceModel) discard(slots int) ([]*types.Transaction, bool) {
	var drop []*types.Transaction
	for slots > 0 {
		if m.count(urgentSet)*floatingRatio > m.count(floatingSet)*urgentRatio {
			m.sets[m.cheapest(urgentSet, m.less).Hash()] = floatingSet
			continue
		}
		tx := m.cheapest(floatingSet, m.lessByFee)
		if tx == nil {
			break
		}
		delete(m.sets, tx.Hash())
		drop = append(drop, tx)
		slots -= numSlots(tx)
	}
	if slots > 0 {
		for _, tx := range drop {
			m.sets[tx.Hash()] = urgentSet
		}
		return nil, false
	}
	return drop, true
}

// TestPricedListModel runs the price list against its policy written plainly
// (priceModel) through a pool's life: base fees rising and falling through the
// kinks, to zero and to the uint256 limit; arrivals at the prices of others, in
// one slot or two; discards that fail, that are taken back and that succeed;
// transactions leaving the pool wherever they sit; and a clear.
func TestPricedListModel(t *testing.T) {
	for seed := int64(1); seed <= 4; seed++ {
		var (
			rng = rand.New(rand.NewSource(seed))
			all = newLookup()
			l   = newPricedList(all)
			m   = &priceModel{txs: make(map[common.Hash]*types.Transaction), sets: make(map[common.Hash]uint8)}
		)
		add := func(tx *types.Transaction) {
			if all.Get(tx.Hash()) != nil {
				return // randomPricedTxs can make the same transaction twice
			}
			all.Add(tx)
			l.Put(tx)
			m.add(tx)
		}
		arrive := func(n int) {
			for _, tx := range randomPricedTxs(rng, n) {
				add(tx)
				twin := &types.DynamicFeeTx{Nonce: tx.Nonce(), GasFeeCap: tx.GasFeeCap(), GasTipCap: tx.GasTipCap(), Gas: 21001}
				switch rng.Intn(6) {
				case 0: // the same price at another nonce
					twin.Nonce += 10
				case 1: // the same price and nonce
				case 2: // the same price at another nonce, in two slots
					twin.Nonce, twin.Data = twin.Nonce+20, make([]byte, txSlotSize)
				default:
					continue
				}
				add(types.NewTx(twin))
			}
		}
		check := func(step string) {
			t.Helper()
			if err := checkPricedList(l); err != nil {
				t.Fatalf("seed %d, %s: %v", seed, step, err)
			}
			if len(l.entries) != len(m.sets) {
				t.Fatalf("seed %d, %s: %d transactions listed, %d in the model", seed, step, len(l.entries), len(m.sets))
			}
			for hash, set := range m.sets {
				if e := l.entries[hash]; e == nil || e.set != set {
					t.Fatalf("seed %d, %s: transaction %x in the wrong set", seed, step, hash)
				}
			}
			// Admission of new prices, and of the price of each set's cheapest
			candidates := randomPricedTxs(rng, 10)
			for _, e := range []*pricedEntry{l.cheapestUrgent(), l.evict.top()} {
				if e != nil {
					candidates = append(candidates, types.NewTx(&types.DynamicFeeTx{Nonce: 99, GasFeeCap: e.tx.GasFeeCap(), GasTipCap: e.tx.GasTipCap(), Gas: 21000}))
				}
			}
			for _, tx := range candidates {
				if l.Underpriced(tx) != m.underpriced(tx) {
					t.Fatalf("seed %d, %s: admission at fee cap %v, tip cap %v differs", seed, step, tx.GasFeeCap(), tx.GasTipCap())
				}
			}
		}
		discard := func(step string, slots int) types.Transactions {
			t.Helper()
			drop, ok := l.Discard(slots)
			want, wantOk := m.discard(slots)
			if ok != wantOk || !slices.Equal(drop, want) {
				t.Fatalf("seed %d, %s: freeing %d slots dropped %d transactions (%v), want %d (%v)", seed, step, slots, len(drop), ok, len(want), wantOk)
			}
			return drop
		}
		leave := func(drop types.Transactions) {
			for _, tx := range drop {
				all.Remove(tx.Hash())
				m.remove(tx.Hash())
			}
		}
		arrive(200)
		check("arrivals before the first head")
		leave(discard("a discard before the first head", 3))
		check("a discard before the first head")

		maxFee := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
		fees := []*big.Int{big.NewInt(0), big.NewInt(3), big.NewInt(4), big.NewInt(7), big.NewInt(2), nil, big.NewInt(12),
			big.NewInt(20), new(big.Int).Lsh(big.NewInt(1), 64), maxFee, big.NewInt(5), big.NewInt(6), big.NewInt(5)}
		for i, fee := range fees {
			step := fmt.Sprintf("head %d (base fee %v)", i, fee)
			l.SetBaseFee(fee)
			m.head(fee)
			check(step)
			if err := checkCheapestFifth(l); err != nil {
				t.Fatalf("seed %d, %s: %v", seed, step, err)
			}
			arrive(20)
			check(step + ", arrivals")

			discard(step+", a failed discard", all.Slots()+3)
			check(step + ", a failed discard")

			// Victims put back, as for a gapped arrival that would evict a pending transaction
			for _, tx := range discard(step+", a discard taken back", 2) {
				l.Put(tx)
				m.sets[tx.Hash()] = urgentSet
			}
			check(step + ", a discard taken back")

			leave(discard(step+", a discard", 4))
			check(step + ", a discard")

			// Transactions leave the pool wherever they sit, and on every third
			// step half of the urgent ones, so that the floating set holds more
			// than a fifth at the next head
			for _, hash := range slices.SortedFunc(maps.Keys(m.txs), common.Hash.Cmp) {
				odds := 6
				if i%3 == 2 && m.sets[hash] == urgentSet {
					odds = 2
				}
				if rng.Intn(odds) == 0 {
					all.Remove(hash)
					m.remove(hash)
				}
			}
			check(step + ", removals")
		}
		all.Clear()
		l.Reheap()
		m.txs, m.sets = make(map[common.Hash]*types.Transaction), make(map[common.Hash]uint8)
		check("cleared")
		arrive(50)
		l.SetBaseFee(big.NewInt(6))
		m.head(big.NewInt(6))
		check("refilled")
	}
}

// TestPricedListBudget checks that a new head makes its moves within its
// budget, the kinks it crosses and the swaps across the cheapest fifth sharing
// it, and that the list rebuilt past the budget is right.
func TestPricedListBudget(t *testing.T) {
	const q = 40 // a fifth of the transactions
	var (
		all    *lookup
		l      *pricedList
		budget = headBudget(5 * q)
	)
	if budget < 2 || budget/2+1 > q {
		t.Fatalf("a budget of %d moves doesn't fit the test's %d transactions", budget, 5*q)
	}
	add := func(nonce uint64, feeCap, tipCap int64) {
		tx := types.NewTx(&types.DynamicFeeTx{Nonce: nonce, GasFeeCap: big.NewInt(feeCap), GasTipCap: big.NewInt(tipCap), Gas: 21000})
		all.Add(tx)
		l.Put(tx)
	}
	check := func(name string) {
		t.Helper()
		if err := checkPricedList(l); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := checkCheapestFifth(l); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	head := func(name string, baseFee int64, moves int) {
		t.Helper()
		budget := headBudget(len(l.entries))
		done := l.update(big.NewInt(baseFee))
		if done != (moves <= budget) {
			t.Errorf("%s, %d moves with a budget of %d: done %v", name, moves, budget, done)
		}
		if !done {
			l.rebuild()
		}
		check(name)
	}
	for _, c := range []struct{ swaps, crossings int }{{0, 0}, {budget / 2, budget % 2}, {budget/2 + 1, 0}, {budget / 2, 1 + budget%2}} {
		all = newLookup()
		l = newPricedList(all)
		for i := range int64(q) {
			// Bound by the tip cap at both base fees: the cheapest fifth at 10,000
			add(0, 1_000_000+i, 1_000+i)
			// Bound by the fee cap: effective tips 10,000+i and then i for the
			// first swaps, 20,000+i and then 10,000+i for the rest
			if i < int64(c.swaps) {
				add(1, 20_000+i, 20_000+i)
			} else {
				add(1, 30_000+i, 30_000+i)
			}
			// Dear at both base fees, the first crossings with their kinks
			// between them
			for j := range int64(3) {
				feeCap, tipCap := 1_000_000+3*i+j, 100_000+3*i+j
				if 3*i+j < int64(c.crossings) {
					tipCap = feeCap - 15_000
				}
				add(2, feeCap, tipCap)
			}
		}
		name := fmt.Sprintf("%d swaps and %d kinks crossed", c.swaps, c.crossings)
		l.SetBaseFee(big.NewInt(10_000))

		// The list is partitioned at this base fee, so a second head at the same
		// base fee moves and rebuilds nothing: it makes no comparisons in the kink
		// heaps
		compared := 0
		for _, h := range l.kinks {
			less := h.less
			h.less = func(a, b *pricedEntry) bool { compared++; return less(a, b) }
		}
		l.SetBaseFee(big.NewInt(10_000))
		if compared != 0 {
			t.Fatalf("%s: a head at the same base fee compared %d kinks", name, compared)
		}
		head(name, 20_000, c.crossings+2*c.swaps)
		for _, e := range l.entries {
			floating := (e.nonce == 1 && e.fee.Uint64() < 30_000) || (e.nonce == 0 && e.tip.Uint64() < uint64(1_000+q-c.swaps))
			if floating != (e.set == floatingSet) {
				t.Fatalf("%s: transaction of nonce %d, fee cap %v in set %d", name, e.nonce, &e.fee, e.set)
			}
		}
	}
	// A head that crosses more kinks than the budget stops moving there
	all = newLookup()
	l = newPricedList(all)
	for i := range int64(5 * q) {
		add(0, 400*q+i, 300*q-i) // kinks 100q+2i, between the two base fees
	}
	l.SetBaseFee(big.NewInt(50 * q))
	if l.update(big.NewInt(600 * q)) {
		t.Fatalf("%d kinks crossed with a budget of %d moves: done", 5*q, budget)
	}
	moved := 0
	for _, e := range l.entries {
		if e.group == feeBound {
			moved++
		}
	}
	if moved != budget {
		t.Errorf("%d kinks crossed with a budget of %d moves: %d moved", 5*q, budget, moved)
	}
	l.rebuild()
	check("every kink crossed")

	// A head after a failed discard put every transaction back in the urgent
	// set, which takes a fifth of them to refill the floating set
	all = newLookup()
	l = newPricedList(all)
	for i := range int64(1000) {
		add(0, 1_000_000+i, 1_000+i)
	}
	l.SetBaseFee(big.NewInt(10_000))
	if _, ok := l.Discard(all.Slots() + 1); ok {
		t.Fatal("a discard of more slots than the pool has succeeded")
	}
	if l.update(big.NewInt(10_000)) || l.counts[floatingSet] != 0 {
		t.Fatalf("refilling a fifth of 1000 transactions with a budget of %d moves: %d moved", headBudget(1000), l.counts[floatingSet])
	}
	l.rebuild()
	check("an emptied floating set")

	// A head on an empty list
	l = newPricedList(newLookup())
	l.SetBaseFee(big.NewInt(10_000))
	if l.baseFee.Uint64() != 10_000 {
		t.Fatalf("a head on an empty list left the base fee at %v", l.baseFee)
	}
}

// TestSelectCheapest checks the selection against a sort, with duplicates, and
// with all entries but the last three the same, which leaves those three to the
// sort that ends a selection run out of depth.
func TestSelectCheapest(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	less := func(a, b *pricedEntry) bool { return a.nonce < b.nonce }
	for _, n := range []int{0, 1, 2, 3, 10, 100, 1000} {
		for _, k := range []int{0, 1, n / 5, n / 2, n - 1, n} {
			es := make([]*pricedEntry, n)
			for i := range es {
				es[i] = &pricedEntry{nonce: uint64(rng.Intn(n/3 + 1))}
			}
			if n == 1000 && k == n-1 {
				for _, e := range es {
					e.nonce = 0
				}
				es[n-3].nonce, es[n-2].nonce, es[n-1].nonce = 3, 1, 2
			}
			sorted := slices.Clone(es)
			slices.SortFunc(sorted, func(a, b *pricedEntry) int { return cmp.Compare(a.nonce, b.nonce) })
			selectCheapest(es, k, less)
			if k <= 0 || k >= n {
				continue
			}
			for _, e := range es[:k] {
				if e.nonce > sorted[k-1].nonce {
					t.Fatalf("n %d, k %d: %d among the cheapest, the k-th is %d", n, k, e.nonce, sorted[k-1].nonce)
				}
			}
			for _, e := range es[k:] {
				if e.nonce < sorted[k-1].nonce {
					t.Fatalf("n %d, k %d: %d left out, the k-th is %d", n, k, e.nonce, sorted[k-1].nonce)
				}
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
				l.baseFee = uint256.NewInt(baseFee)
				b.ReportAllocs()
				for b.Loop() {
					l.Reheap()
				}
			})
		}
	}
}

// BenchmarkNewHead updates the price list for new heads in a full pool of the
// default size and in one ten times as large. At each head the oldest twentieth
// of the transactions leave the pool and the base fee alternates between two
// values 3.4% or 12.5% apart; as many transactions arrive between heads,
// outside the timing. Three quarters of the transactions have their tip cap at
// their fee cap, the rest tips well below their caps; in the crossing case
// every kink lies between the two base fees, so every head runs out of its
// budget and rebuilds the list.
func BenchmarkNewHead(b *testing.B) {
	const baseFee = 20_000_000_000
	full := int(DefaultConfig.GlobalSlots + DefaultConfig.GlobalQueue)
	for _, n := range []int{full, 10 * full} {
		for _, c := range []struct {
			name     string
			move     int64 // per mille
			crossing bool
		}{{"3.4%", 34, false}, {"12.5%", 125, false}, {"crossing", 125, true}} {
			b.Run(fmt.Sprintf("%d/%s", n, c.name), func(b *testing.B) {
				var (
					rng   = rand.New(rand.NewSource(1))
					leave = n / 20
					txs   = make([]*types.Transaction, n+leave) // a ring: the pool holds n of them, from the oldest
					all   = newLookup()
					l     = newPricedList(all)
				)
				for i := range txs {
					feeCap := baseFee/2 + rng.Int63n(3*baseFee)
					tipCap := feeCap
					switch {
					case c.crossing:
						feeCap = 3 * baseFee
						tipCap = feeCap - baseFee - 1 - rng.Int63n(baseFee*c.move/1000-1)
					case rng.Intn(4) == 0:
						tipCap = rng.Int63n(baseFee / 4)
					}
					txs[i] = types.NewTx(&types.DynamicFeeTx{Nonce: uint64(rng.Intn(16)), GasFeeCap: big.NewInt(feeCap), GasTipCap: big.NewInt(tipCap), Gas: 21000})
					if i < n {
						all.Add(txs[i])
						l.Put(txs[i])
					}
				}
				fees := []*big.Int{big.NewInt(baseFee), big.NewInt(baseFee * (1000 + c.move) / 1000)}
				l.SetBaseFee(fees[0])
				b.ReportAllocs()
				for i := 1; b.Loop(); i++ {
					oldest := (i - 1) * leave
					for j := range leave {
						all.Remove(txs[(oldest+j)%len(txs)].Hash())
					}
					l.SetBaseFee(fees[i%2])

					b.StopTimer()
					for j := range leave {
						tx := txs[(oldest+n+j)%len(txs)]
						all.Add(tx)
						l.Put(tx)
					}
					b.StartTimer()
				}
			})
		}
	}
}
