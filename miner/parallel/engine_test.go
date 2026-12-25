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

package parallel

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/speculative"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

var (
	// counterCode increments storage slot 0: SLOAD(0) + 1, SSTORE(0).
	counterCode = common.FromHex("0x60005460010160005500")
	// balanceCode stores the balance of 0xe0: SSTORE(0, BALANCE(0xe0)).
	balanceCode = common.FromHex("0x60e03160005500")
	// coinbaseBalanceCode stores the fee recipient's balance, and the time if
	// the balance isn't zero: SSTORE(0, BALANCE(COINBASE)), then
	// SSTORE(1, TIMESTAMP) unless the balance is zero.
	coinbaseBalanceCode = common.FromHex("0x41318060005515600e57426001555b00")
	// payCode sends 1 wei to 0xe0: CALL(GAS, 0xe0, 1, 0, 0, 0, 0).
	payCode = common.FromHex("0x6000600060006000600160e05af100")
	// create2Code creates a contract with salt 0 and the init code 0x00,
	// which deploys nothing: CREATE2(0, 0, 1, 0).
	create2Code = common.FromHex("0x6000600160006000f55000")
	// destructCode self-destructs to the caller.
	destructCode = common.FromHex("0x33ff")
	// revertCallCode calls 0xe1 with no value, then reverts:
	// CALL(GAS, 0xe1, 0, 0, 0, 0, 0), REVERT(0, 0).
	revertCallCode = common.FromHex("0x6000600060006000600060e15af160006000fd")
	// revertCreateCode creates a contract whose init code reverts:
	// MSTORE(0, PUSH1 0 PUSH1 0 REVERT), CREATE(0, 27, 5).
	revertCreateCode = common.FromHex("0x6460006000fd6000526005601b6000f000")
)

type testEnv struct {
	t        *testing.T
	config   *params.ChainConfig
	chain    *core.BlockChain
	header   *types.Header
	keys     []*ecdsa.PrivateKey
	addrs    []common.Address
	nonces   map[common.Address]uint64
	counter  common.Address
	payer    common.Address // runs payCode
	payee    common.Address // has a balance, no nonce and no code
	coinbase common.Address
}

func newTestEnv(t *testing.T, accounts int) *testEnv {
	return newTestEnvWith(t, params.MergedTestChainConfig, accounts, nil)
}

// newTestEnvWith is newTestEnv on config, with the accounts of extra added to
// the genesis.
func newTestEnvWith(t *testing.T, config *params.ChainConfig, accounts int, extra types.GenesisAlloc) *testEnv {
	env := &testEnv{
		t:        t,
		config:   config,
		nonces:   make(map[common.Address]uint64),
		counter:  common.HexToAddress("0xc0"),
		payer:    common.HexToAddress("0xc1"),
		payee:    common.HexToAddress("0xe0"),
		coinbase: common.HexToAddress("0xcb"),
	}
	alloc := types.GenesisAlloc{
		env.counter: {Code: counterCode, Nonce: 1},
		env.payer:   {Code: payCode, Nonce: 1},
		env.payee:   {Balance: big.NewInt(params.Ether)},
	}
	maps.Copy(alloc, extra)
	for range accounts {
		key, _ := crypto.GenerateKey()
		addr := crypto.PubkeyToAddress(key.PublicKey)
		env.keys = append(env.keys, key)
		env.addrs = append(env.addrs, addr)
		alloc[addr] = types.Account{Balance: big.NewInt(params.Ether)}
	}
	gspec := &core.Genesis{Config: env.config, Alloc: alloc, BaseFee: big.NewInt(params.InitialBaseFee), Difficulty: common.Big0}
	chain, err := core.NewBlockChain(rawdb.NewMemoryDatabase(), gspec, ethash.NewFaker(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(chain.Stop)
	env.chain = chain
	parent := chain.CurrentBlock()
	env.header = &types.Header{
		ParentHash: parent.Hash(),
		Number:     big.NewInt(1),
		GasLimit:   parent.GasLimit,
		Time:       parent.Time + 12,
		Coinbase:   env.coinbase,
		Difficulty: common.Big0,
		BaseFee:    eip1559.CalcBaseFee(env.config, parent),
	}
	if env.config.IsCancun(env.header.Number, env.header.Time) {
		env.header.ExcessBlobGas, env.header.BlobGasUsed = new(uint64), new(uint64)
	}
	return env
}

// tx returns a transaction sending 1 wei from account i to to, at the
// account's next nonce moved by skip.
func (env *testEnv) tx(i int, to common.Address, skip uint64) *txpool.LazyTransaction {
	return env.txValue(i, to, skip, big.NewInt(1))
}

func (env *testEnv) txValue(i int, to common.Address, skip uint64, value *big.Int) *txpool.LazyTransaction {
	return env.txGas(i, to, skip, value, 100_000)
}

// txGas is txValue with gas as the gas limit.
func (env *testEnv) txGas(i int, to common.Address, skip uint64, value *big.Int, gas uint64) *txpool.LazyTransaction {
	from := env.addrs[i]
	tx := types.MustSignNewTx(env.keys[i], types.LatestSigner(env.config), &types.DynamicFeeTx{
		ChainID:   env.config.ChainID,
		Nonce:     env.nonces[from] + skip,
		To:        &to,
		Value:     value,
		Gas:       gas,
		GasFeeCap: big.NewInt(10 * params.GWei),
		GasTipCap: big.NewInt(params.GWei),
	})
	env.nonces[from]++
	return &txpool.LazyTransaction{Hash: tx.Hash(), Tx: tx, Gas: tx.Gas(), Time: tx.Time()}
}

// parent returns a new state of the parent block, and the engine
// configuration on it.
func (env *testEnv) parent(workers int) (*state.StateDB, Config) {
	root := env.chain.CurrentBlock().Root
	sdb, err := env.chain.StateAt(root, common.Big0, 0)
	if err != nil {
		env.t.Fatal(err)
	}
	reader, _ := state.NewBlockExecutionReader(sdb.Reader(), nil, 0)
	if sdb, err = state.NewWithReader(root, sdb.Database(), reader); err != nil {
		env.t.Fatal(err)
	}
	return sdb, Config{
		Workers:     workers,
		ChainConfig: env.config,
		Chain:       env.chain,
		Header:      env.header,
		Coinbase:    env.coinbase,
		Root:        root,
		Database:    sdb.Database(),
		Reader:      reader,
		JumpDests:   core.NewJumpDestCache(),
	}
}

// engine returns a new state of the parent block and an engine on it with
// workers.
func (env *testEnv) engine(workers int) (*state.StateDB, *Engine) {
	env.t.Helper()
	sdb, cfg := env.parent(workers)
	e, err := New(cfg)
	if err != nil {
		env.t.Fatal(err)
	}
	return sdb, e
}

// testBlock is a Block that executes and applies on its state, with the
// verdicts of admit, and counts the transactions it includes.
type testBlock struct {
	env      *testEnv
	state    *state.StateDB
	admit    func(t *Task) (Verdict, error)
	included []int // positions
	applied  []int
	reads    []HeaderReads // of the applied executions
}

func (b *testBlock) State() *state.StateDB { return b.state }

func (b *testBlock) Admit(t *Task) (Verdict, error) {
	if b.admit != nil {
		return b.admit(t)
	}
	return Include, nil
}

func (b *testBlock) rules() params.Rules {
	return b.env.config.Rules(b.env.header.Number, true, b.env.header.Time)
}

func (b *testBlock) Apply(t *Task, r *speculative.Result) error {
	b.state.SetTxContext(t.Lazy().Hash, len(b.included), uint32(len(b.included)+1))
	r.Apply(b.state, b.env.coinbase, b.rules())
	b.included = append(b.included, t.pos)
	b.applied = append(b.applied, t.pos)
	b.reads = append(b.reads, t.HeaderReads())
	return nil
}

func (b *testBlock) Execute(t *Task) bool {
	tx := t.Lazy().Resolve()
	evm := vm.NewEVM(core.NewEVMBlockContext(b.env.header, b.env.chain, &b.env.coinbase), b.state, b.env.config, vm.Config{})
	snap := b.state.Snapshot()
	b.state.SetTxContext(tx.Hash(), len(b.included), uint32(len(b.included)+1))
	_, _, err := core.ApplyTransaction(context.Background(), evm, core.NewGasPool(b.env.header.GasLimit), b.state, b.env.header, tx)
	if err != nil {
		b.state.RevertToSnapshot(snap)
		return errors.Is(err, core.ErrNonceTooLow)
	}
	b.included = append(b.included, t.pos)
	return true
}

// sequential commits tasks to b the way Run does, but executing each.
func sequential(tasks []*Task, b *testBlock) {
	dropped := make(map[common.Address]bool)
	for _, t := range tasks {
		if dropped[t.sender] {
			continue
		}
		switch verdict, err := b.Admit(t); {
		case err != nil || verdict == Stop:
			return
		case verdict == Skip:
			dropped[t.sender] = true
			continue
		}
		if !b.Execute(t) {
			dropped[t.sender] = true
		}
	}
}

// checkSequential executes tasks one by one on the parent state, admitted by
// admit (all if nil), and checks that block included the same n positions and
// reached the same state root.
func checkSequential(t *testing.T, block *testBlock, tasks []*Task, n int, admit func(*testBlock, *Task) (Verdict, error)) {
	t.Helper()
	refState, _ := block.env.parent(1)
	ref := &testBlock{env: block.env, state: refState}
	if admit != nil {
		ref.admit = func(task *Task) (Verdict, error) { return admit(ref, task) }
	}
	sequential(tasks, ref)
	if have, want := block.included, ref.included; !slices.Equal(have, want) {
		t.Errorf("included: have %v, want %v", have, want)
	}
	if len(ref.included) != n {
		t.Errorf("included %d transactions sequentially, want %d", len(ref.included), n)
	}
	if have, want := block.state.IntermediateRoot(block.rules()), refState.IntermediateRoot(ref.rules()); have != want {
		t.Errorf("state root: have %x, want %x", have, want)
	}
}

// versioned reports whether the store holds writes of the task at pos.
func versioned(e *Engine, pos int) bool {
	for i := range e.store.shards {
		sh := &e.store.shards[i]
		sh.mu.RLock()
		for _, vs := range sh.versions {
			for _, v := range vs {
				if v.pos == pos {
					sh.mu.RUnlock()
					return true
				}
			}
		}
		sh.mu.RUnlock()
	}
	return false
}

// watchPublished returns a function waiting until a worker has published the
// writes of the task at a position, which workers do once.
func watchPublished(t *testing.T, e *Engine) func(pos int) {
	var (
		mu        sync.Mutex
		published = make(map[int]chan struct{})
	)
	ch := func(pos int) chan struct{} {
		mu.Lock()
		defer mu.Unlock()
		if published[pos] == nil {
			published[pos] = make(chan struct{})
		}
		return published[pos]
	}
	e.published = func(pos int) { close(ch(pos)) }
	return func(pos int) {
		select {
		case <-ch(pos):
		case <-time.After(10 * time.Second):
			t.Fatalf("no writes of position %d", pos)
		}
	}
}

func TestEngineCommit(t *testing.T) {
	env := newTestEnv(t, 8)
	slot0 := speculative.Key{Addr: env.counter, Field: speculative.Storage}

	state, e := env.engine(4)
	wait := watchPublished(t, e)
	var tasks []*Task
	add := func(lazy *txpool.LazyTransaction, prev *Task) *Task {
		sender, _ := types.Sender(types.LatestSigner(env.config), lazy.Tx)
		t := e.NewTask(lazy, sender, prev)
		tasks = append(tasks, t)
		return t
	}
	add(env.tx(0, env.addrs[1], 0), nil)         // 0: fresh
	first := add(env.tx(2, env.counter, 0), nil) // 1: fresh, increments the counter
	add(env.tx(2, env.counter, 0), first)        // 2: fresh, on the version of 1
	bad := add(env.tx(4, env.addrs[1], 5), nil)  // 3: fails, nonce too high
	add(env.tx(4, env.addrs[1], 5), bad)         // 4: skipped with its sender
	add(env.tx(5, env.counter, 0), nil)          // 5: stale, see mutate
	add(env.tx(6, env.counter, 0), nil)          // 6: stale, after 5

	// Before 5, the block changes the counter behind the engine's back.
	mutate := func(b *testBlock, t *Task) (Verdict, error) {
		if t.pos == 5 {
			b.state.SetState(env.counter, common.Hash{}, common.BigToHash(big.NewInt(100)))
			b.state.Finalise(b.rules())
		}
		return Include, nil
	}
	block := &testBlock{env: env, state: state}
	block.admit = func(t *Task) (Verdict, error) {
		if t.pos == 5 {
			wait(5) // once the engine has published 5's writes
		}
		return mutate(block, t)
	}
	stopped, err := e.Run(tasks, block)
	if stopped || err != nil {
		t.Fatalf("run: stopped %v, err %v", stopped, err)
	}
	want := Stats{Tasks: 7, Applied: 3, Stale: 2, Failed: 1, Skipped: 1}
	have := e.Stats()
	have.Executions, have.Wait = 0, 0
	if have != want {
		t.Errorf("stats: have %+v, want %+v", have, want)
	}
	if v, pos, _ := e.store.read(slot0, math.MaxInt); pos != 2 || v.Hash() != common.BigToHash(big.NewInt(2)) {
		t.Errorf("counter's newest version: position %d, value %x; want 2, 2", pos, v)
	}
	for _, pos := range []int{3, 4, 5, 6} {
		if versioned(e, pos) {
			t.Errorf("writes of position %d not withdrawn", pos)
		}
	}
	// The block is the one executing every transaction makes.
	checkSequential(t, block, tasks, 5, mutate)
	if v := state.GetState(env.counter, common.Hash{}); v != common.BigToHash(big.NewInt(102)) {
		t.Errorf("counter: have %x, want 102", v)
	}
}

// TestEngineRecordAll checks that the committer records the executions it
// runs itself, reading the balances that a transfer and the fees changed,
// with the header values they read. The second and third tasks read those
// balances and execute on the parent state before the first commits, so their
// results are stale whatever the workers' timing; the third reads the time
// only once the fee recipient has a balance.
func TestEngineRecordAll(t *testing.T) {
	reader, feeReader := common.HexToAddress("0xc2"), common.HexToAddress("0xc3")
	env := newTestEnvWith(t, params.MergedTestChainConfig, 3, types.GenesisAlloc{
		reader:    {Code: balanceCode, Nonce: 1},
		feeReader: {Code: coinbaseBalanceCode, Nonce: 1},
	})
	state, cfg := env.parent(4)
	cfg.RecordAll, cfg.TrackHeader = true, true
	e, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	wait := watchPublished(t, e)
	var tasks []*Task
	for i, to := range []common.Address{env.payee, reader, feeReader} {
		tasks = append(tasks, e.NewTask(env.tx(i, to, 0), env.addrs[i], nil))
	}
	block := &testBlock{env: env, state: state}
	block.admit = func(t *Task) (Verdict, error) {
		if t.pos == 0 {
			wait(1) // the second and third executed before the first commits
			wait(2)
		}
		return Include, nil
	}
	if stopped, err := e.Run(tasks, block); stopped || err != nil {
		t.Fatalf("run: stopped %v, err %v", stopped, err)
	}
	want := Stats{Tasks: 3, Applied: 1, Stale: 2, Recorded: 2, Executions: 3}
	have := e.Stats()
	have.Wait = 0
	if have != want {
		t.Errorf("stats: have %+v, want %+v", have, want)
	}
	if !slices.Equal(block.applied, []int{0, 1, 2}) {
		t.Fatalf("applied %v, want [0 1 2]", block.applied)
	}
	if reads := block.reads[2]; reads&ReadTime == 0 {
		t.Errorf("the fee recipient reader's applied execution read header values %b, want the time", reads)
	}
	balance := common.BigToHash(big.NewInt(params.Ether + 1))
	key := speculative.Key{Addr: reader, Field: speculative.Storage}
	if v, pos, _ := e.store.read(key, math.MaxInt); pos != 1 || v.Hash() != balance {
		t.Errorf("reader's newest version: position %d, value %x; want 1, %x", pos, v, balance)
	}
	checkSequential(t, block, tasks, 3, nil)
}

// keepingBlock is a testBlock that keeps the executions it applies.
type keepingBlock struct {
	testBlock
	kept map[common.Hash]*speculative.Result
}

func (b *keepingBlock) Apply(t *Task, r *speculative.Result) error {
	b.kept[t.Lazy().Hash] = r
	return b.testBlock.Apply(t, r)
}

// TestEnginePreset runs tasks with executions made before the run (presets):
// the engine takes one instead of executing its transaction, its sender's next
// task waits for it and reads its writes, and the block executes a task whose
// preset is stale. A preset of a sender the block dropped is left out.
func TestEnginePreset(t *testing.T) {
	env := newTestEnv(t, 2)
	newTask := func(e *Engine, lazy *txpool.LazyTransaction, prev *Task) *Task {
		sender, _ := types.Sender(types.LatestSigner(env.config), lazy.Tx)
		return e.NewTask(lazy, sender, prev)
	}
	// Two increments of the counter, executed in a run of their own.
	first, second := env.tx(0, env.counter, 0), env.tx(1, env.counter, 0)
	state, e := env.engine(1)
	ahead := &keepingBlock{testBlock: testBlock{env: env, state: state}, kept: make(map[common.Hash]*speculative.Result)}
	if _, err := e.Run([]*Task{newTask(e, first, nil), newTask(e, second, nil)}, ahead); err != nil {
		t.Fatal(err)
	}
	if len(ahead.kept) != 2 {
		t.Fatalf("applied %d executions, want 2", len(ahead.kept))
	}

	// The first increment's preset holds. The first sender's next increment
	// waits for it, and reads its write. The second increment's preset, made
	// after the first only, is stale after both.
	next := env.tx(0, env.counter, 0)
	state, cfg := env.parent(1)
	synctest.Test(t, func(t *testing.T) {
		e, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t0 := newTask(e, first, nil)
		t0.SetPreset(ahead.kept[first.Hash])
		t1 := newTask(e, next, t0)
		t2 := newTask(e, second, nil)
		t2.SetPreset(ahead.kept[second.Hash])
		tasks := []*Task{t0, t1, t2}
		block := &testBlock{env: env, state: state}
		if stopped, err := e.Run(tasks, block); stopped || err != nil {
			t.Fatalf("run: stopped %v, err %v", stopped, err)
		}
		want := Stats{Tasks: 3, Applied: 2, Stale: 1, Executions: 1}
		have := e.Stats()
		have.Wait = 0
		if have != want {
			t.Errorf("stats: have %+v, want %+v", have, want)
		}
		checkSequential(t, block, tasks, 3, nil)
		if v := state.GetState(env.counter, common.Hash{}); v != common.BigToHash(big.NewInt(3)) {
			t.Errorf("counter: have %x, want 3", v)
		}
	})

	// The block skips the first increment: its sender's next one is left out
	// with it, though it has a preset.
	state, e = env.engine(1)
	ahead = &keepingBlock{testBlock: testBlock{env: env, state: state}, kept: make(map[common.Hash]*speculative.Result)}
	prev := newTask(e, first, nil)
	if _, err := e.Run([]*Task{prev, newTask(e, next, prev)}, ahead); err != nil {
		t.Fatal(err)
	}
	if ahead.kept[next.Hash] == nil {
		t.Fatal("next increment not applied")
	}
	state, cfg = env.parent(1)
	synctest.Test(t, func(t *testing.T) {
		e, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		wait := watchPublished(t, e)
		t0 := newTask(e, first, nil)
		t1 := newTask(e, next, t0)
		t1.SetPreset(ahead.kept[next.Hash])
		tasks := []*Task{t0, t1}
		admit := func(_ *testBlock, t *Task) (Verdict, error) {
			if t == t0 {
				return Skip, nil
			}
			return Include, nil
		}
		block := &testBlock{env: env, state: state}
		block.admit = func(t *Task) (Verdict, error) {
			if t == t0 {
				wait(1) // once the preset's writes are published
			}
			return admit(block, t)
		}
		if stopped, err := e.Run(tasks, block); stopped || err != nil {
			t.Fatalf("run: stopped %v, err %v", stopped, err)
		}
		if s := e.Stats(); s.Skipped != 2 || s.Applied != 0 {
			t.Errorf("stats: %+v, want 2 skipped", s)
		}
		if versioned(e, 1) {
			t.Error("dropped preset's writes not withdrawn")
		}
		checkSequential(t, block, tasks, 0, admit)
	})
}

// TestEnginePresetWindow checks that workers take a preset within the
// lookahead window only, as any task, and that the run's stop withdraws its
// writes.
func TestEnginePresetWindow(t *testing.T) {
	window := windowSize(2)
	env := newTestEnv(t, window+1)
	newTask := func(e *Engine, lazy *txpool.LazyTransaction) *Task {
		sender, _ := types.Sender(types.LatestSigner(env.config), lazy.Tx)
		return e.NewTask(lazy, sender, nil)
	}
	// Payments at the window's last position and past it, executed ahead.
	edge := []*txpool.LazyTransaction{env.tx(window-1, env.payee, 0), env.tx(window, env.payee, 0)}
	state, e := env.engine(1)
	ahead := &keepingBlock{testBlock: testBlock{env: env, state: state}, kept: make(map[common.Hash]*speculative.Result)}
	if _, err := e.Run([]*Task{newTask(e, edge[0]), newTask(e, edge[1])}, ahead); err != nil {
		t.Fatal(err)
	}

	state, cfg := env.parent(2)
	synctest.Test(t, func(t *testing.T) {
		e, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		var tasks []*Task
		for i := range window - 1 {
			tasks = append(tasks, newTask(e, env.tx(i, env.payee, 0)))
		}
		for _, lazy := range edge {
			task := newTask(e, lazy)
			task.SetPreset(ahead.kept[lazy.Hash])
			tasks = append(tasks, task)
		}
		var inside, past bool
		block := &testBlock{env: env, state: state}
		block.admit = func(*Task) (Verdict, error) {
			synctest.Wait() // until the workers can take no more tasks
			inside, past = versioned(e, window-1), versioned(e, window)
			return Stop, nil
		}
		if stopped, err := e.Run(tasks, block); !stopped || err != nil {
			t.Fatalf("run: stopped %v, err %v", stopped, err)
		}
		if !inside || past {
			t.Errorf("writes published: at the window's last position %v, past it %v; want true, false", inside, past)
		}
		if versioned(e, window-1) {
			t.Error("preset's writes not withdrawn at the stop")
		}
	})
}

// presetBlock is a testBlock that applies a task's preset instead of
// executing it where it holds, as the committer passes every task to Execute
// once it fills sequentially.
type presetBlock struct {
	testBlock
	presets int // presets applied by Execute
}

func (b *presetBlock) Execute(t *Task) bool {
	if r := t.Preset(); r != nil && !r.Stale(b.state) {
		b.presets++
		return b.Apply(t, r) == nil
	}
	return b.testBlock.Execute(t)
}

// TestEnginePresetFallback checks that a task's preset reaches the block once
// the engine fills sequentially: the block changes the counter behind the
// engine's back, so that the calls of it before the task make it fall back.
func TestEnginePresetFallback(t *testing.T) {
	window := windowSize(2)
	env := newTestEnv(t, window+1)
	payment := env.tx(window, env.payee, 0)
	state, e := env.engine(2)
	ahead := &keepingBlock{testBlock: testBlock{env: env, state: state}, kept: make(map[common.Hash]*speculative.Result)}
	sender, _ := types.Sender(types.LatestSigner(env.config), payment.Tx)
	if _, err := e.Run([]*Task{e.NewTask(payment, sender, nil)}, ahead); err != nil {
		t.Fatal(err)
	}

	state, e = env.engine(2)
	var tasks []*Task
	for i := range window {
		lazy := env.tx(i, env.counter, 0)
		sender, _ := types.Sender(types.LatestSigner(env.config), lazy.Tx)
		tasks = append(tasks, e.NewTask(lazy, sender, nil))
	}
	last := e.NewTask(payment, sender, nil)
	last.SetPreset(ahead.kept[payment.Hash])
	tasks = append(tasks, last)
	block := &presetBlock{testBlock: testBlock{env: env, state: state}}
	block.admit = func(t *Task) (Verdict, error) {
		if t.pos == 0 {
			block.state.SetState(env.counter, common.Hash{}, common.BigToHash(big.NewInt(100)))
			block.state.Finalise(block.rules())
		}
		return Include, nil
	}
	if stopped, err := e.Run(tasks, block); stopped || err != nil {
		t.Fatalf("run: stopped %v, err %v", stopped, err)
	}
	if s := e.Stats(); s.Fallbacks != 1 || block.presets != 1 {
		t.Errorf("fallbacks %d, presets applied after them %d; want 1 and 1", s.Fallbacks, block.presets)
	}
	if len(block.included) != len(tasks) {
		t.Errorf("included %d, want %d", len(block.included), len(tasks))
	}
}

// TestEngineRequirements checks the balances a result needs without having
// read them: the sender's, for its gas, and that of an account that may be
// empty, for not being empty. The block changes the balance behind the
// engine's back.
func TestEngineRequirements(t *testing.T) {
	for _, tc := range []struct {
		name     string
		tx       func(env *testEnv) *txpool.LazyTransaction
		change   func(env *testEnv, s *state.StateDB, rules params.Rules)
		included int
	}{
		{
			// The sender keeps a wei, too little for the gas. The call sends
			// no value, so no transfer guard needs the balance.
			name: "gas",
			tx:   func(env *testEnv) *txpool.LazyTransaction { return env.txValue(0, env.counter, 0, common.Big0) },
			change: func(env *testEnv, s *state.StateDB, rules params.Rules) {
				s.SetBalance(env.addrs[0], uint256.NewInt(1), tracing.BalanceChangeUnspecified)
				s.Finalise(rules)
			},
		},
		{
			// The payee becomes empty, and the payer's call costs more. Not
			// finalised, the account stays, as some from before EIP-158 do.
			name: "emptiness",
			tx:   func(env *testEnv) *txpool.LazyTransaction { return env.tx(0, env.payer, 0) },
			change: func(env *testEnv, s *state.StateDB, rules params.Rules) {
				s.SetBalance(env.payee, new(uint256.Int), tracing.BalanceChangeUnspecified)
			},
			included: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, 1)
			lazy := tc.tx(env)
			sender, _ := types.Sender(types.LatestSigner(env.config), lazy.Tx)

			state, e := env.engine(2)
			wait := watchPublished(t, e)
			tasks := []*Task{e.NewTask(lazy, sender, nil)}
			block := &testBlock{env: env, state: state}
			block.admit = func(*Task) (Verdict, error) {
				wait(0)
				tc.change(env, block.state, block.rules())
				return Include, nil
			}
			if stopped, err := e.Run(tasks, block); stopped || err != nil {
				t.Fatalf("run: stopped %v, err %v", stopped, err)
			}
			if have := e.Stats(); have.Stale != 1 {
				t.Errorf("stats: have %+v, want a stale result", have)
			}
			checkSequential(t, block, tasks, tc.included, func(b *testBlock, _ *Task) (Verdict, error) {
				tc.change(env, b.state, b.rules())
				return Include, nil
			})
		})
	}
}

// TestEngineStorageRoot creates a contract, before EIP-6780, at the address of
// a contract with storage that an earlier transaction deleted, and that a
// transfer may have recreated. No version holds a storage root, so an
// execution after the recreation sees the parent's: the block must not
// depend on it, as the creation's collision check did under EIP-7610.
func TestEngineStorageRoot(t *testing.T) {
	shanghai := *params.MergedTestChainConfig
	shanghai.CancunTime, shanghai.PragueTime, shanghai.OsakaTime = nil, nil, nil
	shanghai.BlobScheduleConfig = nil

	factory := common.HexToAddress("0xf0")
	target := crypto.CreateAddress2(factory, common.Hash{}, crypto.Keccak256([]byte{0}))
	extra := types.GenesisAlloc{
		factory: {Code: create2Code, Nonce: 1},
		target:  {Code: destructCode, Nonce: 1, Storage: map[common.Hash]common.Hash{{}: {1}}},
	}
	for _, tc := range []struct {
		name     string
		recreate bool
	}{
		{"deleted", false},
		{"recreated", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnvWith(t, &shanghai, 1, extra)
			state, e := env.engine(2)
			// One sender, so that each execution sees the writes of the
			// ones before.
			var (
				tasks []*Task
				prev  *Task
			)
			add := func(lazy *txpool.LazyTransaction) {
				sender, _ := types.Sender(types.LatestSigner(env.config), lazy.Tx)
				prev = e.NewTask(lazy, sender, prev)
				tasks = append(tasks, prev)
			}
			add(env.txValue(0, target, 0, common.Big0)) // the contract deletes itself
			if tc.recreate {
				add(env.tx(0, target, 0)) // a wei recreates the account
			}
			add(env.txValue(0, factory, 0, common.Big0)) // creation at its address

			block := &testBlock{env: env, state: state}
			if stopped, err := e.Run(tasks, block); stopped || err != nil {
				t.Fatalf("run: stopped %v, err %v", stopped, err)
			}
			checkSequential(t, block, tasks, len(tasks), nil)
			if nonce := state.GetNonce(target); nonce != 1 {
				t.Errorf("created account's nonce: have %d, want 1", nonce)
			}
		})
	}
}

// TestEngineEmptyAccount touches an empty account of the genesis in a frame
// that reverts: by a call with no value, and by a creation at its address. In
// sequential execution the account survives, so a result must not set the
// values the execution left as they were: that would touch the account, and
// finalisation would delete it.
func TestEngineEmptyAccount(t *testing.T) {
	amsterdam := *params.MergedTestChainConfig
	amsterdam.AmsterdamTime = new(uint64)

	var (
		caller  = common.HexToAddress("0xf1")
		called  = common.HexToAddress("0xe1")
		factory = common.HexToAddress("0xf2")
		created = crypto.CreateAddress(factory, 1)
	)
	extra := types.GenesisAlloc{
		caller:  {Code: revertCallCode, Nonce: 1},
		called:  {},
		factory: {Code: revertCreateCode, Nonce: 1},
		created: {},
	}
	for _, tc := range []struct {
		name   string
		config *params.ChainConfig
		to     common.Address
	}{
		{"osaka/call", params.MergedTestChainConfig, caller},
		{"osaka/create", params.MergedTestChainConfig, factory},
		{"amsterdam/call", &amsterdam, caller},
		{"amsterdam/create", &amsterdam, factory},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnvWith(t, tc.config, 1, extra)
			// Amsterdam charges the creation at an empty account 183,600 gas
			// before the creation starts (EIP-8037).
			lazy := env.txGas(0, tc.to, 0, common.Big0, 500_000)
			sender, _ := types.Sender(types.LatestSigner(env.config), lazy.Tx)

			state, e := env.engine(2)
			tasks := []*Task{e.NewTask(lazy, sender, nil)}
			block := &testBlock{env: env, state: state}
			if stopped, err := e.Run(tasks, block); stopped || err != nil {
				t.Fatalf("run: stopped %v, err %v", stopped, err)
			}
			if have := e.Stats(); have.Applied != 1 {
				t.Fatalf("stats: have %+v, want the result applied", have)
			}
			for _, addr := range []common.Address{called, created} {
				if !state.Exist(addr) {
					t.Errorf("empty account %x deleted", addr)
				}
			}
			checkSequential(t, block, tasks, 1, nil)
		})
	}
}

// evictingPool hands out the transactions it holds until they're evicted.
type evictingPool struct {
	mu  sync.Mutex
	txs map[common.Hash]*types.Transaction
}

func (p *evictingPool) Get(hash common.Hash) *types.Transaction {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.txs[hash]
}

func (p *evictingPool) evict(hash common.Hash) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.txs, hash)
}

// TestEngineEvicted evicts a transaction from the pool after a worker executed
// it. The block resolves it again when it admits it, as a sequential fill
// does, and leaves it out: its writes must not stay for later executions.
func TestEngineEvicted(t *testing.T) {
	env := newTestEnv(t, 2)
	state, e := env.engine(2)
	wait := watchPublished(t, e)
	pool := &evictingPool{txs: make(map[common.Hash]*types.Transaction)}
	var tasks []*Task
	for i := range 2 {
		lazy := env.tx(i, env.counter, 0)
		sender, _ := types.Sender(types.LatestSigner(env.config), lazy.Tx)
		pool.txs[lazy.Hash] = lazy.Tx
		lazy.Pool, lazy.Tx = pool, nil // resolved from the pool, as blob transactions are
		tasks = append(tasks, e.NewTask(lazy, sender, nil))
	}
	admit := func(_ *testBlock, t *Task) (Verdict, error) {
		if t.Lazy().Resolve() == nil {
			return Skip, nil
		}
		return Include, nil
	}
	block := &testBlock{env: env, state: state}
	block.admit = func(t *Task) (Verdict, error) {
		if t.pos == 0 {
			wait(0)
			pool.evict(t.Lazy().Hash)
		}
		return admit(block, t)
	}
	if stopped, err := e.Run(tasks, block); stopped || err != nil {
		t.Fatalf("run: stopped %v, err %v", stopped, err)
	}
	if !slices.Equal(block.included, []int{1}) {
		t.Fatalf("included %v, want [1]", block.included)
	}
	if versioned(e, 0) {
		t.Error("writes of the evicted transaction not withdrawn")
	}
	checkSequential(t, block, tasks, 1, admit)
}

// TestEngineLookahead checks that workers stop taking tasks at the window's
// end, before the committer's first result and after a window of them: the
// least window with few workers, their share with many.
func TestEngineLookahead(t *testing.T) {
	for _, tc := range []struct{ workers, window int }{{2, minWindow}, {16, 16 * lookahead}} {
		for _, stop := range []int{0, tc.window} {
			t.Run(fmt.Sprintf("workers=%d/stop=%d", tc.workers, stop), func(t *testing.T) {
				env := newTestEnv(t, 2*tc.window)
				state, cfg := env.parent(tc.workers)
				synctest.Test(t, func(t *testing.T) {
					e, err := New(cfg)
					if err != nil {
						t.Fatal(err)
					}
					var tasks []*Task
					for i := range env.addrs {
						lazy := env.tx(i, env.payee, 0)
						sender, _ := types.Sender(types.LatestSigner(env.config), lazy.Tx)
						tasks = append(tasks, e.NewTask(lazy, sender, nil))
					}
					block := &testBlock{env: env, state: state}
					block.admit = func(task *Task) (Verdict, error) {
						if task.pos < stop {
							return Include, nil
						}
						synctest.Wait() // until the workers can take no more tasks
						return Stop, nil
					}
					if stopped, err := e.Run(tasks, block); !stopped || err != nil {
						t.Fatalf("run: stopped %v, err %v", stopped, err)
					}
					// The window starts at the task the committer last waited for.
					want := max(stop-1, 0) + tc.window
					if have := e.Stats().Executions; have != want {
						t.Errorf("executed %d tasks, want %d", have, want)
					}
				})
			})
		}
	}
}

// TestEngineFallback changes the counter behind the engine's back, so that
// every execution ahead that calls it is stale. When all candidates call it,
// the committer must stop the workers after a window of stale results,
// withdraw their writes and execute the rest sequentially; when every other
// one pays, or the run ends with the window, it must not.
func TestEngineFallback(t *testing.T) {
	for _, workers := range []int{2, 16} { // the least window, and 16 per worker
		for _, record := range []bool{false, true} {
			testEngineFallback(t, workers, record)
		}
	}
}

// testEngineFallback runs the cases with Config.RecordAll set to record: the
// committer then records the payments after the fallback, and executes the
// counter calls without recording them, as the store lacks the counter the
// block holds.
func testEngineFallback(t *testing.T, workers int, record bool) {
	window := windowSize(workers)
	for _, tc := range []struct {
		name  string
		tasks int
		pays  func(pos int) bool // whether the candidate pays, else it calls the counter
		last  int                // the position of the last result taken before the fallback, -1: none
	}{
		{"contended", 3 * window, func(int) bool { return false }, window - 1},
		// An applied result takes back one miss: the misses reach a window in
		// the second one.
		{"near threshold", 3 * window, func(pos int) bool { return pos%window == window-1 }, window + 1},
		// Applied results before the misses don't delay the fallback, and one
		// after a miss takes back that miss.
		{"after payments", 3 * window, func(pos int) bool { return pos < window || pos == window+1 }, 2*window + 1},
		{"mixed", 3 * window, func(pos int) bool { return pos%2 == 1 }, -1},
		{"one window", window, func(int) bool { return false }, -1},
	} {
		t.Run(fmt.Sprintf("workers=%d/record=%v/%s", workers, record, tc.name), func(t *testing.T) {
			env := newTestEnv(t, tc.tasks)
			state, cfg := env.parent(workers)
			cfg.RecordAll = record
			e, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			wait := watchPublished(t, e)
			var tasks []*Task
			calls := 0
			for i := range env.addrs {
				to := env.payee
				if !tc.pays(i) {
					to = env.counter
					calls++
				}
				lazy := env.tx(i, to, 0)
				sender, _ := types.Sender(types.LatestSigner(env.config), lazy.Tx)
				tasks = append(tasks, e.NewTask(lazy, sender, nil))
			}
			withdrawn := false
			block := &testBlock{env: env, state: state}
			block.admit = func(task *Task) (Verdict, error) {
				switch {
				case task.pos == 0:
					block.state.SetState(env.counter, common.Hash{}, common.BigToHash(big.NewInt(100)))
					block.state.Finalise(block.rules())
				case tc.last >= 0 && task.pos == tc.last:
					wait(tc.last + 1) // a write past the fallback's position
				case tc.last >= 0 && task.pos == tc.last+1:
					withdrawn = !versioned(e, tc.last+1)
				}
				return Include, nil
			}
			if stopped, err := e.Run(tasks, block); stopped || err != nil {
				t.Fatalf("run: stopped %v, err %v", stopped, err)
			}
			s := e.Stats()
			if want := min(tc.last+1, 1); s.Fallbacks != want {
				t.Errorf("fallbacks %d, want %d", s.Fallbacks, want)
			}
			if tc.last >= 0 {
				if !withdrawn {
					t.Error("writes past the fallback not withdrawn")
				}
				// Up to the fallback, the committer took every result, and the
				// workers executed less than a window past the last one.
				if s.Applied+s.Stale != tc.last+1 || s.Executions >= tc.last+1+window {
					t.Errorf("applied %d, stale %d, executions %d; want %d results, fewer than %d executions",
						s.Applied, s.Stale, s.Executions, tc.last+1, tc.last+1+window)
				}
			}
			recorded := 0
			for pos := tc.last + 1; record && tc.last >= 0 && pos < tc.tasks; pos++ {
				if tc.pays(pos) {
					recorded++
				}
			}
			if s.Recorded != recorded {
				t.Errorf("recorded %d, want %d", s.Recorded, recorded)
			}
			if len(block.included) != len(tasks) {
				t.Errorf("included %d, want %d", len(block.included), len(tasks))
			}
			if v := state.GetState(env.counter, common.Hash{}); v != common.BigToHash(big.NewInt(int64(100+calls))) {
				t.Errorf("counter: have %x, want %d", v, 100+calls)
			}
		})
	}
}

func TestEngineStop(t *testing.T) {
	errInterrupted := errors.New("interrupted")
	for _, tc := range []struct {
		name    string
		verdict Verdict
		err     error
	}{
		{"full", Stop, nil},
		{"interrupt", Include, errInterrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, 8)
			state, e := env.engine(4)
			wait := watchPublished(t, e)
			var tasks []*Task
			for i := range 6 {
				lazy := env.tx(i, env.counter, 0)
				sender, _ := types.Sender(types.LatestSigner(env.config), lazy.Tx)
				tasks = append(tasks, e.NewTask(lazy, sender, nil))
			}
			block := &testBlock{env: env, state: state}
			block.admit = func(task *Task) (Verdict, error) {
				if task.pos < 3 {
					return Include, nil
				}
				wait(4)
				wait(5)
				return tc.verdict, tc.err
			}
			stopped, err := e.Run(tasks, block)
			if stopped != (tc.verdict == Stop) || err != tc.err {
				t.Fatalf("run: stopped %v, err %v", stopped, err)
			}
			if len(block.included) != 3 {
				t.Errorf("included %v, want the first 3", block.included)
			}
			for pos := 3; pos < 6; pos++ {
				if versioned(e, pos) {
					t.Errorf("writes of position %d not withdrawn", pos)
				}
			}
			// The engine goes on with a new run, from the block as it is.
			block.admit = nil
			lazy := env.tx(6, env.counter, 0)
			sender, _ := types.Sender(types.LatestSigner(env.config), lazy.Tx)
			if stopped, err := e.Run([]*Task{e.NewTask(lazy, sender, nil)}, block); stopped || err != nil {
				t.Fatalf("second run: stopped %v, err %v", stopped, err)
			}
			if v := state.GetState(env.counter, common.Hash{}); v != common.BigToHash(big.NewInt(4)) {
				t.Errorf("counter: have %x, want 4", v)
			}
		})
	}
}
