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

package eth

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
)

// newClonePauseTester creates a chain on the path scheme with the first of the
// given number of blocks imported, and a pauser of its writes.
func newClonePauseTester(t *testing.T, n int) (*clonePauser, *core.BlockChain, []*types.Block) {
	t.Helper()

	gspec := &core.Genesis{Config: params.TestChainConfig, BaseFee: common.Big1}
	_, blocks, _ := core.GenerateChainWithGenesis(gspec, beacon.New(ethash.NewFaker()), n, func(i int, block *core.BlockGen) {
		block.SetCoinbase(common.Address{byte(i)})
	})
	db, err := rawdb.Open(rawdb.NewMemoryDatabase(), rawdb.OpenOptions{Ancient: t.TempDir()})
	if err != nil {
		t.Fatalf("Failed to open the database: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	config := core.DefaultConfig().WithStateScheme(rawdb.PathScheme)
	config.TrieJournalDirectory = t.TempDir()
	chain, err := core.NewBlockChain(db, gspec, beacon.New(ethash.NewFaker()), config)
	if err != nil {
		t.Fatalf("Failed to create the chain: %v", err)
	}
	t.Cleanup(chain.Stop)

	if _, err := chain.InsertChain(blocks[:1]); err != nil {
		t.Fatalf("Failed to import: %v", err)
	}
	return newClonePauser(chain, false), chain, blocks
}

// waitingContext is a context that tells when it is first waited on.
type waitingContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (ctx *waitingContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waiting) })
	return ctx.Context.Done()
}

// importer imports the given blocks in background, reporting the result.
func importer(chain *core.BlockChain, blocks []*types.Block) chan error {
	done := make(chan error, 1)
	go func() {
		_, err := chain.InsertChain(blocks)
		done <- err
	}()
	return done
}

// held checks that the chain mutex is held: a pause with a done context waits
// for a held mutex until it sees the context done, while it takes a free one
// without looking at the context.
func held(t *testing.T, chain *core.BlockChain) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	waiting := &waitingContext{Context: ctx, waiting: make(chan struct{})}
	if _, err := chain.PauseForClone(waiting); !errors.Is(err, context.Canceled) {
		t.Fatalf("Unexpected error of a pause with its context done: %v", err)
	}
	select {
	case <-waiting.waiting:
	default:
		t.Fatal("The chain mutex isn't held")
	}
}

// released checks that the import waiting for a pause ends, now that the pause
// has.
func released(t *testing.T, done chan error) {
	t.Helper()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Failed to import after the pause: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("The pause holds the chain writes")
	}
}

func TestClonePauseLease(t *testing.T) {
	cp, chain, blocks := newClonePauseTester(t, 3)

	res, err := cp.pause(context.Background(), time.Minute, time.Minute)
	if err != nil {
		t.Fatalf("Failed to pause: %v", err)
	}
	if head := chain.CurrentBlock(); uint64(res.Number) != head.Number.Uint64() || res.Hash != head.Hash() {
		t.Fatalf("Unexpected head of the pause: %d %x", res.Number, res.Hash)
	}
	// One pause at a time.
	if _, err := cp.pause(context.Background(), time.Minute, time.Minute); !errors.Is(err, errClonePauseHeld) {
		t.Fatalf("Unexpected error pausing during a pause: %v", err)
	}
	held(t, chain)
	first := cp.current

	done := importer(chain, blocks[1:2])
	if !cp.resume() {
		t.Fatal("A pause resumed before its time is up wasn't held")
	}
	released(t, done)
	// A second resume finds no pause, and another one can be taken.
	if cp.resume() {
		t.Fatal("A pause resumed twice was held")
	}
	next, err := cp.pause(context.Background(), time.Minute, time.Minute)
	if err != nil {
		t.Fatalf("Failed to pause again: %v", err)
	}
	if uint64(next.Number) != blocks[1].NumberU64() {
		t.Fatalf("Unexpected head of the second pause: %d", next.Number)
	}
	// The timer of the first pause, firing late, doesn't end the second.
	cp.expire(first)
	held(t, chain)
	done = importer(chain, blocks[2:])
	if !cp.resume() {
		t.Fatal("The second pause wasn't held")
	}
	released(t, done)
}

func TestClonePauseTaking(t *testing.T) {
	cp, chain, _ := newClonePauseTester(t, 1)

	// A pause given up while getting ready leaves no lease behind.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := cp.pause(ctx, time.Minute, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("Unexpected error of a pause with its context done: %v", err)
	}
	// A pause waiting for the chain writes isn't held yet: a resume doesn't end
	// it. The wait reaches its context once the lease is taken.
	writes, err := chain.PauseForClone(context.Background())
	if err != nil {
		t.Fatalf("Failed to hold the chain writes: %v", err)
	}
	var (
		waiting = &waitingContext{Context: context.Background(), waiting: make(chan struct{})}
		taken   = make(chan error, 1)
	)
	go func() {
		_, err := cp.pause(waiting, time.Minute, time.Minute)
		taken <- err
	}()
	select {
	case <-waiting.waiting:
	case err := <-taken:
		t.Fatalf("Paused without waiting for the chain writes, err: %v", err)
	}
	if cp.resume() {
		t.Fatal("A pause being taken was held")
	}
	writes.Resume()
	if err := <-taken; err != nil {
		t.Fatalf("Failed to pause: %v", err)
	}
	if !cp.resume() {
		t.Fatal("The pause taken wasn't held")
	}
	// Shutdown ends the wait of a pause being taken.
	if writes, err = chain.PauseForClone(context.Background()); err != nil {
		t.Fatalf("Failed to hold the chain writes: %v", err)
	}
	defer writes.Resume()
	waiting = &waitingContext{Context: context.Background(), waiting: make(chan struct{})}
	go func() {
		_, err := cp.pause(waiting, time.Minute, time.Minute)
		taken <- err
	}()
	select {
	case <-waiting.waiting:
	case err := <-taken:
		t.Fatalf("Paused without waiting for the chain writes, err: %v", err)
	}
	cp.close()
	select {
	case err := <-taken:
		if err == nil {
			t.Fatal("A pause was taken at shutdown")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown doesn't end the wait of a pause being taken")
	}
}

func TestClonePauseExpiry(t *testing.T) {
	cp, chain, blocks := newClonePauseTester(t, 2)

	// The pause has a minute to get ready, and expires at once.
	if _, err := cp.pause(context.Background(), time.Minute, time.Nanosecond); err != nil {
		t.Fatalf("Failed to pause: %v", err)
	}
	// The import goes on once the pause expires, which then isn't held.
	released(t, importer(chain, blocks[1:]))
	if cp.resume() {
		t.Fatal("An expired pause was held")
	}
}

func TestClonePauseClose(t *testing.T) {
	cp, chain, blocks := newClonePauseTester(t, 2)

	if _, err := cp.pause(context.Background(), time.Minute, time.Minute); err != nil {
		t.Fatalf("Failed to pause: %v", err)
	}
	held(t, chain)

	done := importer(chain, blocks[1:])
	cp.close()
	released(t, done)
	if cp.resume() {
		t.Fatal("A pause ended at shutdown was held")
	}
	if _, err := cp.pause(context.Background(), time.Minute, time.Minute); !errors.Is(err, errCloneShutdown) {
		t.Fatalf("Unexpected error pausing at shutdown: %v", err)
	}
}

func TestClonePauseIPCOnly(t *testing.T) {
	cp, _, _ := newClonePauseTester(t, 1)

	server := rpc.NewServer()
	defer server.Stop()
	if err := server.RegisterName("admin", NewAdminAPI(&Ethereum{clonePauser: cp})); err != nil {
		t.Fatalf("Failed to register the API: %v", err)
	}
	// Refused over HTTP.
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	client, err := rpc.Dial(httpServer.URL)
	if err != nil {
		t.Fatalf("Failed to dial over HTTP: %v", err)
	}
	defer client.Close()
	var res ClonePauseResult
	if err := client.Call(&res, "admin_pauseForClone"); err == nil || !strings.Contains(err.Error(), "only served over IPC") {
		t.Fatalf("Unexpected pause over HTTP: %v", err)
	}
	// Served in process, as over IPC.
	inproc := rpc.DialInProc(server)
	defer inproc.Close()
	for _, timeout := range []string{"3m", "0s"} {
		if err := inproc.Call(&res, "admin_pauseForClone", timeout); err == nil || !strings.Contains(err.Error(), "out of range") {
			t.Fatalf("Unexpected error pausing with a timeout of %s: %v", timeout, err)
		}
	}
	if err := inproc.Call(&res, "admin_pauseForClone", "soon"); err == nil {
		t.Fatal("A timeout that isn't a duration is accepted")
	}
	if err := inproc.Call(&res, "admin_pauseForClone", "1m"); err != nil {
		t.Fatalf("Failed to pause in process: %v", err)
	}
	cp.lock.Lock()
	timeout := cp.current.timeout
	cp.lock.Unlock()
	if timeout != time.Minute {
		t.Fatalf("Unexpected timeout of the pause: %v", timeout)
	}
	var resumed bool
	if err := client.Call(&resumed, "admin_resumeAfterClone"); err == nil || !strings.Contains(err.Error(), "only served over IPC") {
		t.Fatalf("Unexpected resume over HTTP: %v", err)
	}
	if err := inproc.Call(&resumed, "admin_resumeAfterClone"); err != nil || !resumed {
		t.Fatalf("Failed to resume in process: %v %v", resumed, err)
	}
}

func TestClonePauseNoDatadir(t *testing.T) {
	_, chain, _ := newClonePauseTester(t, 1)

	cp := newClonePauser(chain, true)
	if _, err := cp.pause(context.Background(), time.Minute, time.Minute); !errors.Is(err, errCloneNoDatadir) {
		t.Fatalf("Unexpected error pausing a node without a data directory: %v", err)
	}
}
