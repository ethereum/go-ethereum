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
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/log"
)

const (
	defaultCloneTimeout = 20 * time.Second // How long a pause for a clone is held at most, by default
	maxCloneTimeout     = 2 * time.Minute  // The longest timeout a pause for a clone may ask for
)

var (
	errClonePauseHeld = errors.New("a pause for a clone is already held")
	errCloneShutdown  = errors.New("shutting down")
	errCloneNoDatadir = errors.New("no data directory to copy: the database is in memory")
)

// ClonePauseResult is the head a copy of the database taken during a pause for a
// clone opens at.
type ClonePauseResult struct {
	Number hexutil.Uint64 `json:"number"`
	Hash   common.Hash    `json:"hash"`
}

// clonePauser hands out the pauses of the chain writes for a clone, one at a
// time. A pause is a lease: it ends by itself when its time is up.
type clonePauser struct {
	chain  *core.BlockChain
	memory bool // Whether the database is in memory, with no data directory to copy

	lock       sync.Mutex
	current    *cloneLease        // The lease held or being taken
	closed     bool               // Whether the node is shutting down
	quit       context.Context    // Done at shutdown, ending the wait of a lease being taken
	cancelQuit context.CancelFunc // Ends quit
}

// cloneLease is a pause for a clone held by a client.
type cloneLease struct {
	pause   *core.ClonePause // The pause, nil while being taken
	timeout time.Duration    // How long the pause may be held
	timer   *time.Timer      // Ends the pause when its time is up
}

// newClonePauser creates the pauser of the chain writes.
func newClonePauser(chain *core.BlockChain, memory bool) *clonePauser {
	quit, cancelQuit := context.WithCancel(context.Background())
	return &clonePauser{chain: chain, memory: memory, quit: quit, cancelQuit: cancelQuit}
}

// pause holds the chain writes and returns once the database is consistent on
// disk. A pause ready only after the ready timeout, or after ctx is done, is
// given up; writing the journal and the syncs aren't interrupted, so they can
// overrun it. A pause given out ends by itself after the hold timeout.
func (cp *clonePauser) pause(ctx context.Context, ready time.Duration, hold time.Duration) (*ClonePauseResult, error) {
	if cp.memory {
		return nil, errCloneNoDatadir
	}
	cp.lock.Lock()
	if cp.closed {
		cp.lock.Unlock()
		return nil, errCloneShutdown
	}
	if cp.current != nil {
		cp.lock.Unlock()
		return nil, errClonePauseHeld
	}
	lease := &cloneLease{timeout: hold}
	cp.current = lease
	cp.lock.Unlock()

	ctx, cancel := context.WithTimeout(ctx, ready)
	defer cancel()
	// Shutdown ends the wait too.
	defer context.AfterFunc(cp.quit, cancel)()
	pause, err := cp.chain.PauseForClone(ctx)

	cp.lock.Lock()
	defer cp.lock.Unlock()

	if err == nil && cp.closed {
		pause.Resume()
		err = errCloneShutdown
	}
	if err != nil {
		cp.current = nil
		return nil, err
	}
	lease.pause = pause
	lease.timer = time.AfterFunc(hold, func() { cp.expire(lease) })

	return &ClonePauseResult{
		Number: hexutil.Uint64(pause.Head.Number.Uint64()),
		Hash:   pause.Head.Hash(),
	}, nil
}

// resume ends the pause held, and tells whether there was one. A pause that
// ended before, when its time was up or at shutdown, isn't held: a copy taken
// during it isn't good.
func (cp *clonePauser) resume() bool {
	cp.lock.Lock()
	defer cp.lock.Unlock()

	lease := cp.current
	if lease == nil || lease.pause == nil {
		return false
	}
	cp.end(lease)
	return true
}

// expire ends the pause of the lease when its time is up.
func (cp *clonePauser) expire(lease *cloneLease) {
	cp.lock.Lock()
	defer cp.lock.Unlock()

	if cp.current != lease {
		return // resumed in the meantime
	}
	log.Warn("Pause for a clone expired", "timeout", common.PrettyDuration(lease.timeout))
	cp.end(lease)
}

// close ends the pause held, if any, and refuses new ones.
func (cp *clonePauser) close() {
	cp.lock.Lock()
	defer cp.lock.Unlock()

	if cp.closed {
		return
	}
	cp.closed = true
	cp.cancelQuit()

	if lease := cp.current; lease != nil && lease.pause != nil {
		log.Warn("Ending the pause for a clone at shutdown")
		cp.end(lease)
	}
}

// end ends the pause of the current lease. The lock must be held.
func (cp *clonePauser) end(lease *cloneLease) {
	lease.timer.Stop()
	lease.pause.Resume()
	cp.current = nil
}
