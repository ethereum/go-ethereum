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

package framepool

import (
	"container/heap"
	"errors"
	"math/big"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
)

var (
	// ErrHeadChanged indicates that the pool has no reconciled head for admission.
	ErrHeadChanged = errors.New("framepool head changed during validation")

	// ErrSenderPending rejects a second nonce from an already pooled sender.
	ErrSenderPending = errors.New("sender already has a pending frame transaction")

	// ErrClosed is returned when admission is attempted after Close.
	ErrClosed = errors.New("framepool is closed")
)

// BlockChain provides the chain configuration, the blocks of a reorg and fresh
// state at a header. StateAt must return a disposable state, independent of
// earlier returned states.
type BlockChain interface {
	Config() *params.ChainConfig
	CurrentBlock() *types.Header
	GetBlock(hash common.Hash, number uint64) *types.Block
	StateAt(root common.Hash, number *big.Int, time uint64) (*state.StateDB, error)
}

// frameTx holds the admission inputs. Only the effective tip and heap index
// change on Reset.
type frameTx struct {
	tx           *types.Transaction
	sender       common.Address
	prefix       Prefix
	maxCost      uint256.Int
	feeCap       uint256.Int
	tipCap       uint256.Int
	effectiveTip *big.Int
	index        int // Position in the eviction heap, -1 when not in it
}

// FramePool holds one publicly valid frame transaction per sender. It never
// queues nonce gaps and does not execute operations after the validation prefix.
//
// Admission rejects duplicates and uncompetitive transactions before signature
// verification and simulation, then rechecks pool policy at the atomic commit.
//
// The sender pays the entire fee budget. Blob-carrying frames are not supported.
//
// Capacity eviction prefers the nearest expiry, then the lowest next-block
// effective tip. Deadline equality remains valid. Reset checks every prefix
// and recovers the transactions of blocks that a reorg displaced.
type FramePool struct {
	config         Config
	chain          BlockChain
	signer         types.Signer
	hasPendingAuth func(common.Address) bool
	reserver       txpool.Reserver

	head    atomic.Pointer[types.Header]
	gasTip  atomic.Pointer[uint256.Int]
	state   *state.StateDB // Read state; never passed to simulation.
	baseFee *big.Int       // Next-block fee used only for eviction pricing.

	lock         sync.RWMutex
	simLock      sync.Mutex // Serializes admissions and Reset; readers never wait on it.
	unreconciled bool       // The last Reset could not open the new head state.
	closed       bool
	simulations  atomic.Uint64 // Counts prefix executions, including rejected ones.

	txs       map[common.Address]*frameTx
	all       map[common.Hash]*frameTx // indexed by canonical transaction hash (tx.Hash())
	byPayload map[common.Hash]*frameTx // indexed by exact wire payload hash (tx.PayloadHash())
	slots     uint64
	evict     evictHeap

	txFeed event.Feed
	scope  event.SubscriptionScope
}

var (
	_ txpool.SubPool       = (*FramePool)(nil)
	_ txpool.PayloadLookup = (*FramePool)(nil)
)

// New constructs a frame pool. Init puts it in lockstep with the other subpools.
func New(config Config, chain BlockChain, hasPendingAuth func(common.Address) bool) *FramePool {
	p := &FramePool{
		config: config.sanitize(), chain: chain, signer: types.LatestSigner(chain.Config()),
		hasPendingAuth: hasPendingAuth,
		txs:            make(map[common.Address]*frameTx),
		all:            make(map[common.Hash]*frameTx),
		byPayload:      make(map[common.Hash]*frameTx),
	}
	p.gasTip.Store(new(uint256.Int))
	return p
}

// Filter reports whether this pool handles the transaction.
func (p *FramePool) Filter(tx *types.Transaction) bool { return p.FilterType(tx.Type()) }

// FilterType reports whether this pool handles the transaction type.
func (p *FramePool) FilterType(kind byte) bool { return kind == types.FrameTxType }

// Init installs the reconciled head, read state and address reservation handle.
func (p *FramePool) Init(gasTip uint64, head *types.Header, reserver txpool.Reserver) error {
	if head == nil {
		head = p.chain.CurrentBlock()
	}
	statedb, err := txpool.HeadState(p.chain.Config(), p.chain.StateAt, head)
	if err != nil {
		return err
	}
	p.lock.Lock()
	defer p.lock.Unlock()
	p.reserver, p.state = reserver, statedb
	p.baseFee = eip1559.CalcBaseFee(p.chain.Config(), head)
	p.head.Store(head)
	p.gasTip.Store(uint256.NewInt(gasTip))
	pooltipGauge.Update(int64(gasTip))
	p.updateMetrics()
	return nil
}

// Close terminates event subscriptions and releases every sender reservation.
func (p *FramePool) Close() error {
	p.scope.Close()
	p.lock.Lock()
	defer p.lock.Unlock()

	if !p.closed {
		p.closed = true
		p.clear()
	}
	return nil
}

// SetGasTip updates the tip-cap floor and releases transactions below it.
func (p *FramePool) SetGasTip(tip *big.Int) {
	p.lock.Lock()
	defer p.lock.Unlock()
	newTip := uint256.MustFromBig(tip)
	p.gasTip.Store(newTip)
	for _, entry := range p.txs {
		if entry.tipCap.Lt(newTip) {
			p.remove(entry, true)
			evictedMeter.Mark(1)
		}
	}
	pooltipGauge.Update(tip.Int64())
	p.updateMetrics()
}

// Has reports whether the transaction is currently accepted in the pool.
func (p *FramePool) Has(hash common.Hash) bool {
	return p.Get(hash) != nil
}

// HasPayload reports whether the pool holds a transaction with the given exact
// wire payload hash.
func (p *FramePool) HasPayload(hash common.Hash) bool {
	return p.GetPayload(hash) != nil
}

// Get retrieves a live accepted transaction by canonical transaction hash.
func (p *FramePool) Get(hash common.Hash) *types.Transaction {
	p.lock.RLock()
	defer p.lock.RUnlock()
	if entry := p.all[hash]; entry != nil {
		return entry.tx
	}
	return nil
}

// GetPayload retrieves a live accepted transaction by exact wire payload hash.
func (p *FramePool) GetPayload(hash common.Hash) *types.Transaction {
	p.lock.RLock()
	defer p.lock.RUnlock()
	if entry := p.byPayload[hash]; entry != nil {
		return entry.tx
	}
	return nil
}

// GetRLP retrieves a live transaction's network encoding by exact payload hash.
func (p *FramePool) GetRLP(hash common.Hash, _ uint) []byte {
	tx := p.GetPayload(hash)
	if tx == nil {
		return nil
	}
	encoded, err := rlp.EncodeToBytes(tx)
	if err != nil {
		log.Error("Failed to encode framepool transaction", "hash", hash, "err", err)
		return nil
	}
	return encoded
}

// GetMetadata retrieves a live transaction's type and encoded size by exact
// payload hash.
func (p *FramePool) GetMetadata(hash common.Hash) *txpool.TxMetadata {
	if tx := p.GetPayload(hash); tx != nil {
		return &txpool.TxMetadata{Type: types.FrameTxType, Size: tx.Size(), SizeWithoutBlob: tx.Size()}
	}
	return nil
}

// Pending returns at most one lazy transaction per sender, applying the miner's
// fee and gas constraints independently. Frame transactions carrying blobs are
// not admitted, so the blob-only view is empty.
func (p *FramePool) Pending(filter txpool.PendingFilter) (map[common.Address][]*txpool.LazyTransaction, int) {
	if filter.BlobTxs {
		return nil, 0
	}
	p.lock.RLock()
	defer p.lock.RUnlock()
	pending := make(map[common.Address][]*txpool.LazyTransaction, len(p.txs))
	for sender, entry := range p.txs {
		execRes, stateRes, err := types.FrameTxGasReservation(entry.tx.Frames(), sender)
		if err != nil {
			continue
		}
		if filter.GasLimitCap != 0 && execRes > filter.GasLimitCap {
			continue
		}
		if filter.BaseFee != nil && entry.feeCap.Lt(filter.BaseFee) {
			continue
		}
		if filter.MinTip != nil {
			tip := entry.tipCap
			if filter.BaseFee != nil {
				var available uint256.Int
				available.Sub(&entry.feeCap, filter.BaseFee)
				if available.Lt(&tip) {
					tip = available
				}
			}
			if tip.Lt(filter.MinTip) {
				continue
			}
		}
		pending[sender] = []*txpool.LazyTransaction{{
			Pool: p, Hash: entry.tx.Hash(), PayloadHash: entry.tx.PayloadHash(), Time: entry.tx.Time(),
			GasFeeCap: new(uint256.Int).Set(&entry.feeCap), GasTipCap: new(uint256.Int).Set(&entry.tipCap),
			Gas: execRes, StateGas: stateRes,
		}}
	}
	return pending, len(pending)
}

// SubscribeTransactions notifies subscribers of admissions. A transaction
// recovered after a reorg is admitted like a new one, so both kinds of
// subscribers get the same events, as in the legacy pool.
func (p *FramePool) SubscribeTransactions(ch chan<- core.NewTxsEvent, _ bool) event.Subscription {
	sub := p.txFeed.Subscribe(ch)
	tracked := p.scope.Track(sub)
	if tracked == nil {
		// An untracked subscription could block a concurrent publisher.
		sub.Unsubscribe()
	}
	return tracked
}

// Nonce returns the next nonce after the sender's pending transaction, or the
// sender's head-state nonce. StateDB reads may populate its cache, so take a write lock.
func (p *FramePool) Nonce(addr common.Address) uint64 {
	p.lock.Lock()
	defer p.lock.Unlock()
	if entry := p.txs[addr]; entry != nil {
		return entry.tx.Nonce() + 1
	}
	return p.state.GetNonce(addr)
}

// Stats returns the pending count; framepool never queues transactions.
func (p *FramePool) Stats() (int, int) {
	p.lock.RLock()
	defer p.lock.RUnlock()
	return len(p.txs), 0
}

// Content returns only pending transactions.
func (p *FramePool) Content() (map[common.Address][]*types.Transaction, map[common.Address][]*types.Transaction) {
	p.lock.RLock()
	defer p.lock.RUnlock()
	pending := make(map[common.Address][]*types.Transaction, len(p.txs))
	for sender, entry := range p.txs {
		pending[sender] = []*types.Transaction{entry.tx}
	}
	return pending, make(map[common.Address][]*types.Transaction)
}

// ContentFrom returns the sender's pending transaction, without a queue.
func (p *FramePool) ContentFrom(addr common.Address) ([]*types.Transaction, []*types.Transaction) {
	p.lock.RLock()
	defer p.lock.RUnlock()
	if entry := p.txs[addr]; entry != nil {
		return []*types.Transaction{entry.tx}, nil
	}
	return nil, nil
}

// Status reports pending for a live transaction and unknown otherwise.
func (p *FramePool) Status(hash common.Hash) txpool.TxStatus {
	if p.Has(hash) {
		return txpool.TxStatusPending
	}
	return txpool.TxStatusUnknown
}

// Clear releases all transactions and sender holds.
func (p *FramePool) Clear() {
	p.lock.Lock()
	defer p.lock.Unlock()
	p.clear()
}

func (p *FramePool) clear() {
	for _, entry := range p.txs {
		p.remove(entry, true)
	}
	p.updateMetrics()
}

// insert and remove are the only admission mutation paths. Callers hold the
// write lock and have completed every fallible policy and reservation check.
func (p *FramePool) insert(entry *frameTx) {
	hash := entry.tx.Hash()
	payloadHash := entry.tx.PayloadHash()
	p.txs[entry.sender], p.all[hash], p.byPayload[payloadHash] = entry, entry, entry
	p.slots += numSlots(entry.tx)
	heap.Push(&p.evict, entry)
}

func (p *FramePool) remove(entry *frameTx, release bool) {
	hash := entry.tx.Hash()
	payloadHash := entry.tx.PayloadHash()
	delete(p.txs, entry.sender)
	delete(p.all, hash)
	delete(p.byPayload, payloadHash)
	p.slots -= numSlots(entry.tx)
	heap.Remove(&p.evict, entry.index)
	if release {
		p.reserver.Release(entry.sender)
	}
}

func (p *FramePool) updateMetrics() {
	pendingGauge.Update(int64(len(p.txs)))
	slotusedGauge.Update(int64(p.slots))
}
