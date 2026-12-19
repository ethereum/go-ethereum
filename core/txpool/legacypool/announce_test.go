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
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"math/rand"
	"reflect"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// announceTx names a transaction of an announcement test: the index of its
// account, its nonce and its fee cap. The tip equals the fee cap.
type announceTx struct {
	from   int
	nonce  uint64
	feecap int64
}

func (tx announceTx) String() string {
	return fmt.Sprintf("%d:%d@%d", tx.from, tx.nonce, tx.feecap)
}

// announceStep is one step of an announcement test: a new head, or a batch of
// transactions offered to the pool, and what the pool announces and withholds.
type announceStep struct {
	basefee  int64          // If set, a head arrives with this base fee
	gas      headGas        // How much gas that head used
	nonces   map[int]uint64 // Account nonces the new head brings
	balances map[int]uint64 // Account balances the new head brings
	add      []announceTx   // Transactions offered to the pool, in this order
	announce []announceTx   // Transactions the step announces, if announcements are delayed
	withheld []announceTx   // Pending transactions that are withheld after the step
}

// headGas is how much gas a test's head used, which sets its child's base fee.
type headGas int

const (
	atTarget headGas = iota // Its gas target: its child pays the same base fee
	full                    // All its gas: its child pays an eighth more
	empty                   // None: its child pays an eighth less
)

// announceTest is a pool with a handful of funded accounts, to run the steps
// of an announcement test on.
type announceTest struct {
	t      *testing.T
	pool   *LegacyPool
	keys   []*ecdsa.PrivateKey
	legacy bool                       // Whether to offer legacy transactions instead of dynamic fee ones
	names  map[common.Hash]announceTx // The transactions offered so far, by hash
	number uint64                     // Number of the last head

	pending   chan core.NewTxsEvent // Events of the transactions that became pending
	announced chan core.NewTxsEvent // Events of the transactions to announce
}

func newAnnounceTest(t *testing.T, config *params.ChainConfig, poolConfig Config) *announceTest {
	return newAnnounceTestOn(t, config, poolConfig, nil)
}

// newAnnounceTestOn starts the pool on the given head, or on the chain's if nil.
func newAnnounceTestOn(t *testing.T, config *params.ChainConfig, poolConfig Config, head *types.Header) *announceTest {
	statedb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	blockchain := newTestBlockChain(config, 10000000, statedb, new(event.Feed))
	if head == nil {
		head = blockchain.CurrentBlock()
	}
	pool := New(poolConfig, blockchain)
	if err := pool.Init(poolConfig.PriceLimit, head, newReserver()); err != nil {
		t.Fatalf("failed to init the pool: %v", err)
	}
	<-pool.initDoneCh

	test := &announceTest{
		t:         t,
		pool:      pool,
		legacy:    !config.IsLondon(common.Big0),
		names:     make(map[common.Hash]announceTx),
		pending:   make(chan core.NewTxsEvent, 64),
		announced: make(chan core.NewTxsEvent, 64),
	}
	subs := []event.Subscription{
		pool.SubscribeTransactions(test.pending, true),
		pool.SubscribeTransactions(test.announced, false),
	}
	t.Cleanup(func() {
		for _, sub := range subs {
			sub.Unsubscribe()
		}
		pool.Close()
	})

	for i := 0; i < 8; i++ {
		key, _ := crypto.GenerateKey()
		testAddBalance(pool, crypto.PubkeyToAddress(key.PublicKey), big.NewInt(1000000000000))
		test.keys = append(test.keys, key)
	}
	return test
}

// head moves the pool to a new head, after which the base fee is the given one
// and the accounts have the given nonces and balances.
func (test *announceTest) head(basefee int64, nonces, balances map[int]uint64) {
	test.headWith(basefee, atTarget, nonces, balances)
}

// headWith is head, with the head's gas use given.
func (test *announceTest) headWith(basefee int64, gas headGas, nonces, balances map[int]uint64) {
	for from, nonce := range nonces {
		testSetNonce(test.pool, crypto.PubkeyToAddress(test.keys[from].PublicKey), nonce)
	}
	for from, balance := range balances {
		test.pool.mu.Lock()
		test.pool.currentState.SetBalance(crypto.PubkeyToAddress(test.keys[from].PublicKey), uint256.NewInt(balance), tracing.BalanceChangeUnspecified)
		test.pool.mu.Unlock()
	}
	test.number++
	header := &types.Header{
		Number:     new(big.Int).SetUint64(test.number),
		Difficulty: common.Big0,
		GasLimit:   test.pool.currentHead.Load().GasLimit,
	}
	if !test.legacy {
		switch gas {
		case atTarget:
			header.GasUsed = header.GasLimit / params.DefaultElasticityMultiplier
		case full:
			header.GasUsed = header.GasLimit
		}
		header.BaseFee = big.NewInt(basefee)
	}
	<-test.pool.requestReset(nil, header)
}

// add offers a batch of transactions to the pool, and waits until the pool has
// promoted what it could of them.
func (test *announceTest) add(batch []announceTx) {
	txs := make([]*types.Transaction, len(batch))
	for i, name := range batch {
		fee := big.NewInt(name.feecap)
		if test.legacy {
			txs[i] = pricedTransaction(name.nonce, 100000, fee, test.keys[name.from])
		} else {
			txs[i] = dynamicFeeTx(name.nonce, 100000, fee, fee, test.keys[name.from])
		}
		test.names[txs[i].Hash()] = name
	}
	for i, err := range test.pool.addRemotesSync(txs) {
		if err != nil {
			test.t.Fatalf("failed to add transaction %v: %v", batch[i], err)
		}
	}
}

// withheld returns the names of the transactions the pool withholds, sorted.
func (test *announceTest) withheld() []announceTx {
	test.pool.mu.RLock()
	defer test.pool.mu.RUnlock()

	var names []announceTx
	for hash, since := range test.pool.all.unannounced {
		if since.IsZero() {
			test.t.Errorf("transaction %v was not looked at", test.names[hash])
		}
		names = append(names, test.names[hash])
	}
	sortAnnounceTxs(names)
	return names
}

// events returns the names of the transactions in the events waiting on a
// channel, sorted, after checking that those of an account come in nonce order.
func (test *announceTest) events(ch chan core.NewTxsEvent) []announceTx {
	var names []announceTx
	for {
		select {
		case ev := <-ch:
			last := make(map[int]uint64)
			for _, tx := range ev.Txs {
				name := test.names[tx.Hash()]
				if nonce, ok := last[name.from]; ok && nonce >= name.nonce {
					test.t.Errorf("transaction %v out of order in the event", name)
				}
				last[name.from] = name.nonce
				names = append(names, name)
			}
		default:
			sortAnnounceTxs(names)
			return names
		}
	}
}

// synced returns the names of the transactions the pool hands over for a peer
// that has just joined, sorted, and the number of all its pending ones.
func (test *announceTest) synced() ([]announceTx, int) {
	var names []announceTx
	pending, _ := test.pool.Pending(txpool.PendingFilter{OnlyAnnounced: true})
	for _, txs := range pending {
		for _, tx := range txs {
			names = append(names, test.names[tx.Hash])
		}
	}
	sortAnnounceTxs(names)
	_, all := test.pool.Pending(txpool.PendingFilter{})
	return names, all
}

func sortAnnounceTxs(names []announceTx) {
	slices.SortFunc(names, func(a, b announceTx) int {
		if a.from != b.from {
			return a.from - b.from
		}
		if a.nonce != b.nonce {
			return int(a.nonce) - int(b.nonce)
		}
		return int(a.feecap - b.feecap)
	})
}

// Tests which pending transactions are withheld, announced and released.
func TestDelayedAnnouncement(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		steps []announceStep
	}{
		{
			// At a base fee of 900 that the next block keeps, on the head or on
			// its parent, a fee cap under 900 can't be included
			name: "fee threshold",
			steps: []announceStep{
				{basefee: 900},
				{
					add:      []announceTx{{0, 0, 2000}, {1, 0, 900}, {2, 0, 899}, {3, 0, 800}, {4, 0, 1}},
					announce: []announceTx{{0, 0, 2000}, {1, 0, 900}},
					withheld: []announceTx{{2, 0, 899}, {3, 0, 800}, {4, 0, 1}},
				},
			},
		},
		{
			// After a full head at 800 the next block pays 900, but 800 if its
			// proposer reorgs the head out and builds on its parent
			name: "full head",
			steps: []announceStep{
				{basefee: 800, gas: full},
				{
					add:      []announceTx{{0, 0, 800}, {1, 0, 799}},
					announce: []announceTx{{0, 0, 800}},
					withheld: []announceTx{{1, 0, 799}},
				},
			},
		},
		{
			// After an empty head at 1000 the next block pays 875 on it, and
			// 1000 on its parent
			name: "empty head",
			steps: []announceStep{
				{basefee: 1000, gas: empty},
				{
					add:      []announceTx{{0, 0, 875}, {1, 0, 874}},
					announce: []announceTx{{0, 0, 875}},
					withheld: []announceTx{{1, 0, 874}},
				},
			},
		},
		{
			// A transaction behind a withheld one is withheld, whatever it pays
			name: "nonce order",
			steps: []announceStep{
				{basefee: 900},
				{
					add:      []announceTx{{0, 0, 900}, {0, 1, 700}, {0, 2, 900}, {0, 3, 100}, {0, 4, 900}},
					announce: []announceTx{{0, 0, 900}},
					withheld: []announceTx{{0, 1, 700}, {0, 2, 900}, {0, 3, 100}, {0, 4, 900}},
				},
				{
					add:      []announceTx{{0, 5, 5000}},
					withheld: []announceTx{{0, 1, 700}, {0, 2, 900}, {0, 3, 100}, {0, 4, 900}, {0, 5, 5000}},
				},
			},
		},
		{
			// Each head releases what came within reach, up to the account's next
			// transaction that didn't
			name: "release",
			steps: []announceStep{
				{basefee: 900},
				{
					add:      []announceTx{{0, 0, 900}, {0, 1, 700}, {0, 2, 900}, {0, 3, 100}, {0, 4, 900}, {1, 0, 100}},
					announce: []announceTx{{0, 0, 900}},
					withheld: []announceTx{{0, 1, 700}, {0, 2, 900}, {0, 3, 100}, {0, 4, 900}, {1, 0, 100}},
				},
				{
					basefee:  701, // 700 is still under the next block's base fee
					withheld: []announceTx{{0, 1, 700}, {0, 2, 900}, {0, 3, 100}, {0, 4, 900}, {1, 0, 100}},
				},
				{
					basefee:  700,
					announce: []announceTx{{0, 1, 700}, {0, 2, 900}},
					withheld: []announceTx{{0, 3, 100}, {0, 4, 900}, {1, 0, 100}},
				},
				{
					basefee:  100,
					announce: []announceTx{{0, 3, 100}, {0, 4, 900}, {1, 0, 100}},
					withheld: nil,
				},
			},
		},
		{
			// A rising base fee withholds again what it leaves out of reach, and
			// what follows it, and a falling one announces them again
			name: "rising base fee",
			steps: []announceStep{
				{basefee: 900},
				{
					add:      []announceTx{{0, 0, 900}, {0, 1, 900}},
					announce: []announceTx{{0, 0, 900}, {0, 1, 900}},
					withheld: nil,
				},
				{
					basefee:  2000,
					withheld: []announceTx{{0, 0, 900}, {0, 1, 900}},
				},
				{
					add:      []announceTx{{0, 2, 2000}, {0, 3, 1000}, {1, 0, 1000}},
					withheld: []announceTx{{0, 0, 900}, {0, 1, 900}, {0, 2, 2000}, {0, 3, 1000}, {1, 0, 1000}},
				},
				{
					basefee:  900,
					announce: []announceTx{{0, 0, 900}, {0, 1, 900}, {0, 2, 2000}, {0, 3, 1000}, {1, 0, 1000}},
					withheld: nil,
				},
			},
		},
		{
			// A replacement within reach is announcable at once, and so is what
			// the replaced transaction was holding back
			name: "replacement of a withheld transaction",
			steps: []announceStep{
				{basefee: 900},
				{
					add:      []announceTx{{0, 0, 100}, {0, 1, 900}, {0, 2, 100}, {0, 3, 900}},
					withheld: []announceTx{{0, 0, 100}, {0, 1, 900}, {0, 2, 100}, {0, 3, 900}},
				},
				{
					add:      []announceTx{{0, 0, 200}},
					withheld: []announceTx{{0, 0, 200}, {0, 1, 900}, {0, 2, 100}, {0, 3, 900}},
				},
				{
					add:      []announceTx{{0, 0, 900}},
					announce: []announceTx{{0, 0, 900}, {0, 1, 900}},
					withheld: []announceTx{{0, 2, 100}, {0, 3, 900}},
				},
			},
		},
		{
			// A replacement is judged as any new transaction: out of reach it is
			// withheld, also if the one it replaces had been announced
			name: "replacement of an announced transaction",
			steps: []announceStep{
				{basefee: 900},
				{
					add:      []announceTx{{0, 0, 900}, {0, 1, 900}},
					announce: []announceTx{{0, 0, 900}, {0, 1, 900}},
					withheld: nil,
				},
				{
					basefee:  2000,
					withheld: []announceTx{{0, 0, 900}, {0, 1, 900}},
				},
				{
					add:      []announceTx{{0, 0, 1000}},
					withheld: []announceTx{{0, 0, 1000}, {0, 1, 900}},
				},
				{
					add:      []announceTx{{0, 2, 2000}},
					withheld: []announceTx{{0, 0, 1000}, {0, 1, 900}, {0, 2, 2000}},
				},
				{
					basefee:  1000,
					announce: []announceTx{{0, 0, 1000}},
					withheld: []announceTx{{0, 1, 900}, {0, 2, 2000}},
				},
			},
		},
		{
			// Withheld transactions that leave the pending set are forgotten:
			// included ones, unpayable ones, and those moved back to the queue
			// behind the gap an unpayable one leaves
			name: "removal",
			steps: []announceStep{
				{basefee: 900},
				{
					add: []announceTx{
						{0, 0, 100}, {0, 1, 100}, {0, 2, 100},
						{1, 0, 900}, {1, 1, 100},
						{2, 0, 100}, {2, 1, 900}, {2, 2, 100},
					},
					announce: []announceTx{{1, 0, 900}},
					withheld: []announceTx{
						{0, 0, 100}, {0, 1, 100}, {0, 2, 100},
						{1, 1, 100},
						{2, 0, 100}, {2, 1, 900}, {2, 2, 100},
					},
				},
				{
					basefee:  900,
					nonces:   map[int]uint64{0: 2, 1: 1},
					withheld: []announceTx{{0, 2, 100}, {1, 1, 100}, {2, 0, 100}, {2, 1, 900}, {2, 2, 100}},
				},
				{
					basefee:  900,
					balances: map[int]uint64{2: 50000000}, // 100000 gas at 900 is out of funds
					withheld: []announceTx{{0, 2, 100}, {1, 1, 100}, {2, 0, 100}},
				},
				{
					basefee:  900,
					nonces:   map[int]uint64{0: 4, 1: 3},
					withheld: []announceTx{{2, 0, 100}},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runAnnounceTest(t, eip1559Config, testTxPoolConfig, tt.steps)
		})
	}
}

// run executes the steps of an announcement test, checking after each what the
// pool announces and withholds.
func (test *announceTest) run(steps []announceStep) {
	var announced []announceTx // Everything announced so far

	for i, step := range steps {
		if step.basefee != 0 {
			test.headWith(step.basefee, step.gas, step.nonces, step.balances)
		}
		if len(step.add) > 0 {
			test.add(step.add)
		}
		// Every transaction of these tests becomes pending as it is added, and
		// a pool without delay announces it then.
		added := slices.Clone(step.add)
		sortAnnounceTxs(added)
		if have := test.events(test.pending); !slices.Equal(have, added) {
			test.t.Errorf("step %d: pending event mismatch: have %v, want %v", i, have, added)
		}
		want := added
		if test.pool.config.DelayAnnounce {
			want = slices.Clone(step.announce)
			sortAnnounceTxs(want)
		}
		have := test.events(test.announced)
		if !slices.Equal(have, want) {
			test.t.Errorf("step %d: announcement mismatch: have %v, want %v", i, have, want)
		}
		announced = append(announced, have...)

		// The marks are kept only if the pool acts on them
		want = nil
		if test.pool.config.DelayAnnounce {
			want = slices.Clone(step.withheld)
			sortAnnounceTxs(want)
		}
		withheld := test.withheld()
		if !slices.Equal(withheld, want) {
			test.t.Errorf("step %d: withheld mismatch: have %v, want %v", i, withheld, want)
		}
		// A peer that joins now is told of all that is pending, or with delay,
		// of an account's transactions up to the first withheld one: of all
		// that isn't withheld, as what follows a withheld one is withheld too.
		// Those were all announced.
		synced, pending := test.synced()
		if !test.pool.config.DelayAnnounce {
			if len(synced) != pending {
				test.t.Errorf("step %d: peer sync mismatch: have %d transactions, want %d", i, len(synced), pending)
			}
		} else {
			if len(synced)+len(withheld) != pending {
				test.t.Errorf("step %d: peer sync mismatch: have %d transactions, want %d", i, len(synced), pending-len(withheld))
			}
			for _, name := range synced {
				if slices.Contains(withheld, name) {
					test.t.Errorf("step %d: withheld transaction %v handed over for a new peer", i, name)
				}
				if !slices.Contains(announced, name) {
					test.t.Errorf("step %d: transaction %v handed over for a new peer was never announced", i, name)
				}
			}
		}
		test.checkWithheld(fmt.Sprintf("step %d", i), withheld)
		if err := validatePoolInternals(test.pool); err != nil {
			test.t.Fatalf("step %d: pool internal state corrupted: %v", i, err)
		}
	}
}

// checkWithheld checks what the pool tells of each transaction offered so far:
// its status, and for a pending one, withheld if it is one of the given ones,
// for its fee cap with the next block's lowest base fee if the fee cap is out
// of reach, and blocked by an earlier one otherwise.
func (test *announceTest) checkWithheld(step string, withheld []announceTx) {
	test.t.Helper()
	for hash, name := range test.names {
		var (
			status = test.pool.Status(hash)
			want   = txpool.NotWithheld
			fees   []txpool.Fees
		)
		haveStatus, have, haveFees := test.pool.Withheld(hash)
		if haveStatus != status {
			test.t.Errorf("%s: transaction %v has status %d, want %d", step, name, haveStatus, status)
		}
		if status == txpool.TxStatusPending && slices.Contains(withheld, name) {
			test.pool.mu.RLock()
			reach := test.pool.withinReach(test.pool.all.Get(hash))
			test.pool.mu.RUnlock()

			want = txpool.WithheldBlocked
			if !reach {
				want = txpool.WithheldLowFee
				fees = []txpool.Fees{{BaseFee: txpool.LowestBaseFee(test.pool.chainconfig, test.pool.currentHead.Load(), announceHeadstart)}}
			}
		}
		if have != want {
			test.t.Errorf("%s: transaction %v withheld as %d, want %d", step, name, have, want)
		}
		if !reflect.DeepEqual(haveFees, fees) {
			test.t.Errorf("%s: transaction %v must reach fees %v, want %v", step, name, haveFees, fees)
		}
	}
}

// runAnnounceTest runs the steps with announcements delayed and not.
func runAnnounceTest(t *testing.T, config *params.ChainConfig, poolConfig Config, steps []announceStep) {
	for _, delay := range []bool{false, true} {
		poolConfig.DelayAnnounce = delay
		newAnnounceTest(t, config, poolConfig).run(steps)
	}
}

// Tests that the pool tells a replacement it hasn't reviewed yet as waiting for
// the review, and a later one of its sender as blocked by it, and that the
// review announces both.
func TestDelayedAnnouncementReview(t *testing.T) {
	t.Parallel()

	config := testTxPoolConfig
	config.DelayAnnounce = true
	test := newAnnounceTest(t, eip1559Config, config)
	test.head(900, nil, nil)
	test.add([]announceTx{{0, 0, 2000}, {0, 1, 2000}, {1, 0, 1}})

	var lowfee common.Hash
	for hash, name := range test.names {
		if name == (announceTx{1, 0, 1}) {
			lowfee = hash
		}
	}
	// Replace as the pool does, which queues the review for later
	replace := func(nonce uint64) common.Hash {
		tx := dynamicFeeTx(nonce, 100000, big.NewInt(3000), big.NewInt(3000), test.keys[0])
		test.pool.mu.Lock()
		replaced, err := test.pool.add(tx)
		test.pool.mu.Unlock()
		if err != nil || !replaced {
			t.Fatalf("failed to replace nonce %d: replaced %v, %v", nonce, replaced, err)
		}
		return tx.Hash()
	}
	check := func(step string, want map[common.Hash]txpool.Withholding) {
		t.Helper()
		for hash, want := range want {
			if status, have, _ := test.pool.Withheld(hash); status != txpool.TxStatusPending || have != want {
				t.Errorf("%s: transaction %x has status %d, withheld as %d, want pending, %d", step, hash[:4], status, have, want)
			}
		}
	}
	check("added", map[common.Hash]txpool.Withholding{lowfee: txpool.WithheldLowFee})

	second := replace(1)
	check("second replaced", map[common.Hash]txpool.Withholding{second: txpool.WithheldReview})

	first := replace(0)
	check("both replaced", map[common.Hash]txpool.Withholding{first: txpool.WithheldReview, second: txpool.WithheldBlocked})

	<-test.pool.requestPromoteExecutables(newAccountSet(test.pool.signer, crypto.PubkeyToAddress(test.keys[0].PublicKey)))
	check("reviewed", map[common.Hash]txpool.Withholding{first: txpool.NotWithheld, second: txpool.NotWithheld, lowfee: txpool.WithheldLowFee})
}

// Tests that nothing is withheld on a chain without a base fee.
func TestDelayedAnnouncementNoBaseFee(t *testing.T) {
	t.Parallel()

	config := *params.TestChainConfig
	config.LondonBlock = nil

	runAnnounceTest(t, &config, testTxPoolConfig, []announceStep{
		{basefee: 900},
		{
			add:      []announceTx{{0, 0, 900}, {0, 1, 1}, {0, 2, 900}, {1, 0, 1}},
			announce: []announceTx{{0, 0, 900}, {0, 1, 1}, {0, 2, 900}, {1, 0, 1}},
			withheld: nil,
		},
		{
			basefee:  900,
			withheld: nil,
		},
	})
}

// Tests the gauges a head sets: withheld by cause and announced add up to the
// pending set. Not parallel, as the gauges are global.
func TestDelayedAnnouncementGauges(t *testing.T) {
	config := testTxPoolConfig
	config.DelayAnnounce = true

	test := newAnnounceTest(t, eip1559Config, config)
	check := func(step string, lowfee, blocked, announced int64) {
		t.Helper()
		if have := withheldLowFeeGauge.Snapshot().Value(); have != lowfee {
			t.Errorf("%s: low fee gauge mismatch: have %d, want %d", step, have, lowfee)
		}
		if have := withheldBlockedGauge.Snapshot().Value(); have != blocked {
			t.Errorf("%s: blocked gauge mismatch: have %d, want %d", step, have, blocked)
		}
		if have := announcedGauge.Snapshot().Value(); have != announced {
			t.Errorf("%s: announced gauge mismatch: have %d, want %d", step, have, announced)
		}
	}
	test.head(900, nil, nil)
	test.add([]announceTx{{0, 0, 900}, {0, 1, 100}, {0, 2, 900}, {1, 0, 100}, {2, 0, 1000}})

	test.head(900, nil, nil)
	check("first head", 2, 1, 2)
	test.head(100, nil, nil)
	check("base fee fallen", 0, 0, 5)
	test.head(900, nil, nil)
	check("base fee risen again", 2, 1, 2)
}

// Tests that transactions evicted from a full pool are no longer tracked as
// withheld.
func TestDelayedAnnouncementEviction(t *testing.T) {
	t.Parallel()

	config := testTxPoolConfig
	config.GlobalSlots = 3
	config.GlobalQueue = 1
	config.AccountSlots = 1

	runAnnounceTest(t, eip1559Config, config, []announceStep{
		{basefee: 900},
		{
			add:      []announceTx{{3, 0, 900}, {3, 1, 100}, {0, 0, 100}},
			announce: []announceTx{{3, 0, 900}},
			withheld: []announceTx{{0, 0, 100}, {3, 1, 100}},
		},
		{
			// Over the pending limit, the account over its allowance loses its
			// last transaction
			add:      []announceTx{{1, 0, 200}},
			withheld: []announceTx{{0, 0, 100}, {1, 0, 200}},
		},
		{
			add:      []announceTx{{2, 0, 300}},
			withheld: []announceTx{{0, 0, 100}, {1, 0, 200}, {2, 0, 300}},
		},
		{
			// The pool is full, the cheapest makes room
			add:      []announceTx{{4, 0, 400}},
			withheld: []announceTx{{1, 0, 200}, {2, 0, 300}, {4, 0, 400}},
		},
	})
}

// Tests the announcement marks on a small pool under a random load of new
// transactions, replacements, gapped ones and heads that move the base fee
// and the accounts' nonces, so that the pool evicts, truncates and demotes
// along the way. After every step:
//   - a pending transaction is withheld exactly when its own fee cap is out of
//     reach or the transaction before it is withheld;
//   - a pending transaction that is not withheld was announced;
//   - what the step announced is pending, and not withheld.
func TestDelayedAnnouncementRandom(t *testing.T) {
	t.Parallel()

	config := testTxPoolConfig
	config.GlobalSlots = 24
	config.GlobalQueue = 8
	config.AccountSlots = 4

	for _, delay := range []bool{false, true} {
		config.DelayAnnounce = delay

		var (
			test      = newAnnounceTest(t, eip1559Config, config)
			rnd       = rand.New(rand.NewSource(1))
			basefee   = int64(1000)
			nonces    = make(map[int]uint64)       // Account nonces at the head
			announced = make(map[common.Hash]bool) // Transactions announced so far
			withheld  = make(map[common.Hash]bool) // Transactions seen withheld so far
			released  int                          // Number of withheld transactions announced later
		)
		test.head(basefee, nil, nil)

		for step := 0; step < 3000; step++ {
			if rnd.Intn(8) == 0 {
				// A new head: the base fee moves by up to an eighth, and some
				// accounts get pending transactions included
				basefee = max(100, basefee+basefee*int64(rnd.Intn(251)-125)/1000)
				advance := make(map[int]uint64)
				for from, key := range test.keys {
					if next := test.pool.Nonce(crypto.PubkeyToAddress(key.PublicKey)); rnd.Intn(4) == 0 && nonces[from] < next {
						nonces[from] += min(next-nonces[from], uint64(1+rnd.Intn(2)))
						advance[from] = nonces[from]
					}
				}
				test.head(basefee, advance, nil)
			} else {
				// A transaction: mostly the account's next one, sometimes a
				// replacement or one that leaves a gap, priced around the base fee
				var (
					from            = rnd.Intn(len(test.keys))
					addr            = crypto.PubkeyToAddress(test.keys[from].PublicKey)
					nonce           = test.pool.Nonce(addr)
					fee             = basefee * int64(40+rnd.Intn(100)) / 100
					pending, queued = test.pool.ContentFrom(addr)
				)
				switch kind := rnd.Intn(10); {
				case kind < 2 && len(pending)+len(queued) > 0:
					old := append(pending, queued...)[rnd.Intn(len(pending)+len(queued))]
					nonce = old.Nonce()
					fee = max(fee, old.GasFeeCap().Int64()*int64(105+rnd.Intn(100))/100+1)
				case kind == 2:
					nonce += uint64(1 + rnd.Intn(2))
				}
				tx := dynamicFeeTx(nonce, 100000, big.NewInt(fee), big.NewInt(fee), test.keys[from])
				test.names[tx.Hash()] = announceTx{from, nonce, fee}
				test.pool.addRemoteSync(tx)
			}
			// Collect what the step announced
			var fresh []common.Hash
			for more := true; more; {
				select {
				case ev := <-test.announced:
					for _, tx := range ev.Txs {
						fresh = append(fresh, tx.Hash())
					}
				case <-test.pending:
				default:
					more = false
				}
			}
			for _, hash := range fresh {
				announced[hash] = true
				if withheld[hash] {
					released++
				}
			}
			if err := validatePoolInternals(test.pool); err != nil {
				t.Fatalf("delay %v, step %d: pool internal state corrupted: %v", delay, step, err)
			}
			test.pool.mu.RLock()
			pending := make(map[common.Hash]bool)
			for _, list := range test.pool.pending {
				behind := false // Whether the previous transaction is withheld
				for _, tx := range list.txs.flatten() {
					hash := tx.Hash()
					pending[hash] = true

					since, held := test.pool.all.unannounced[hash]
					cause := delay && (behind || !test.pool.withinReach(tx))
					switch {
					case held && since.IsZero():
						t.Errorf("delay %v, step %d: transaction %v was not looked at", delay, step, test.names[hash])
					case held && !cause:
						t.Errorf("delay %v, step %d: transaction %v withheld without a cause", delay, step, test.names[hash])
					case !held && cause:
						t.Errorf("delay %v, step %d: transaction %v not withheld despite a cause", delay, step, test.names[hash])
					case !held && !announced[hash]:
						t.Errorf("delay %v, step %d: transaction %v neither withheld nor announced", delay, step, test.names[hash])
					}
					if held {
						withheld[hash] = true
					}
					behind = held
				}
			}
			for _, hash := range fresh {
				if _, held := test.pool.all.unannounced[hash]; delay && (held || !pending[hash]) {
					t.Errorf("delay %v, step %d: announced transaction %v is withheld or not pending", delay, step, test.names[hash])
				}
			}
			test.pool.mu.RUnlock()

			if t.Failed() {
				t.FailNow()
			}
		}
		// The load must have exercised the rule
		if len(announced) < 500 || (delay && (len(withheld) < 500 || released < 100)) {
			t.Errorf("delay %v: load too easy: %d transactions announced, %d withheld, %d of them released", delay, len(announced), len(withheld), released)
		}
	}
}

// Tests the base fee the rule goes by around the London fork: there is none at
// the last head before the fork, as a block replacing that head would have no
// base fee, also for a pool started there; it follows a London head, also for a
// pool started on one; and there is none again after a reset back to a head
// before the fork.
func TestDelayedAnnouncementLondonFork(t *testing.T) {
	t.Parallel()

	config := testTxPoolConfig
	config.DelayAnnounce = true
	check := func(test *announceTest, step string, want []announceTx) {
		t.Helper()
		if have := test.withheld(); !slices.Equal(have, want) {
			t.Errorf("%s: withheld mismatch: have %v, want %v", step, have, want)
		}
		test.checkWithheld(step, want)
	}
	// A pool started on the last head before the fork
	early := *params.TestChainConfig
	early.LondonBlock = big.NewInt(1)
	test := newAnnounceTest(t, &early, config)
	test.add([]announceTx{{0, 0, 1}})
	check(test, "started before the fork", nil)

	// A pool started on a London head withholds at once
	test = newAnnounceTestOn(t, &early, config, &types.Header{Number: big.NewInt(1), Difficulty: common.Big0,
		GasLimit: 10000000, GasUsed: 10000000 / params.DefaultElasticityMultiplier, BaseFee: big.NewInt(params.InitialBaseFee)})
	test.add([]announceTx{{0, 0, 1}})
	check(test, "started on a London head", []announceTx{{0, 0, 1}})

	// A pool that crosses the fork, and is reset back over it
	late := *params.TestChainConfig
	late.LondonBlock = big.NewInt(2)
	test = newAnnounceTest(t, &late, config)
	test.head(0, nil, nil)
	test.add([]announceTx{{1, 0, 1}})
	check(test, "on the last head before the fork", nil)

	gasLimit := test.pool.currentHead.Load().GasLimit
	<-test.pool.requestReset(nil, &types.Header{Number: big.NewInt(2), Difficulty: common.Big0, GasLimit: gasLimit,
		GasUsed: gasLimit / params.DefaultElasticityMultiplier, BaseFee: big.NewInt(params.InitialBaseFee)})
	test.add([]announceTx{{2, 0, 1}})
	check(test, "on the first London head", []announceTx{{1, 0, 1}, {2, 0, 1}})

	<-test.pool.requestReset(nil, &types.Header{Number: big.NewInt(0), Difficulty: common.Big0, GasLimit: gasLimit})
	check(test, "reset back before the fork", nil)
}
