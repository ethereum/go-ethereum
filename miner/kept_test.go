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
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/speculative"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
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
	// slotCode stores the block's slot number in the caller's slot (EIP-7843).
	slotCode = common.FromHex("0x4b335500")
	// gasLimitCode stores the block's gas limit in the caller's slot.
	gasLimitCode = common.FromHex("0x45335500")
	// blobFeeCode stores the blob base fee in the caller's slot (EIP-7516).
	blobFeeCode = common.FromHex("0x4a335500")
	// createCode creates an empty account with CREATE2, salted with the
	// caller; poorCreateCode does the same sending one wei, which it doesn't
	// have, so its creation fails the precheck.
	createCode     = common.FromHex("0x33600060006000f500")
	poorCreateCode = common.FromHex("0x33600060006001f500")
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
// a later time, other randomness, another fee recipient or slot, a higher or a
// lower gas limit, after a blob parameter fork, in a fork that starts after the
// guessed time, and with transactions added to the pool that go first. Each
// block must be the one a build without the kept executions makes in the same
// fill, receipts, blobs and access list too, and the builds must apply each
// kept execution unless the fee recipient, a header value it read, or a value
// it read differs.
func TestKeptExecutions(t *testing.T) {
	for _, fork := range []string{"shanghai", "osaka", "amsterdam", "bogota"} {
		for seed := int64(1); seed <= 2; seed++ {
			t.Run(fmt.Sprintf("%s/%d", fork, seed), func(t *testing.T) {
				config := forkConfig(fork)
				switch fork {
				case "osaka":
					amsterdam := uint64(2 * defaultPayloadGap)
					config.AmsterdamTime = &amsterdam
				case "amsterdam":
					// A blob parameter fork one slot after the guessed time.
					bpo3, schedule := uint64(2*defaultPayloadGap), *config.BlobScheduleConfig
					schedule.BPO3 = params.DefaultBPO3BlobConfig
					config.BPO3Time, config.BlobScheduleConfig = &bpo3, &schedule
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
		slotReader      = common.HexToAddress("0xc1d1")
		gasLimitReader  = common.HexToAddress("0xc1d2")
		blobFeeReader   = common.HexToAddress("0xc1bf")
		creator         = common.HexToAddress("0xc1c2")
		poorCreator     = common.HexToAddress("0xc1c3")
		recipient       = common.HexToAddress("0xc1cb")
		balance         = common.HexToAddress("0xc1ba") // reads the guessed fee recipient's balance
		probe           = common.HexToAddress("0xc1bb") // reads the other's, with too little gas for a cold access
		beacon          = common.HexToAddress("0xc1be") // asks for the beacon root of the block at the guessed time
		logger          = common.HexToAddress("0xc10a")
	)
	w.alloc[clock] = types.Account{Code: clockCode, Nonce: 1}
	w.alloc[random] = types.Account{Code: randomCode, Nonce: 1}
	w.alloc[slotReader] = types.Account{Code: slotCode, Nonce: 1}
	w.alloc[gasLimitReader] = types.Account{Code: gasLimitCode, Nonce: 1}
	w.alloc[blobFeeReader] = types.Account{Code: blobFeeCode, Nonce: 1}
	w.alloc[creator] = types.Account{Code: createCode, Nonce: 1}
	w.alloc[poorCreator] = types.Account{Code: poorCreateCode, Nonce: 1}
	w.alloc[recipient] = types.Account{Code: recipientCode, Nonce: 1}
	w.alloc[balance] = types.Account{Code: balanceCode(coinbase), Nonce: 1}
	w.alloc[probe] = types.Account{Code: balanceCode(other), Nonce: 1}
	w.alloc[beacon] = types.Account{Code: beaconCode(guess), Nonce: 1}
	w.alloc[logger] = types.Account{Code: logCode, Nonce: 1}
	w.alloc[coinbase] = types.Account{Balance: big.NewInt(1)} // not empty: paying it costs the same gas throughout
	if config.BPO3Time != nil {
		// Blob gas in excess, so that the blob parameter fork changes the blob
		// base fee: about 22,000 wei before it, 11 after.
		excess := 10 * config.BlobScheduleConfig.Prague.UpdateFraction
		w.excessBlobGas = &excess
	}
	w.generate(150+w.rand.Intn(100), false)
	generated := len(w.txs)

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
	// Enough gas for a new slot, which costs 97,920 gas of state under
	// EIP-8037.
	call := func(to common.Address, tip int64) { callGas(to, tip, 200_000) }
	var (
		rules     = config.Rules(common.Big1, true, guess)
		amsterdam = rules.IsAmsterdam
	)
	call(balance, 90)
	for i := range int64(4) {
		call(clock, 50+i)
		call(random, 60+i)
		call(gasLimitReader, 85+i)
		if amsterdam {
			call(slotReader, 80+i)
		}
	}
	if rules.IsCancun {
		call(blobFeeReader, 76)
		call(blobFeeReader, 77)
	}
	if amsterdam {
		// The build ahead executes under an opcode hook, which reads a
		// creation's address before the opcode does (EIP-8037's state gas):
		// creations that fail the precheck, run out of gas at different
		// points, and succeed.
		call(poorCreator, 78)
		for i := range int64(8) {
			callGas(creator, 79, 20_000+30_000*uint64(i))
		}
	}
	// Transfers to an account that doesn't exist and to one that exists empty,
	// as a genesis account can: in the "pool" case two earlier transactions
	// fund them, so that under Amsterdam neither of these transfers pays for a
	// new account (EIP-2780).
	fresh, empty := common.HexToAddress("0xc1e0"), common.HexToAddress("0xc1e1")
	w.alloc[empty] = types.Account{}
	for i, to := range []common.Address{fresh, empty} {
		w.txs = append(w.txs, types.MustSignNewTx(newSender(), w.signer(), &types.DynamicFeeTx{
			ChainID:   config.ChainID,
			To:        &to,
			Value:     big.NewInt(1),
			Gas:       300_000, // a new account costs 183,600 gas of state under EIP-8037
			GasFeeCap: big.NewInt(89 * params.GWei),
			GasTipCap: big.NewInt((69 - int64(i)) * params.GWei),
		}))
	}
	call(w.contracts["pay"], 70)
	call(w.contracts["pay"], 71)
	call(recipient, 72)
	// The probe runs out of gas before it reads the other's balance, but not
	// where the other is the fee recipient, and so warm.
	intrinsic, err := core.IntrinsicGas(nil, nil, nil, common.Address{}, &probe, nil, rules)
	if err != nil {
		t.Fatal(err)
	}
	callGas(probe, 73, intrinsic+1000)
	call(logger, 75)
	// The payload's build writes the root the beacon reader asks for before
	// the transactions (EIP-4788); the build ahead has none. Finding it, the
	// reader stores 1 instead of 0, which costs more gas and so changes the
	// fee recipient's balance for every later transaction: a tip below every
	// other puts it last.
	w.txs = append(w.txs, types.MustSignNewTx(newSender(), w.signer(), &types.DynamicFeeTx{
		ChainID:   config.ChainID,
		To:        &beacon,
		Gas:       200_000,
		GasFeeCap: big.NewInt(20 * params.GWei),
		GasTipCap: big.NewInt(params.GWei / 2),
	}))
	// The "pool" case adds three transactions from lateKey after the build ahead.
	lateKey := newSender()

	const gasLimit = 30_000_000
	miner := newParallelTestMiner(t, w, gasLimit)
	head := miner.chain.CurrentBlock()
	if head.Time != 0 {
		t.Fatalf("genesis at %d", head.Time)
	}
	number := new(big.Int).Add(head.Number, common.Big1)
	// The consensus client's target gas limit (Amsterdam): the node's own, as
	// the build ahead has no other.
	target := miner.config.GasCeil
	miner.lastPayload.Store(&nextPayload{gap: guess, feeRecipient: coinbase})
	built := miner.prebuild(head)
	if built.err != nil {
		t.Fatal(built.err)
	}
	kept := prebuilt(miner, head.Hash())
	if kept == nil {
		t.Fatal("no executions kept")
	}
	if n := built.block.Transactions().Len(); len(kept.results) != n {
		t.Fatalf("kept %d executions of the build ahead's %d transactions", len(kept.results), n)
	}
	// Under Amsterdam each kept execution has an access list of its own
	// entries, at one index, which the builds below leave as it is (checked
	// at the end).
	recorded := make(map[common.Hash]common.Hash) // the hash of each list's encoding
	for hash, kr := range kept.results {
		list := kr.res.AccessList
		if (list != nil) != amsterdam {
			t.Fatalf("kept execution %x: access list %v under Amsterdam %v", hash, list != nil, amsterdam)
		}
		if list != nil {
			if indices := accessIndices(list); len(indices) > 1 {
				t.Fatalf("kept execution %x: access list entries at indices %v", hash, indices)
			}
			recorded[hash] = list.ToEncodingObj().Hash()
		}
	}
	// Count only the calls and transfers added after generate. The generated
	// transactions include calls of pay too.
	calls := func(contracts ...common.Address) int {
		n := 0
		for _, tx := range w.txs[generated:] {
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
		slots    = calls(slotReader)
		limits   = calls(gasLimitReader)
		readers  = calls(w.contracts["pay"], recipient, balance, probe)
		beacons  = calls(beacon)
		withRoot = config.IsCancun(number, guess)
	)
	if clocks < 4 || randoms < 4 || limits < 4 || readers < 5 || calls(probe) < 1 || beacons != 1 || calls(logger) != 1 {
		t.Fatalf("kept %d executions: %d of time readers, %d of randomness readers, %d of gas limit readers, %d of fee recipient readers, %d of the probe, %d of the beacon reader, %d of the logger",
			all, clocks, randoms, limits, readers, calls(probe), beacons, calls(logger))
	}
	if rules.IsCancun && calls(blobFeeReader) < 2 {
		t.Fatalf("kept %d executions of the blob base fee reader", calls(blobFeeReader))
	}
	if amsterdam && (slots < 4 || calls(poorCreator) < 1) {
		t.Fatalf("kept %d executions of the slot reader, %d of the poor creator", slots, calls(poorCreator))
	}
	if n := calls(fresh, empty); n != 2 {
		t.Fatalf("kept %d of the two transfers", n)
	}
	// The readers store what they read, and the probe runs out of gas; the
	// kept creations both fail and succeed.
	created := map[uint64]int{}
	for _, tx := range w.txs {
		kr, ok := kept.results[tx.Hash()]
		if !ok || tx.To() == nil {
			continue
		}
		status := kr.res.Receipt.Status
		switch to := *tx.To(); {
		case to == probe:
			if status != types.ReceiptStatusFailed {
				t.Fatal("the probe didn't run out of gas")
			}
		case to == creator:
			created[status]++
		case slices.Contains([]common.Address{clock, random, slotReader, gasLimitReader, blobFeeReader, recipient, balance}, to):
			if status != types.ReceiptStatusSuccessful {
				t.Fatalf("a call of %x failed", to)
			}
		}
	}
	if amsterdam && (created[types.ReceiptStatusFailed] < 2 || created[types.ReceiptStatusSuccessful] == 0) {
		t.Fatalf("kept creations: %d failed, %d succeeded", created[types.ReceiptStatusFailed], created[types.ReceiptStatusSuccessful])
	}
	// A call that succeeds may still fail its creation: the creations, CREATE2
	// of no code salted with the caller, create their accounts in some calls
	// and fail in others, and the poor creator's fails.
	creations := func(env *environment) {
		made := make(map[common.Address]int)
		for _, tx := range env.txs {
			if to := tx.To(); to != nil && (*to == creator || *to == poorCreator) {
				from, err := types.Sender(w.signer(), tx)
				if err != nil {
					t.Fatal(err)
				}
				if env.state.Exist(crypto.CreateAddress2(*to, common.BytesToHash(from.Bytes()), crypto.Keccak256(nil))) {
					made[*to]++
				}
			}
		}
		if made[creator] == 0 || made[creator] > 6 || made[poorCreator] != 0 {
			t.Fatalf("creations: %d of 8 created their accounts, the poor creator's %d", made[creator], made[poorCreator])
		}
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
		if config.IsAmsterdam(number, p.timestamp) {
			slot, target := uint64(1), target // the build ahead's guess: the genesis's slot plus one
			p.slotNum, p.targetGasLimit = &slot, &target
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
	block := func(env *environment) *types.Block {
		header := types.CopyHeader(env.header)
		header.Root = env.state.IntermediateRoot(env.evm.GetRules())
		return types.NewBlock(header, &types.Body{Transactions: env.txs}, env.receipts, trie.NewStackTrie(nil))
	}
	// same compares the blocks, their access lists, the receipts with their
	// logs, and the blobs.
	same := func(name string, workers int, have, want *environment) {
		if hb, wb := block(have), block(want); hb.Hash() != wb.Hash() {
			t.Errorf("%s, %d workers: block %x, want %x\n%s", name, workers, hb.Hash(), wb.Hash(), blockDiff(hb, wb))
			return
		}
		if have.bal == nil || want.bal == nil {
			t.Errorf("%s, %d workers: access list %v, want %v", name, workers, have.bal != nil, want.bal != nil)
		} else {
			if ha, wa := have.bal.ToEncodingObj().Hash(), want.bal.ToEncodingObj().Hash(); ha != wa {
				t.Errorf("%s, %d workers: access list %x, want %x", name, workers, ha, wa)
			}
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
		if amsterdam {
			creations(want)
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
	// moveGasLimit moves the payload's gas limit by delta: the node's own before
	// Amsterdam, the consensus client's target from Amsterdam on, of which the
	// build ahead has none.
	moveGasLimit := func(delta int64) func(*generateParams) {
		return func(p *generateParams) {
			if p.targetGasLimit != nil {
				limit := uint64(int64(*p.targetGasLimit) + delta)
				p.targetGasLimit = &limit
			} else {
				miner.config.GasCeil = uint64(int64(miner.config.GasCeil) + delta)
			}
		}
	}
	var late []common.Hash // the transactions a case adds to the pool
	for _, tc := range []struct {
		name    string
		change  func(*generateParams)
		fork    bool           // the case needs a fork after the guessed time
		bpo     bool           // the case needs a blob parameter fork after the guessed time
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
		{name: "slot", change: func(p *generateParams) {
			if p.slotNum != nil {
				slot := *p.slotNum + 1
				p.slotNum = &slot
			}
		}, refused: slots, stale: beacon1},
		{name: "gas limit, higher", change: moveGasLimit(1_000_000), refused: limits, stale: beacon1},
		{name: "gas limit, lower", change: moveGasLimit(-1_000_000), refused: limits, stale: beacon1},
		// After Amsterdam a blob parameter fork can change the blob base fee,
		// but neither the rules nor the latest fork.
		{name: "blob parameter fork", change: func(p *generateParams) {
			slot := *config.BPO3Time / defaultPayloadGap
			p.timestamp, p.slotNum = *config.BPO3Time, &slot
		}, bpo: true, unused: true},
		{name: "Amsterdam", change: func(p *generateParams) {
			p.timestamp, p.slotNum = *config.AmsterdamTime, new(uint64)
		}, fork: true, unused: true},
		{name: "pool", change: func(*generateParams) {
			// A call of the counter and transfers to the recipients of the two
			// transfers above, which go first.
			counter := w.contracts["counter"]
			for nonce, to := range []common.Address{counter, fresh, empty} {
				tx := types.MustSignNewTx(lateKey, w.signer(), &types.DynamicFeeTx{
					ChainID:   config.ChainID,
					Nonce:     uint64(nonce),
					To:        &to,
					Value:     big.NewInt(int64(nonce)),
					Gas:       300_000,
					GasFeeCap: big.NewInt(200 * params.GWei),
					GasTipCap: big.NewInt(100 * params.GWei),
				})
				if err := miner.txpool.Add([]*types.Transaction{tx}, true)[0]; err != nil {
					t.Fatal(err)
				}
				late = append(late, tx.Hash())
			}
		}, stale: some},
	} {
		if tc.fork && (config.AmsterdamTime == nil || config.IsAmsterdam(number, guess)) ||
			tc.bpo && (config.BPO3Time == nil || config.IsBPO3(number, guess)) {
			continue
		}
		gasCeil := miner.config.GasCeil
		params := base()
		late = nil
		if tc.change != nil {
			tc.change(params)
		}
		for _, workers := range []int{0, 4} {
			want, have := fill(params, nil, workers), fill(params, kept, workers)
			same(tc.name, workers, have, want)
			// The transactions the case added must have run, not run out of
			// gas.
			for _, hash := range late {
				if i := slices.IndexFunc(have.txs, func(tx *types.Transaction) bool { return tx.Hash() == hash }); i < 0 || have.receipts[i].Status != types.ReceiptStatusSuccessful {
					t.Errorf("%s, %d workers: transaction %x not included or failed", tc.name, workers, hash)
				}
			}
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
	// Whole blocks, with withdrawals to the fee recipient and to a sender: the
	// block must be the one built without the kept executions, its access
	// list included, and a chain executing it sequentially must accept it.
	sender, err := types.Sender(w.signer(), w.txs[0])
	if err != nil {
		t.Fatal(err)
	}
	sealed := func(kept *keptSet, workers int) *types.Block {
		miner.kept.Store(kept)
		miner.config.ParallelWorkers = workers
		p := base()
		if p.withdrawals != nil {
			p.withdrawals = types.Withdrawals{
				{Index: 1, Validator: 2, Address: coinbase, Amount: 1},
				{Index: 2, Validator: 3, Address: sender, Amount: 1},
			}
		}
		res := miner.generateWork(context.Background(), p, false)
		if res.err != nil {
			t.Fatal(res.err)
		}
		return res.block
	}
	for _, workers := range []int{0, 4} {
		before := keptAppliedMeter.Snapshot().Count()
		want := sealed(nil, workers)
		applied := keptAppliedMeter.Snapshot().Count()
		if applied != before {
			t.Errorf("sealed, %d workers: applied %d kept executions without a kept set", workers, applied-before)
		}
		have := sealed(kept, workers)
		if keptAppliedMeter.Snapshot().Count() == applied {
			t.Errorf("sealed, %d workers: no kept execution applied", workers)
		}
		if have.Hash() != want.Hash() {
			t.Errorf("sealed, %d workers: block %x, want %x\n%s", workers, have.Hash(), want.Hash(), blockDiff(have, want))
			continue
		}
		// The chain below would compute a missing list itself.
		if hash := have.Header().BlockAccessListHash; amsterdam && (have.AccessList() == nil || hash == nil || have.AccessList().Hash() != *hash) {
			t.Errorf("sealed, %d workers: the block carries no access list, or not its header's", workers)
		}
		chain, err := core.NewBlockChain(rawdb.NewMemoryDatabase(), w.genesis(gasLimit), miner.engine,
			&core.BlockChainConfig{VmConfig: vm.Config{DisableParallelExecution: true}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := chain.InsertChain(types.Blocks{have}); err != nil {
			t.Errorf("sealed, %d workers: %v", workers, err)
		}
		chain.Stop()
	}
	for hash, want := range recorded {
		if kept.results[hash].res.AccessList.ToEncodingObj().Hash() != want {
			t.Errorf("kept execution %x: the builds changed its access list", hash)
		}
	}
}

// accessIndices returns the block access indices of the list's changes.
func accessIndices(list *bal.ConstructionBlockAccessList) map[uint32]bool {
	indices := make(map[uint32]bool)
	add := func(i uint32) { indices[i] = true }
	for _, acc := range list.Accounts {
		for _, writes := range acc.StorageWrites {
			for i := range writes {
				add(i)
			}
		}
		for i := range acc.BalanceChanges {
			add(i)
		}
		for i := range acc.NonceChanges {
			add(i)
		}
		for i := range acc.CodeChange {
			add(i)
		}
	}
	return indices
}

// TestKeptStateCache checks which builds share the build ahead's cached reader
// of the parent state, and that a node with snapshots keeps none.
func TestKeptStateCache(t *testing.T) {
	w := newParallelWorkload(forkConfig("osaka"), 1)
	tx := w.add(0, &w.addrs[1], big.NewInt(1), params.TxGas, nil)
	miner := newParallelTestMiner(t, w, 30_000_000)
	head := miner.chain.CurrentBlock()
	coinbase := common.Address{0xcb}
	miner.lastPayload.Store(&nextPayload{gap: 12, feeRecipient: coinbase})
	if built := miner.prebuild(head); built.err != nil {
		t.Fatal(built.err)
	}
	kept := prebuilt(miner, head.Hash())
	if kept == nil {
		t.Fatal("no executions kept")
	}
	if _, ok := kept.results[tx.Hash()]; !ok {
		t.Fatal("the transaction's execution wasn't kept")
	}
	if kept.reader == nil {
		t.Fatal("the build ahead kept no cache")
	}
	stats := func() state.StateReaderStats { return kept.reader.(state.ReaderStater).GetStats().StateStats }
	for _, tc := range []struct {
		name     string
		coinbase common.Address
		witness  bool
		keep     bool
		cached   bool // applies the kept executions, reading through their cache
	}{
		{"payload", coinbase, false, false, true},
		{"another fee recipient", common.Address{0xcc}, false, false, false},
		{"witness", coinbase, true, false, false},
		{"build ahead", coinbase, false, true, false},
	} {
		for _, workers := range []int{0, 4} {
			miner.config.ParallelWorkers = workers
			gp := miner.parallelTestParams(tc.coinbase)
			gp.keep = tc.keep
			env, err := miner.prepareWork(context.Background(), gp, tc.witness)
			if err != nil {
				t.Fatal(err)
			}
			if applies := env.kept == kept; applies != tc.cached {
				t.Errorf("%s, %d workers: build applies the kept executions: %v", tc.name, workers, applies)
			}
			// Measure this lookup alone, after the system calls.
			before := stats()
			env.state.GetBalance(w.addrs[0])
			after := stats()
			if hit := after.AccountCacheHit > before.AccountCacheHit; hit != tc.cached {
				t.Errorf("%s, %d workers: the sender came from the build ahead's cache: %v", tc.name, workers, hit)
			}
			if after.AccountCacheMiss != before.AccountCacheMiss {
				t.Errorf("%s, %d workers: reading the sender missed the build ahead's cache", tc.name, workers)
			}
			if tc.cached && workers > 0 && (env.parallel == nil || env.parallel.reader != kept.reader) {
				t.Errorf("%s, %d workers: the workers don't read through the build ahead's cache", tc.name, workers)
			}
			env.discard()
		}
	}
	// The pending block applies them too, but neither its build nor reads of
	// its state go through their cache.
	miner.config.ParallelWorkers = 0
	miner.config.PendingFeeRecipient = coinbase
	before, applied := stats(), keptAppliedMeter.Snapshot().Count()
	block, _, pending := miner.Pending()
	if block == nil || len(block.Transactions()) != 1 {
		t.Fatal("pending block without the transaction")
	}
	if n := keptAppliedMeter.Snapshot().Count() - applied; n != 1 {
		t.Errorf("the pending block applied %d kept executions, want 1", n)
	}
	pending.GetBalance(w.addrs[2]) // an account no build read
	if err := pending.Error(); err != nil {
		t.Fatal(err)
	}
	if after := stats(); after != before {
		t.Errorf("the pending block read through the build ahead's cache: %+v, before %+v", after, before)
	}
	// Nor does a testing payload, whose transactions the build ahead didn't see.
	gp := miner.parallelTestParams(coinbase)
	args := &BuildPayloadArgs{Parent: head.Hash(), Timestamp: gp.timestamp, FeeRecipient: coinbase, Random: gp.random, Withdrawals: gp.withdrawals, BeaconRoot: gp.beaconRoot, SlotNum: gp.slotNum}
	other := w.add(3, &w.addrs[2], big.NewInt(1), params.TxGas, nil)
	before = stats()
	if _, _, err := miner.BuildTestingPayload(args, []*types.Transaction{other}, false, nil); err != nil {
		t.Fatal(err)
	}
	if after := stats(); after != before {
		t.Errorf("the testing payload read through the build ahead's cache: %+v, before %+v", after, before)
	}

	// With snapshots, the build ahead keeps its executions but no cache.
	w = newParallelWorkload(forkConfig("osaka"), 1)
	w.add(0, &w.addrs[1], big.NewInt(1), params.TxGas, nil)
	miner = newParallelTestMinerConfig(t, w, 30_000_000, core.DefaultConfig().WithArchive(true))
	if miner.chain.Snapshots() == nil {
		t.Fatal("no snapshots")
	}
	head = miner.chain.CurrentBlock()
	miner.lastPayload.Store(&nextPayload{gap: 12, feeRecipient: coinbase})
	if built := miner.prebuild(head); built.err != nil {
		t.Fatal(built.err)
	}
	if kept := prebuilt(miner, head.Hash()); kept == nil || len(kept.results) == 0 {
		t.Fatal("no executions kept with snapshots")
	} else if kept.reader != nil {
		t.Error("the build ahead kept a cache with snapshots")
	}
}

// TestKeptGet checks that a build refuses a kept execution that read a header
// value its header has differently, and takes it otherwise.
func TestKeptGet(t *testing.T) {
	slot := uint64(2)
	guess := &types.Header{Time: 24, Difficulty: common.Big1, SlotNumber: &slot, GasLimit: 30_000_000}
	noSlot := func(h *types.Header) { h.SlotNumber = nil }
	for _, tc := range []struct {
		name  string
		reads parallel.HeaderReads
		kept  func(*types.Header) // the set's header, from guess
		build func(*types.Header) // the build's, from the set's
		want  bool
	}{
		{name: "nothing read", reads: 0, build: func(h *types.Header) {
			next := slot + 1
			h.Time, h.MixDigest, h.Difficulty, h.SlotNumber, h.GasLimit = 36, common.Hash{1}, common.Big2, &next, h.GasLimit+1
		}, want: true},
		{name: "time", reads: parallel.ReadTime, want: true},
		{name: "time, later", reads: parallel.ReadTime, build: func(h *types.Header) { h.Time++ }},
		{name: "randomness", reads: parallel.ReadRandom, build: func(h *types.Header) { h.MixDigest = common.Hash{1} }},
		{name: "difficulty", reads: parallel.ReadRandom, build: func(h *types.Header) { h.Difficulty = common.Big2 }},
		{name: "slot", reads: parallel.ReadSlot, want: true},
		{name: "slot, next", reads: parallel.ReadSlot, build: func(h *types.Header) {
			next := slot + 1
			h.SlotNumber = &next
		}},
		{name: "slot, none", reads: parallel.ReadSlot, build: noSlot},
		{name: "slot, none in either", reads: parallel.ReadSlot, kept: noSlot, want: true},
		{name: "gas limit", reads: parallel.ReadGasLimit, want: true},
		{name: "gas limit, higher", reads: parallel.ReadGasLimit, build: func(h *types.Header) { h.GasLimit++ }},
		{name: "gas limit, lower", reads: parallel.ReadGasLimit, build: func(h *types.Header) { h.GasLimit-- }},
	} {
		header := types.CopyHeader(guess)
		if tc.kept != nil {
			tc.kept(header)
		}
		kept := newKeptSet(header, common.Address{})
		tx := types.NewTx(&types.LegacyTx{})
		kept.add(tx.Hash(), new(speculative.Result), tc.reads)
		env := &environment{header: types.CopyHeader(header)}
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
// parent, with the fee recipient, the rules, the fork and the blob base fee
// they had, whatever its gas limit.
func TestKeptUsable(t *testing.T) {
	base := &types.Header{ParentHash: common.Hash{1}, Number: big.NewInt(1), GasLimit: 30_000_000, Time: 50, Difficulty: new(big.Int)}
	at := func(time uint64) *uint64 { return &time }
	// Amsterdam from the start, and a blob parameter fork at 60.
	bpo3 := func(c *params.ChainConfig) {
		schedule := *c.BlobScheduleConfig
		schedule.BPO3 = params.DefaultBPO3BlobConfig
		c.AmsterdamTime, c.BlobScheduleConfig, c.BPO3Time = at(0), &schedule, at(60)
	}
	for _, tc := range []struct {
		name     string
		schedule func(*params.ChainConfig) // a fork at 60
		build    func(*types.Header)
		coinbase common.Address // the build's fee recipient; the set's is the zero address
		excess   uint64         // the blob gas in excess, from Amsterdam
		want     bool
	}{
		{name: "same", want: true},
		{name: "later", build: func(h *types.Header) { h.Time = 60 }, want: true},
		{name: "parent", build: func(h *types.Header) { h.ParentHash = common.Hash{2} }},
		// Executions that read the gas limit are refused one by one (get).
		{name: "gas limit", build: func(h *types.Header) { h.GasLimit++ }, want: true},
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
		// After Amsterdam the latest fork stays Amsterdam: the blob base fee
		// tells.
		{name: "blob schedule after Amsterdam", schedule: bpo3, excess: 10 * params.DefaultPragueBlobConfig.UpdateFraction, build: func(h *types.Header) { h.Time = 60 }},
		{name: "blob schedule after Amsterdam, the same fee", schedule: bpo3, build: func(h *types.Header) { h.Time = 60 }, want: true},
	} {
		config := *params.MergedTestChainConfig
		if tc.schedule != nil {
			tc.schedule(&config)
		}
		kept, build := types.CopyHeader(base), types.CopyHeader(base)
		if config.AmsterdamTime != nil {
			kept.ExcessBlobGas, build.ExcessBlobGas = &tc.excess, &tc.excess
		}
		if tc.build != nil {
			tc.build(build)
		}
		if have := newKeptSet(kept, common.Address{}).usable(&config, build, tc.coinbase); have != tc.want {
			t.Errorf("%s: usable %v, want %v", tc.name, have, tc.want)
		}
	}
}

// TestKeptBlockContext lists what keeps each block context value the same for
// a kept execution and the build applying it: the state, the parent, the
// set's match (usable), a comparison per execution (HeaderReads) or a
// constant. The table must list exactly the context's values, so a new one
// fails the test until it says what keeps it the same. Under the rules of
// Osaka, Amsterdam and Bogota, changing the time, randomness, gas limit,
// excess blob gas or (from Amsterdam on) slot number must change only the
// corresponding field: a cost per state byte that followed the gas limit
// would change too.
func TestKeptBlockContext(t *testing.T) {
	held := map[string]string{
		"CanTransfer":      "a function of the state",
		"Transfer":         "a function of the state",
		"GetHash":          "the parent's ancestors",
		"Coinbase":         "usable",
		"GasLimit":         "HeaderReads",
		"BlockNumber":      "the parent",
		"Time":             "HeaderReads",
		"Difficulty":       "HeaderReads",
		"BaseFee":          "the parent",
		"BlobBaseFee":      "usable",
		"Random":           "HeaderReads",
		"SlotNum":          "HeaderReads",
		"CostPerStateByte": "a constant",
	}
	typ := reflect.TypeFor[vm.BlockContext]()
	for i := range typ.NumField() {
		if name := typ.Field(i).Name; held[name] == "" {
			t.Errorf("block context value %s: not in the table of what keeps it the same", name)
		}
	}
	for name := range held {
		if _, ok := typ.FieldByName(name); !ok {
			t.Errorf("table row %s: not a block context value", name)
		}
	}
	slot, coinbase := uint64(2), common.Address{0xcb}
	changes := map[string]func(*types.Header){
		"Time":     func(h *types.Header) { h.Time++ },
		"Random":   func(h *types.Header) { h.MixDigest = common.Hash{1} },
		"GasLimit": func(h *types.Header) { h.GasLimit *= 10 },
		"SlotNum": func(h *types.Header) {
			next := slot + 1
			h.SlotNumber = &next
		},
		"BlobBaseFee": func(h *types.Header) {
			excess := 10 * params.DefaultPragueBlobConfig.UpdateFraction
			h.ExcessBlobGas = &excess
		},
	}
	for _, fork := range []string{"osaka", "amsterdam", "bogota"} {
		config := forkConfig(fork)
		chain := configChain{config: config}
		base := &types.Header{Number: big.NewInt(1), Time: 24, GasLimit: 30_000_000, Difficulty: new(big.Int), BaseFee: big.NewInt(7), ExcessBlobGas: new(uint64)}
		if config.IsAmsterdam(base.Number, base.Time) {
			base.SlotNumber = &slot // the miner sets none before Amsterdam
		}
		for field, change := range changes {
			if field == "SlotNum" && base.SlotNumber == nil {
				continue
			}
			header := types.CopyHeader(base)
			change(header)
			have := reflect.ValueOf(core.NewEVMBlockContext(header, chain, &coinbase))
			want := reflect.ValueOf(core.NewEVMBlockContext(base, chain, &coinbase))
			for i := range typ.NumField() {
				if f := typ.Field(i); f.Type.Kind() != reflect.Func {
					if differs := !reflect.DeepEqual(have.Field(i).Interface(), want.Field(i).Interface()); differs != (f.Name == field) {
						t.Errorf("%s, another %s: block context value %s differs %v", fork, field, f.Name, differs)
					}
				}
			}
		}
	}
}

// configChain is a chain context with a config only.
type configChain struct {
	core.ChainContext
	config *params.ChainConfig
}

func (c configChain) Config() *params.ChainConfig { return c.config }
