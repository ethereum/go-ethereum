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

package miner

import (
	"context"
	"crypto/ecdsa"
	"encoding/binary"
	"fmt"
	"math/big"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/speculative"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/miner/parallel"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
)

// Contracts reading what the build ahead guesses.
var (
	// clockCode stores the block's time in the caller's slot.
	clockCode = common.FromHex("0x42335500")
	// randomCode stores the block's randomness in the caller's slot.
	randomCode = common.FromHex("0x44335500")
	// recipientCode stores the fee recipient's address in the caller's slot.
	recipientCode = common.FromHex("0x41335500")
	// logCode logs the caller.
	logCode = common.FromHex("0x3360005260206000a000")
)

// balanceCode returns code reading the balance of addr, which costs less gas
// if addr is the fee recipient (EIP-3651).
func balanceCode(addr common.Address) []byte {
	return append(append([]byte{byte(vm.PUSH20)}, addr.Bytes()...), byte(vm.BALANCE), byte(vm.POP), byte(vm.STOP))
}

// beaconCode returns code asking the beacon roots contract (EIP-4788) for the
// root of the block at time, and storing in slot 0 whether it has one.
func beaconCode(time uint64) []byte {
	code := []byte{byte(vm.PUSH8)}
	code = binary.BigEndian.AppendUint64(code, time)
	code = append(code, byte(vm.PUSH0), byte(vm.MSTORE), // the time is the call's data
		byte(vm.PUSH1), 32, byte(vm.PUSH1), 32, byte(vm.PUSH1), 32, byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.PUSH20))
	code = append(code, params.BeaconRootsAddress.Bytes()...)
	return append(code, byte(vm.GAS), byte(vm.CALL), byte(vm.PUSH0), byte(vm.SSTORE), byte(vm.STOP))
}

// TestKeptExecutions builds the next block ahead on a workload, then blocks on
// the same parent in both fills: with the header the build ahead guessed, with
// a later time, other randomness, another fee recipient or a higher gas limit,
// in a fork that starts after the guessed time, and with a transaction added
// to the pool that goes first. Each block must be the one a build without the
// kept executions makes in the same fill, receipts and blobs too, and the
// builds must apply each kept execution unless the fee recipient, a header
// value it read, or a value it read differs.
func TestKeptExecutions(t *testing.T) {
	for _, fork := range []string{"shanghai", "osaka", "amsterdam"} {
		for seed := int64(1); seed <= 2; seed++ {
			t.Run(fmt.Sprintf("%s/%d", fork, seed), func(t *testing.T) {
				config := forkConfig(fork)
				if fork == "osaka" {
					amsterdam := uint64(2 * defaultPayloadGap)
					config.AmsterdamTime = &amsterdam
				}
				testKeptExecutions(t, config, seed)
			})
		}
	}
}

func testKeptExecutions(t *testing.T, config *params.ChainConfig, seed int64) {
	w := newParallelWorkload(config, seed)
	var (
		guess           = uint64(defaultPayloadGap)                  // the guessed time; the genesis is at 0
		coinbase, other = common.Address{0xcb}, common.Address{0xcc} // the guessed fee recipient, and another
		clock           = common.HexToAddress("0xc10c")
		random          = common.HexToAddress("0xc1d0")
		recipient       = common.HexToAddress("0xc1cb")
		balance         = common.HexToAddress("0xc1ba") // reads the guessed fee recipient's balance
		probe           = common.HexToAddress("0xc1bb") // reads the other's, with too little gas for a cold access
		beacon          = common.HexToAddress("0xc1be") // asks for the beacon root of the block at the guessed time
		logger          = common.HexToAddress("0xc10a")
	)
	w.alloc[clock] = types.Account{Code: clockCode, Nonce: 1}
	w.alloc[random] = types.Account{Code: randomCode, Nonce: 1}
	w.alloc[recipient] = types.Account{Code: recipientCode, Nonce: 1}
	w.alloc[balance] = types.Account{Code: balanceCode(coinbase), Nonce: 1}
	w.alloc[probe] = types.Account{Code: balanceCode(other), Nonce: 1}
	w.alloc[beacon] = types.Account{Code: beaconCode(guess), Nonce: 1}
	w.alloc[logger] = types.Account{Code: logCode, Nonce: 1}
	w.alloc[coinbase] = types.Account{Balance: big.NewInt(1)} // not empty: paying it costs the same gas throughout
	w.generate(150+w.rand.Intn(100), false)

	// Calls reading the guessed values, from senders of their own and first in
	// the block: nothing the block executes before them changes what they
	// read, so the build ahead keeps them. The first reads the fee recipient's
	// balance, before the block pays it any fee.
	newSender := func() *ecdsa.PrivateKey {
		key, _ := crypto.GenerateKey()
		w.alloc[crypto.PubkeyToAddress(key.PublicKey)] = types.Account{Balance: big.NewInt(params.Ether)}
		return key
	}
	callGas := func(to common.Address, tip int64, gas uint64) {
		w.txs = append(w.txs, types.MustSignNewTx(newSender(), w.signer(), &types.DynamicFeeTx{
			ChainID:   config.ChainID,
			To:        &to,
			Gas:       gas,
			GasFeeCap: big.NewInt((tip + 20) * params.GWei),
			GasTipCap: big.NewInt(tip * params.GWei),
		}))
	}
	call := func(to common.Address, tip int64) { callGas(to, tip, 100_000) }
	call(balance, 90)
	for i := range int64(4) {
		call(clock, 50+i)
		call(random, 60+i)
	}
	call(w.contracts["pay"], 70)
	call(w.contracts["pay"], 71)
	call(recipient, 72)
	// The probe runs out of gas before it reads the other's balance, but not
	// where the other is the fee recipient, and so warm.
	callGas(probe, 73, params.TxGas+1000)
	// The payload's build writes the root the beacon reader asks for before
	// the transactions (EIP-4788); the build ahead has none.
	call(beacon, 74)
	call(logger, 75)
	lateKey := newSender() // sends a transaction after the build ahead

	miner := newParallelTestMiner(t, w, 30_000_000)
	head := miner.chain.CurrentBlock()
	if head.Time != 0 {
		t.Fatalf("genesis at %d", head.Time)
	}
	number := new(big.Int).Add(head.Number, common.Big1)
	miner.lastPayload.Store(&nextPayload{gap: guess, feeRecipient: coinbase})
	if built := miner.prebuild(head); built.err != nil {
		t.Fatal(built.err)
	}
	kept := prebuilt(miner, head.Hash())
	if config.IsAmsterdam(number, guess) {
		if kept != nil {
			t.Fatal("executions kept under Amsterdam")
		}
		// The build ahead fills as configured: sequentially here.
		env, err := miner.prepareWork(context.Background(), &generateParams{
			timestamp: guess, forceTime: true, parentHash: head.Hash(), coinbase: coinbase,
			withdrawals: types.Withdrawals{}, beaconRoot: &common.Hash{}, slotNum: new(uint64), keep: true,
		}, false)
		if err != nil {
			t.Fatal(err)
		}
		defer env.discard()
		if env.keep != nil || env.parallel != nil {
			t.Fatalf("build ahead under Amsterdam: keeps %v, fills in parallel %v", env.keep != nil, env.parallel != nil)
		}
		return
	}
	if kept == nil {
		t.Fatal("no executions kept")
	}
	// The kept executions of calls of the contracts that read a header value,
	// of those that read the fee recipient or may read the other, and of the
	// beacon reader where the payload has a beacon root.
	calls := func(contracts ...common.Address) int {
		n := 0
		for _, tx := range w.txs {
			if _, ok := kept.results[tx.Hash()]; ok && tx.To() != nil && slices.Contains(contracts, *tx.To()) {
				n++
			}
		}
		return n
	}
	var (
		all      = len(kept.results)
		clocks   = calls(clock)
		randoms  = calls(random)
		readers  = calls(w.contracts["pay"], recipient, balance, probe)
		beacons  = calls(beacon)
		withRoot = config.IsCancun(number, guess)
	)
	if clocks < 4 || randoms < 4 || readers < 5 || beacons != 1 || calls(logger) != 1 {
		t.Fatalf("kept %d executions: %d of time readers, %d of randomness readers, %d of fee recipient readers, %d of the beacon reader, %d of the logger",
			all, clocks, randoms, readers, beacons, calls(logger))
	}
	if !withRoot {
		beacons = 0 // its call fails with and without the build ahead
	}

	base := func() *generateParams {
		p := &generateParams{timestamp: guess, forceTime: true, parentHash: head.Hash(), coinbase: coinbase}
		if config.IsShanghai(number, p.timestamp) {
			p.withdrawals = types.Withdrawals{}
		}
		if withRoot {
			p.beaconRoot = &common.Hash{0xbe}
		}
		return p
	}
	prepare := func(p *generateParams, kept *keptSet, workers int) *environment {
		miner.kept.Store(kept)
		miner.config.ParallelWorkers = workers
		env, err := miner.prepareWork(context.Background(), p, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(env.discard)
		return env
	}
	fill := func(p *generateParams, kept *keptSet, workers int) *environment {
		env := prepare(p, kept, workers)
		if err := miner.fillTransactions(context.Background(), nil, env); err != nil {
			t.Fatal(err)
		}
		return env
	}
	// same checks that the fill of have is that of want: the block, the
	// receipts with their positions and logs, and the blobs.
	block := func(env *environment) *types.Block {
		header := types.CopyHeader(env.header)
		header.Root = env.state.IntermediateRoot(env.evm.GetRules())
		return types.NewBlock(header, &types.Body{Transactions: env.txs}, env.receipts, trie.NewStackTrie(nil))
	}
	same := func(name string, workers int, have, want *environment) {
		if hb, wb := block(have), block(want); hb.Hash() != wb.Hash() {
			t.Errorf("%s, %d workers: block %x, want %x\n%s", name, workers, hb.Hash(), wb.Hash(), blockDiff(hb, wb))
			return
		}
		if !reflect.DeepEqual(have.receipts, want.receipts) {
			t.Errorf("%s, %d workers: receipts differ", name, workers)
		}
		if !reflect.DeepEqual(have.sidecars, want.sidecars) {
			t.Errorf("%s, %d workers: %d sidecars differ from the %d of the build without kept executions", name, workers, len(have.sidecars), len(want.sidecars))
		}
	}
	var (
		none    = func(n int) bool { return n == 0 }
		some    = func(n int) bool { return n > 0 }
		any     = func(int) bool { return true }
		beacon1 = func(n int) bool { return n == beacons }
	)
	// Two builds apply the set at once, after a build ahead on another head
	// replaced it.
	for _, workers := range []int{0, 4} {
		want := fill(base(), nil, workers)
		if withRoot && len(want.sidecars) == 0 {
			t.Fatal("no blob transactions in the block")
		}
		envs := []*environment{prepare(base(), kept, workers), prepare(base(), kept, workers)}
		miner.kept.Store(newKeptSet(&types.Header{ParentHash: common.Hash{1}}, coinbase))
		var wg sync.WaitGroup
		for _, env := range envs {
			wg.Go(func() {
				if err := miner.fillTransactions(context.Background(), nil, env); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		for _, env := range envs {
			same("at once", workers, env, want)
			if s := env.keptStats; s.refused != 0 || s.stale != beacons || s.applied != all-beacons {
				t.Errorf("at once, %d workers: %+v of %d kept executions, want %d stale", workers, s, all, beacons)
			}
		}
	}
	for _, tc := range []struct {
		name    string
		change  func(*generateParams)
		fork    bool           // the case needs a fork after the guessed time
		unused  bool           // the block can't apply kept executions
		refused int            // kept executions refused for a header value
		stale   func(int) bool // checks the number of stale ones
	}{
		{name: "guess", stale: beacon1},
		{name: "later", change: func(p *generateParams) { p.timestamp++ }, refused: clocks, stale: none},
		// Other randomness can change the gas of the randomness readers, and
		// so the fee recipient's balance later readers see.
		{name: "randomness", change: func(p *generateParams) { p.random = common.Hash{1} }, refused: randoms, stale: any},
		{name: "fee recipient", change: func(p *generateParams) { p.coinbase = other }, unused: true},
		{name: "gas limit", change: func(*generateParams) { miner.config.GasCeil += 1_000_000 }, unused: true},
		{name: "Amsterdam", change: func(p *generateParams) {
			p.timestamp, p.slotNum = *config.AmsterdamTime, new(uint64)
		}, fork: true, unused: true},
		{name: "pool", change: func(*generateParams) {
			// A call of the counter that goes first.
			counter := w.contracts["counter"]
			tx := types.MustSignNewTx(lateKey, w.signer(), &types.DynamicFeeTx{
				ChainID:   config.ChainID,
				To:        &counter,
				Gas:       100_000,
				GasFeeCap: big.NewInt(200 * params.GWei),
				GasTipCap: big.NewInt(100 * params.GWei),
			})
			if err := miner.txpool.Add([]*types.Transaction{tx}, true)[0]; err != nil {
				t.Fatal(err)
			}
		}, stale: some},
	} {
		if tc.fork && config.AmsterdamTime == nil {
			continue
		}
		gasCeil := miner.config.GasCeil
		params := base()
		if tc.change != nil {
			tc.change(params)
		}
		for _, workers := range []int{0, 4} {
			want, have := fill(params, nil, workers), fill(params, kept, workers)
			same(tc.name, workers, have, want)
			stats := have.keptStats
			t.Logf("%s, %d workers: %d transactions, %+v of %d kept executions", tc.name, workers, len(have.txs), stats, all)
			switch {
			case tc.unused:
				if stats != (keptStats{}) {
					t.Errorf("%s, %d workers: kept executions used: %+v", tc.name, workers, stats)
				}
			case stats.refused != tc.refused || stats.applied+stats.stale != all-tc.refused || !tc.stale(stats.stale):
				t.Errorf("%s, %d workers: %+v of %d kept executions, want %d refused", tc.name, workers, stats, all, tc.refused)
			}
		}
		miner.config.GasCeil = gasCeil
	}
	// A witness build executes every transaction: the witness holds what each
	// execution read.
	witness := func(kept *keptSet) *stateless.Witness {
		miner.kept.Store(kept)
		res := miner.generateWork(context.Background(), base(), true)
		if res.err != nil {
			t.Fatal(res.err)
		}
		return res.witness
	}
	if have, want := witness(kept), witness(nil); !reflect.DeepEqual(have.Codes, want.Codes) || !reflect.DeepEqual(have.State, want.State) {
		t.Errorf("witness: %d codes and %d trie nodes, want %d and %d", len(have.Codes), len(have.State), len(want.Codes), len(want.State))
	}
}

// TestKeptGet checks that a build refuses a kept execution that read a header
// value its header has differently, and takes it otherwise.
func TestKeptGet(t *testing.T) {
	guess := &types.Header{Time: 24, Difficulty: common.Big1}
	for _, tc := range []struct {
		name  string
		reads parallel.HeaderReads
		build func(*types.Header)
		want  bool
	}{
		{name: "nothing read", reads: 0, build: func(h *types.Header) {
			h.Time, h.MixDigest, h.Difficulty = 36, common.Hash{1}, common.Big2
		}, want: true},
		{name: "time", reads: parallel.ReadTime, want: true},
		{name: "time, later", reads: parallel.ReadTime, build: func(h *types.Header) { h.Time++ }},
		{name: "randomness", reads: parallel.ReadRandom, build: func(h *types.Header) { h.MixDigest = common.Hash{1} }},
		{name: "difficulty", reads: parallel.ReadRandom, build: func(h *types.Header) { h.Difficulty = common.Big2 }},
	} {
		kept := newKeptSet(guess, common.Address{})
		tx := types.NewTx(&types.LegacyTx{})
		kept.add(tx.Hash(), new(speculative.Result), tc.reads)
		env := &environment{header: types.CopyHeader(guess)}
		if tc.build != nil {
			tc.build(env.header)
		}
		if r := kept.get(env, tx.Hash()); (r != nil) != tc.want {
			t.Errorf("%s: taken %v, want %v", tc.name, r != nil, tc.want)
		}
		if refused := env.keptStats.refused == 1; refused == tc.want {
			t.Errorf("%s: refusals %d", tc.name, env.keptStats.refused)
		}
	}
}

// TestKeptUsable checks that a build can apply kept executions only on their
// parent, with the gas limit, the fee recipient, the rules and the blob
// schedule they had.
func TestKeptUsable(t *testing.T) {
	base := &types.Header{ParentHash: common.Hash{1}, Number: big.NewInt(1), GasLimit: 30_000_000, Time: 50, Difficulty: new(big.Int)}
	at := func(time uint64) *uint64 { return &time }
	for _, tc := range []struct {
		name     string
		schedule func(*params.ChainConfig) // a fork at 60
		build    func(*types.Header)
		coinbase common.Address // the build's fee recipient; the set's is the zero address
		want     bool
	}{
		{name: "same", want: true},
		{name: "later", build: func(h *types.Header) { h.Time = 60 }, want: true},
		{name: "parent", build: func(h *types.Header) { h.ParentHash = common.Hash{2} }},
		{name: "gas limit", build: func(h *types.Header) { h.GasLimit++ }},
		{name: "fee recipient", coinbase: common.Address{1}},
		{name: "Amsterdam", schedule: func(c *params.ChainConfig) { c.AmsterdamTime = at(60) }, build: func(h *types.Header) { h.Time = 60 }},
		// EIP-170 by time changes the rules only.
		{name: "EIP-170", schedule: func(c *params.ChainConfig) { c.EIP170Time = at(60) }, build: func(h *types.Header) { h.Time = 60 }},
		// A blob parameter fork changes the blob schedule only.
		{name: "blob schedule", schedule: func(c *params.ChainConfig) {
			schedule := *c.BlobScheduleConfig
			schedule.BPO1 = params.DefaultBPO1BlobConfig
			c.BlobScheduleConfig, c.BPO1Time = &schedule, at(60)
		}, build: func(h *types.Header) { h.Time = 60 }},
	} {
		config := *params.MergedTestChainConfig
		if tc.schedule != nil {
			tc.schedule(&config)
		}
		kept, build := types.CopyHeader(base), types.CopyHeader(base)
		if tc.build != nil {
			tc.build(build)
		}
		if have := newKeptSet(kept, common.Address{}).usable(&config, build, tc.coinbase); have != tc.want {
			t.Errorf("%s: usable %v, want %v", tc.name, have, tc.want)
		}
	}
}
