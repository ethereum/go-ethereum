// Copyright 2019 The go-ethereum Authors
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

package fetcher

import (
	"errors"
	"fmt"
	"math"
	mrand "math/rand"
	"sort"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"
	"github.com/ethereum/go-ethereum/common/mclock"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/blobpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/params"
)

const (
	// maxTxAnnounces is the maximum number of unique transactions a peer
	// can announce in a short time.
	maxTxAnnounces = 4096

	// maxTxRetrievals is the maximum number of transactions that can be fetched
	// in one request. The rationale for picking 256 is to have a reasonabe lower
	// bound for the transferred data (don't waste RTTs, transfer more meaningful
	// batch sizes), but also have an upper bound on the sequentiality to allow
	// using our entire peerset for deliveries.
	//
	// This number also acts as a failsafe against malicious announces which might
	// cause us to request more data than we'd expect.
	maxTxRetrievals = 256

	// maxTxRetrievalSize is the max number of bytes that delivered transactions
	// should weigh according to the announcements. The 128KB was chosen to limit
	// retrieving a maximum of one blob transaction at a time to minimize hogging
	// a connection between two peers.
	maxTxRetrievalSize = 128 * 1024

	// maxTxUnderpricedSetSize is the size of the underpriced transaction set that
	// is used to track recent transactions that have been dropped so we don't
	// re-request them.
	maxTxUnderpricedSetSize = 32768

	// maxTxUnderpricedTimeout is the max time a transaction should be stuck in the underpriced set.
	maxTxUnderpricedTimeout = 5 * time.Minute

	// txArriveTimeout is the time allowance before an announced transaction is
	// explicitly requested.
	txArriveTimeout = 500 * time.Millisecond

	// txGatherSlack is the interval used to collate almost-expired announces
	// with network fetches.
	txGatherSlack = 100 * time.Millisecond

	// addTxsBatchSize it the max number of transactions to add in a single batch from a peer.
	addTxsBatchSize = 128

	// txOnChainCacheLimit is number of on-chain transactions to keep in a cache to avoid
	// re-fetching them soon after they are mined.
	// Approx 1MB for 30 minutes of transactions at 18 tps
	txOnChainCacheLimit = 32768

	// frameRejectThrottle is the debt a peer incurs per transaction rejected
	// only after executing its validation code (txpool.ErrValidationExecuted).
	// Within the frame policy's 100k gas cap, a worst-case rejection (BLS12-381
	// MSM precompile, cold DELEGATECALLs into large contracts) costs ~3.4-3.9ms
	// of CPU. Debt decays with wall time, so ten times that bounds a peer to
	// roughly 9% of one core.
	frameRejectThrottle = 40 * time.Millisecond

	// maxFrameThrottleChunk bounds the debt one Enqueue call pays by sleeping,
	// after its delivery has been handed back to the fetcher loop. It stays
	// below txFetchTimeout and well below p2p timeouts; the rest carries over.
	maxFrameThrottleChunk = 2 * time.Second

	// frameDebtCeiling is the outstanding debt above which a peer's frame
	// transactions are withheld from the pool, leaving them undelivered for
	// other announcers. It admits one full response of rejections, and bounds
	// the validation work of oversized deliveries. Peers are never dropped.
	frameDebtCeiling = 10 * time.Second

	// maxFrameDebtors bounds the peers whose validation debt is remembered.
	// Debt is keyed by node ID and outlives disconnects until fully decayed,
	// so reconnecting does not discard it; least recently charged peers are
	// forgotten first.
	maxFrameDebtors = 4096

	// frameNodeRejectThrottle is the debt the node as a whole incurs per
	// executed rejection, whichever peer delivered it. The per-peer debt
	// bounds each peer to a share of a core, but not their sum: with enough
	// peers, every one below its own ceiling, the shares add up to several
	// cores. The node-wide debt is charged, decays and is slept off like a
	// peer's, and is held to the same ceiling, so all peers together are
	// bounded to roughly one executed rejection per 5ms: under one core.
	frameNodeRejectThrottle = frameRejectThrottle / 8
)

var (
	// txFetchTimeout is the maximum allotted time to return an explicitly
	// requested transaction.
	txFetchTimeout = 5 * time.Second
)

var errTerminated = errors.New("terminated")

// txAnnounce is the notification of the availability of a batch
// of new transactions in the network.
type txAnnounce struct {
	origin string        // Identifier of the peer originating the notification
	hashes []common.Hash // Batch of transaction hashes being announced
	metas  []txMetadata  // Batch of metadata associated with the hashes
}

// txMetadata provides the extra data transmitted along with the announcement
// for better fetch scheduling.
type txMetadata struct {
	kind    byte   // Transaction consensus type
	size    uint32 // Transaction size in bytes, as announced
	version uint   // Protocol version of the announcing peer
}

// txDeliveryMeta is the metadata of a delivered transaction. eth72 announces
// blob transactions without the blob payload, so both sizes are kept.
type txDeliveryMeta struct {
	kind            byte   // Transaction consensus type
	size            uint32 // Size with blobs
	sizeWithoutBlob uint32 // Size without blobs (eth72)
}

// sizeForVersion returns the size an announcer on the given version advertises.
func (m *txDeliveryMeta) sizeForVersion(version uint) uint32 {
	if m.kind == types.BlobTxType && version >= eth.ETH72 {
		return m.sizeWithoutBlob
	}
	return m.size
}

// blobPayloadSize returns the encoded size of the blob payload omitted (under eth72)
func blobPayloadSize(n int) uint32 {
	const blobRLPSize = params.BlobTxFieldElementsPerBlob*params.BlobTxBytesPerFieldElement + 4
	return uint32(n)*blobRLPSize + 4
}

// txMetadataWithSeq is a wrapper of transaction metadata with an extra field
// tracking the transaction sequence number.
type txMetadataWithSeq struct {
	txMetadata
	seq uint64
}

// txRequest represents an in-flight transaction retrieval request destined to
// a specific peers.
type txRequest struct {
	hashes []common.Hash            // Transactions having been requested
	stolen map[common.Hash]struct{} // Deliveries by someone else (don't re-request)
	time   mclock.AbsTime           // Timestamp of the request
}

// txDelivery is the notification that a batch of transactions have been added
// to the pool and should be untracked.
type txDelivery struct {
	origin    string                   // Identifier of the peer originating the notification
	hashes    []common.Hash            // Batch of transaction hashes having been delivered
	metas     []txDeliveryMeta         // Batch of metadata associated with the delivered hashes
	direct    bool                     // Whether this is a direct reply or a broadcast
	accepted  map[common.Hash]struct{} // Delivered tx hashes newly accepted by the pool
	arrival   mclock.AbsTime           // When the batch reached Enqueue
	violation error                    // Whether we encountered a protocol violation
}

// txDrop is the notification that a peer has disconnected.
type txDrop struct {
	peer string
}

// TxFetcher is responsible for retrieving new transaction based on announcements.
//
// The fetcher operates in 3 stages:
//   - Transactions that are newly discovered are moved into a wait list.
//   - After ~500ms passes, transactions from the wait list that have not been
//     broadcast to us in whole are moved into a queueing area.
//   - When a connected peer doesn't have in-flight retrieval requests, any
//     transaction queued up (and announced by the peer) are allocated to the
//     peer and moved into a fetching status until it's fulfilled or fails.
//
// The invariants of the fetcher are:
//   - Each tracked transaction (hash) must only be present in one of the
//     three stages. This ensures that the fetcher operates akin to a finite
//     state automata and there's no data leak.
//   - Each peer that announced transactions may be scheduled retrievals, but
//     only ever one concurrently. This ensures we can immediately know what is
//     missing from a reply and reschedule it.
type TxFetcher struct {
	notify  chan *txAnnounce
	cleanup chan *txDelivery
	drop    chan *txDrop
	quit    chan struct{}

	txSeq       uint64                             // Unique transaction sequence number
	underpriced *lru.Cache[common.Hash, time.Time] // Transactions discarded as too cheap (don't re-fetch)

	chain          *core.BlockChain                  // Blockchain interface for on-chain checks
	txOnChainCache *lru.Cache[common.Hash, struct{}] // Cache to avoid fetching once the tx gets on chain

	// Stage 1: Waiting lists for newly discovered transactions that might be
	// broadcast without needing explicit request/reply round trips.
	waitlist  map[common.Hash]map[string]struct{}           // Transactions waiting for an potential broadcast
	waittime  map[common.Hash]mclock.AbsTime                // Timestamps when transactions were added to the waitlist
	waitslots map[string]map[common.Hash]*txMetadataWithSeq // Waiting announcements grouped by peer (DoS protection)

	// Stage 2: Queue of transactions that waiting to be allocated to some peer
	// to be retrieved directly.
	announces map[string]map[common.Hash]*txMetadataWithSeq // Set of announced transactions, grouped by origin peer
	announced map[common.Hash]map[string]struct{}           // Set of download locations, grouped by transaction hash

	// Stage 3: Set of transactions currently being retrieved, some which may be
	// fulfilled and some rescheduled. Note, this step shares 'announces' from the
	// previous stage to avoid having to duplicate (need it for DoS checks).
	fetching   map[common.Hash]string              // Transaction set currently being retrieved
	requests   map[string]*txRequest               // In-flight transaction retrievals
	alternates map[common.Hash]map[string]struct{} // In-flight transaction alternate origins if retrieval fails

	// Callbacks
	validateMeta    func(common.Hash, byte) error                          // Validate a tx metadata based on the local txpool
	addTxs          func([]*types.Transaction) []error                     // Insert a batch of transactions into local txpool
	fetchTxs        func(string, []common.Hash) error                      // Retrieves a set of txs from a remote peer
	dropPeer        func(string)                                           // Drops a peer in case of announcement violation
	onAccepted      func(peer string, hashes []common.Hash)                // Optional: notified with accepted tx hashes per peer
	onRequestResult func(peer string, latency time.Duration, timeout bool) // Optional: notified of request latencies and timeouts

	buffer *blobpool.BlobBuffer

	step     chan struct{}    // Notification channel when the fetcher loop iterates
	clock    mclock.Clock     // Monotonic clock or simulated clock for tests
	realTime func() time.Time // Real system time or simulated time for tests
	rand     *mrand.Rand      // Randomizer to use in tests instead of map range loops (soft-random)

	sleep    func(time.Duration)                  // Delivery throttle, replaced in tests to avoid real sleeping
	debtLock sync.Mutex                           // Protects debts and nodeDebt, used outside the fetcher loop
	debts    lru.BasicLRU[string, mclock.AbsTime] // Per-peer deadline, kept across disconnects
	nodeDebt mclock.AbsTime                       // Node-wide deadline
}

// NewTxFetcher creates a transaction fetcher to retrieve transaction
// based on hash announcements.
// Chain can be nil to disable on-chain checks.
func NewTxFetcher(chain *core.BlockChain, validateMeta func(common.Hash, byte) error, addTxs func([]*types.Transaction) []error, fetchTxs func(string, []common.Hash) error,
	dropPeer func(string), onAccepted func(string, []common.Hash), onRequestResult func(string, time.Duration, bool), buffer *blobpool.BlobBuffer) *TxFetcher {
	return NewTxFetcherForTests(chain, validateMeta, addTxs, fetchTxs, dropPeer, onAccepted, onRequestResult, buffer, mclock.System{}, time.Now, nil)
}

// NewTxFetcherForTests is a testing method to mock out the realtime clock with
// a simulated version and the internal randomness with a deterministic one.
// Chain can be nil to disable on-chain checks.
func NewTxFetcherForTests(
	chain *core.BlockChain, validateMeta func(common.Hash, byte) error, addTxs func([]*types.Transaction) []error, fetchTxs func(string, []common.Hash) error, dropPeer func(string), onAccepted func(string, []common.Hash), onRequestResult func(string, time.Duration, bool),
	buffer *blobpool.BlobBuffer, clock mclock.Clock, realTime func() time.Time, rand *mrand.Rand) *TxFetcher {
	return &TxFetcher{
		notify:          make(chan *txAnnounce),
		cleanup:         make(chan *txDelivery),
		drop:            make(chan *txDrop),
		quit:            make(chan struct{}),
		waitlist:        make(map[common.Hash]map[string]struct{}),
		waittime:        make(map[common.Hash]mclock.AbsTime),
		waitslots:       make(map[string]map[common.Hash]*txMetadataWithSeq),
		announces:       make(map[string]map[common.Hash]*txMetadataWithSeq),
		announced:       make(map[common.Hash]map[string]struct{}),
		fetching:        make(map[common.Hash]string),
		requests:        make(map[string]*txRequest),
		alternates:      make(map[common.Hash]map[string]struct{}),
		underpriced:     lru.NewCache[common.Hash, time.Time](maxTxUnderpricedSetSize),
		txOnChainCache:  lru.NewCache[common.Hash, struct{}](txOnChainCacheLimit),
		chain:           chain,
		validateMeta:    validateMeta,
		addTxs:          addTxs,
		fetchTxs:        fetchTxs,
		dropPeer:        dropPeer,
		buffer:          buffer,
		onAccepted:      onAccepted,
		onRequestResult: onRequestResult,
		clock:           clock,
		realTime:        realTime,
		rand:            rand,
		sleep:           time.Sleep,
		debts:           lru.NewBasicLRU[string, mclock.AbsTime](maxFrameDebtors),
	}
}

// Notify announces the fetcher of the potential availability of a new batch of
// transactions in the network. It returns array of hashes decided to be fetched.
func (f *TxFetcher) Notify(peer string, version uint, kinds []byte, sizes []uint32, hashes []common.Hash) ([]common.Hash, error) {
	// Keep track of all the announced transactions
	txAnnounceInMeter.Mark(int64(len(hashes)))

	// Skip any transaction announcements that we already know of, or that we've
	// previously marked as cheap and discarded. This check is of course racy,
	// because multiple concurrent notifies will still manage to pass it, but it's
	// still valuable to check here because it runs concurrent  to the internal
	// loop, so anything caught here is time saved internally.
	var (
		unknownHashes = make([]common.Hash, 0, len(hashes))
		unknownMetas  = make([]txMetadata, 0, len(hashes))

		blobFetchHashes = make([]common.Hash, 0, len(hashes))

		duplicate   int64
		onchain     int64
		underpriced int64
	)
	for i, hash := range hashes {
		err := f.validateMeta(hash, kinds[i])
		if errors.Is(err, txpool.ErrAlreadyKnown) {
			if kinds[i] == types.BlobTxType {
				blobFetchHashes = append(blobFetchHashes, hash)
			}
			duplicate++
			continue
		}
		if err != nil {
			continue
		}

		// check on chain as well (no need to check limbo separately, as chain checks limbo too)
		if _, exist := f.txOnChainCache.Get(hash); exist {
			onchain++
			continue
		}

		if f.isKnownUnderpriced(hash) {
			underpriced++
			continue
		}

		unknownHashes = append(unknownHashes, hash)
		if kinds[i] == types.BlobTxType {
			blobFetchHashes = append(blobFetchHashes, hash)
		}

		// Transaction metadata has been available since eth68, and all
		// legacy eth protocols (prior to eth68) have been deprecated.
		// Therefore, metadata is always expected in the announcement.
		unknownMetas = append(unknownMetas, txMetadata{kind: kinds[i], size: sizes[i], version: version})
	}
	txAnnounceKnownMeter.Mark(duplicate)
	txAnnounceUnderpricedMeter.Mark(underpriced)
	txAnnounceOnchainMeter.Mark(onchain)

	// If anything's left to announce, push it into the internal loop
	if len(unknownHashes) == 0 {
		return blobFetchHashes, nil
	}
	announce := &txAnnounce{origin: peer, hashes: unknownHashes, metas: unknownMetas}
	select {
	case f.notify <- announce:
		return blobFetchHashes, nil
	case <-f.quit:
		return nil, errTerminated
	}
}

// isKnownUnderpriced reports whether a transaction hash was recently found to be underpriced.
func (f *TxFetcher) isKnownUnderpriced(hash common.Hash) bool {
	prevTime, ok := f.underpriced.Peek(hash)
	if ok && prevTime.Before(f.realTime().Add(-maxTxUnderpricedTimeout)) {
		f.underpriced.Remove(hash)
		return false
	}
	return ok
}

type deliveryMetrics struct {
	inMeter          *metrics.Meter
	knownMeter       *metrics.Meter
	underpricedMeter *metrics.Meter
	otherRejectMeter *metrics.Meter
	noCapacityMeter  *metrics.Meter
}

// addBatch ends each pool call at the next frame transaction. A failed
// protocol proof must not buy the peer another batch of proof verifications.
// Keep the single-call fast path for deliveries without frame transactions.
func (f *TxFetcher) addBatch(peer string, poolTxs, blobTxs []*types.Transaction) []error {
	var errs []error
	for i, tx := range poolTxs {
		if tx.Type() != types.FrameTxType {
			continue
		}
		if errs == nil {
			errs = make([]error, 0, len(poolTxs)+len(blobTxs))
		}
		errs = append(errs, f.addTxs(poolTxs[len(errs):i+1])...)
		if errors.Is(errs[i], txpool.ErrInvalidFrameTx) {
			return errs
		}
	}
	if errs == nil {
		errs = f.addTxs(poolTxs)
	} else if len(errs) < len(poolTxs) {
		errs = append(errs, f.addTxs(poolTxs[len(errs):])...)
	}
	return append(errs, f.buffer.AddTx(blobTxs, peer)...)
}

// Enqueue imports a batch of received transaction into the transaction pool
// and the fetcher. This method may be called by both transaction broadcasts and
// direct request replies. The differentiation is important so the fetcher can
// re-schedule missing transactions as soon as possible.
func (f *TxFetcher) Enqueue(peer string, version uint, txs []*types.Transaction, direct bool) error {
	// Note the arrival before processing, so a request's latency doesn't
	// include our own processing time.
	arrival := f.clock.Now()

	var violation error

	metrics := deliveryMetrics{
		inMeter:          txReplyInMeter,
		knownMeter:       txReplyKnownMeter,
		underpricedMeter: txReplyUnderpricedMeter,
		otherRejectMeter: txReplyOtherRejectMeter,
		noCapacityMeter:  txReplyNoCapacityMeter,
	}
	if !direct {
		metrics = deliveryMetrics{
			inMeter:          txBroadcastInMeter,
			knownMeter:       txBroadcastKnownMeter,
			underpricedMeter: txBroadcastUnderpricedMeter,
			otherRejectMeter: txBroadcastOtherRejectMeter,
			noCapacityMeter:  txBroadcastNoCapacityMeter,
		}
	}
	// Keep track of all the propagated transactions
	metrics.inMeter.Mark(int64(len(txs)))

	// Push all the transactions into the pool, tracking underpriced ones to avoid
	// re-requesting them and dropping the peer in case of malicious transfers.
	var (
		added        = make([]common.Hash, 0, len(txs))
		metas        = make([]txDeliveryMeta, 0, len(txs))
		poolAccepted map[common.Hash]struct{} // Only kept for direct replies
		withheld     int                      // Frame transactions not passed to the pool
	)
	if direct {
		poolAccepted = make(map[common.Hash]struct{})
	}
	// proceed in batches
	for i := 0; i < len(txs); i += addTxsBatchSize {
		end := i + addTxsBatchSize
		if end > len(txs) {
			end = len(txs)
		}
		batch := txs[i:end]
		// A peer deep in validation debt, or any peer while the node as a
		// whole is, gets no further validation work, and its frame
		// transactions stay undelivered, so others may supply them.
		if f.chargeFrameDebt(peer, 0) > frameDebtCeiling {
			kept := make([]*types.Transaction, 0, len(batch))
			for _, tx := range batch {
				if tx.Type() == types.FrameTxType {
					withheld++
				} else {
					kept = append(kept, tx)
				}
			}
			batch = kept
		}
		var (
			poolTxs []*types.Transaction
			blobTxs []*types.Transaction
		)
		if version >= eth.ETH72 {
			for _, tx := range batch {
				if tx.Type() == types.BlobTxType {
					blobTxs = append(blobTxs, tx)
				} else {
					poolTxs = append(poolTxs, tx)
				}
			}
		} else {
			poolTxs = batch
		}
		// A bad frame payload stops admission even within this batch. Leave
		// the unprocessed suffix available for retrieval from other peers.
		errs := f.addBatch(peer, poolTxs, blobTxs)
		batch = append(poolTxs, blobTxs...)[:len(errs)]

		hashes := make([]common.Hash, len(batch))
		for j := range batch {
			hashes[j] = batch[j].PayloadHash()
		}
		var accepted []common.Hash
		for j, err := range errs {
			if err == nil {
				accepted = append(accepted, hashes[j])
				// An eth/72 blob tx has only entered the blob buffer here, the
				// pool may still refuse it, so it doesn't count for latency.
				if direct && j < len(poolTxs) {
					poolAccepted[hashes[j]] = struct{}{}
				}
			}
			if errors.Is(err, txpool.ErrInvalidFrameTx) || errors.Is(err, txpool.ErrKZGVerificationError) || errors.Is(err, txpool.ErrSidecarFormatError) {
				// Frame proof or KZG verification failed, terminate transaction processing
				// immediately. Since such verification is computationally expensive, this
				// acts as a defensive measure against potential DoS attacks.
				violation = err
			}
			added = append(added, hashes[j])
			size := uint32(batch[j].Size())
			meta := txDeliveryMeta{
				kind:            batch[j].Type(),
				size:            size,
				sizeWithoutBlob: size,
			}
			if sc := batch[j].BlobTxSidecar(); sc != nil {
				if version >= eth.ETH72 {
					// tx should be delivered without blobs
					meta.size += blobPayloadSize(len(sc.Commitments))
				} else {
					meta.sizeWithoutBlob -= blobPayloadSize(len(sc.Commitments))
				}
			}
			metas = append(metas, meta)
			// Terminate the transaction processing if violation is encountered. All
			// the remaining transactions in response will be silently discarded.
			if violation != nil {
				break
			}
		}
		otherreject, nocapacity, executed := f.handleAddErrors(hashes, errs, metrics)

		// Notify the tracker which txs from this peer were accepted.
		if f.onAccepted != nil && len(accepted) > 0 {
			f.onAccepted(peer, accepted)
		}
		// If more than 25% of the batch was refused, sleep a bit to throttle
		// the peer. Capacity refusals count towards this (the backpressure is
		// intended) but are reported separately.
		if refused := otherreject + nocapacity; refused > int64((len(hashes)+3)/4) {
			if nocapacity > otherreject {
				log.Debug("Peer delivering transactions faster than there is room for", "refused", nocapacity)
			} else {
				log.Debug("Peer delivering stale or invalid transactions", "rejected", otherreject)
			}
			f.sleep(200 * time.Millisecond)
		}
		// Rejections after executing validation code are far costlier than
		// other invalid transactions, so charge the peer proportionally.
		if executed > 0 {
			log.Debug("Peer delivering transactions failing validation", "rejected", executed)
			f.chargeFrameDebt(peer, executed)
		}
		// If we encountered a protocol violation, disconnect this peer.
		if violation != nil {
			break
		}
	}
	select {
	case f.cleanup <- &txDelivery{origin: peer, hashes: added, metas: metas, direct: direct, accepted: poolAccepted, arrival: arrival, violation: violation}:
	case <-f.quit:
		return errTerminated
	}
	if withheld > 0 {
		log.Debug("Withholding frame transactions from indebted peer", "peer", peer, "withheld", withheld)
		txFrameWithheldMeter.Mark(int64(withheld))
	}
	// Pay validation debt only after the delivery is accounted for, so the stall
	// never delays request bookkeeping. Mempool rules may legitimately differ
	// between clients, so peers are throttled, not dropped, for failing them.
	if delay := min(f.chargeFrameDebt(peer, 0), maxFrameThrottleChunk); delay > 0 {
		f.sleep(delay)
	}
	return nil
}

// chargeFrameDebt extends both deadlines for executed rejections and returns
// the longer remaining delay. Sleeping pays debt like any other elapsed time.
func (f *TxFetcher) chargeFrameDebt(peer string, executed int64) time.Duration {
	f.debtLock.Lock()
	defer f.debtLock.Unlock()

	now := f.clock.Now()
	if _, oldest, ok := f.debts.GetOldest(); ok && oldest <= now {
		f.debts.RemoveOldest()
	}
	deadline, ok := f.debts.Peek(peer)
	if executed > 0 {
		deadline = max(now, deadline).Add(time.Duration(executed) * frameRejectThrottle)
		f.debts.Add(peer, deadline)
		f.nodeDebt = max(now, f.nodeDebt).Add(time.Duration(executed) * frameNodeRejectThrottle)
	} else if ok && deadline <= now {
		f.debts.Remove(peer)
	}
	return max(now, deadline, f.nodeDebt).Sub(now)
}

// handleAddErrors tracks pool rejections. Rejections reached after executing
// validation code are additionally counted in executed.
func (f *TxFetcher) handleAddErrors(txs []common.Hash, errs []error, metrics deliveryMetrics) (otherreject, nocapacity, executed int64) {
	var (
		duplicate   int64
		underpriced int64
	)
	for i, err := range errs {
		if errors.Is(err, txpool.ErrValidationExecuted) {
			executed++
		}
		// Track a few interesting failure types
		switch {
		case err == nil: // Noop, but need to handle to not count these

		case errors.Is(err, txpool.ErrAlreadyKnown):
			duplicate++

		// Track the transaction hash if the price is too low for us.
		// Avoid re-request this transaction when we receive another
		// announcement.
		case errors.Is(err, txpool.ErrUnderpriced) || errors.Is(err, txpool.ErrReplaceUnderpriced) || errors.Is(err, txpool.ErrTxGasPriceTooLow):
			f.underpriced.Add(txs[i], f.realTime())
			underpriced++

		// Refused for lack of room, not for anything wrong with the tx. It is
		// not added to the underpriced set, so it can be fetched again when
		// announced again.
		case errors.Is(err, txpool.ErrOutOfCapacity):
			nocapacity++

		default:
			otherreject++
		}
	}
	metrics.knownMeter.Mark(duplicate)
	metrics.underpricedMeter.Mark(underpriced)
	metrics.otherRejectMeter.Mark(otherreject)
	metrics.noCapacityMeter.Mark(nocapacity)
	return otherreject, nocapacity, executed
}

// Drop should be called when a peer disconnects. It cleans up all the internal
// data structures of the given node, except its validation debt, which must
// survive a reconnect.
func (f *TxFetcher) Drop(peer string) error {
	select {
	case f.drop <- &txDrop{peer: peer}:
		return nil
	case <-f.quit:
		return errTerminated
	}
}

// Start boots up the announcement based synchroniser, accepting and processing
// hash notifications and block fetches until termination requested.
func (f *TxFetcher) Start() {
	go f.loop()
}

// Stop terminates the announcement based synchroniser, canceling all pending
// operations.
func (f *TxFetcher) Stop() {
	close(f.quit)
}

func (f *TxFetcher) loop() {
	var (
		waitTimer    = new(mclock.Timer)
		timeoutTimer = new(mclock.Timer)

		waitTrigger    = make(chan struct{}, 1)
		timeoutTrigger = make(chan struct{}, 1)

		oldHead *types.Header
	)

	// Subscribe to chain events to know when transactions are added to chain
	var headEventCh chan core.ChainEvent
	if f.chain != nil {
		headEventCh = make(chan core.ChainEvent, 10)
		sub := f.chain.SubscribeChainEvent(headEventCh)
		if sub != nil {
			defer sub.Unsubscribe()
		}
	}

	for {
		txs, errs := f.buffer.Flush()
		f.handleAddErrors(txs, errs, deliveryMetrics{
			inMeter:          txReplyInMeter,
			knownMeter:       txReplyKnownMeter,
			underpricedMeter: txReplyUnderpricedMeter,
			otherRejectMeter: txReplyOtherRejectMeter,
			noCapacityMeter:  txReplyNoCapacityMeter,
		})

		select {
		case ann := <-f.notify:
			// Drop part of the new announcements if there are too many accumulated.
			// Note, we could but do not filter already known transactions here as
			// the probability of something arriving between this call and the pre-
			// filter outside is essentially zero.
			used := len(f.waitslots[ann.origin]) + len(f.announces[ann.origin])
			if used >= maxTxAnnounces {
				// This can happen if a set of transactions are requested but not
				// all fulfilled, so the remainder are rescheduled without the cap
				// check. Should be fine as the limit is in the thousands and the
				// request size in the hundreds.
				txAnnounceDOSMeter.Mark(int64(len(ann.hashes)))
				break
			}
			want := used + len(ann.hashes)
			if want > maxTxAnnounces {
				txAnnounceDOSMeter.Mark(int64(want - maxTxAnnounces))

				ann.hashes = ann.hashes[:maxTxAnnounces-used]
				ann.metas = ann.metas[:maxTxAnnounces-used]
			}
			// All is well, schedule the remainder of the transactions
			var (
				idleWait   = len(f.waittime) == 0
				_, oldPeer = f.announces[ann.origin]
				hasBlob    bool

				// nextSeq returns the next available sequence number for tagging
				// transaction announcement and also bump it internally.
				nextSeq = func() uint64 {
					seq := f.txSeq
					f.txSeq++
					return seq
				}
			)
			for i, hash := range ann.hashes {
				// If the transaction is already downloading, add it to the list
				// of possible alternates (in case the current retrieval fails) and
				// also account it for the peer.
				if f.alternates[hash] != nil {
					f.alternates[hash][ann.origin] = struct{}{}

					// Stage 2 and 3 share the set of origins per tx
					if announces := f.announces[ann.origin]; announces != nil {
						announces[hash] = &txMetadataWithSeq{
							txMetadata: ann.metas[i],
							seq:        nextSeq(),
						}
					} else {
						f.announces[ann.origin] = map[common.Hash]*txMetadataWithSeq{
							hash: {
								txMetadata: ann.metas[i],
								seq:        nextSeq(),
							},
						}
					}
					continue
				}
				// If the transaction is not downloading, but is already queued
				// from a different peer, track it for the new peer too.
				if f.announced[hash] != nil {
					f.announced[hash][ann.origin] = struct{}{}

					// Stage 2 and 3 share the set of origins per tx
					if announces := f.announces[ann.origin]; announces != nil {
						announces[hash] = &txMetadataWithSeq{
							txMetadata: ann.metas[i],
							seq:        nextSeq(),
						}
					} else {
						f.announces[ann.origin] = map[common.Hash]*txMetadataWithSeq{
							hash: {
								txMetadata: ann.metas[i],
								seq:        nextSeq(),
							},
						}
					}
					continue
				}
				// If the transaction is already known to the fetcher, but not
				// yet downloading, add the peer as an alternate origin in the
				// waiting list.
				if f.waitlist[hash] != nil {
					// Ignore double announcements from the same peer. This is
					// especially important if metadata is also passed along to
					// prevent malicious peers flip-flopping good/bad values.
					if _, ok := f.waitlist[hash][ann.origin]; ok {
						continue
					}
					f.waitlist[hash][ann.origin] = struct{}{}

					if waitslots := f.waitslots[ann.origin]; waitslots != nil {
						waitslots[hash] = &txMetadataWithSeq{
							txMetadata: ann.metas[i],
							seq:        nextSeq(),
						}
					} else {
						f.waitslots[ann.origin] = map[common.Hash]*txMetadataWithSeq{
							hash: {
								txMetadata: ann.metas[i],
								seq:        nextSeq(),
							},
						}
					}
					continue
				}
				// Transaction unknown to the fetcher, insert it into the waiting list
				f.waitlist[hash] = map[string]struct{}{ann.origin: {}}

				// Assign the current timestamp as the wait time, but for blob transactions,
				// skip the wait time since they are only announced.
				if ann.metas[i].kind != types.BlobTxType {
					f.waittime[hash] = f.clock.Now()
				} else {
					hasBlob = true
					f.waittime[hash] = f.clock.Now() - mclock.AbsTime(txArriveTimeout)
				}
				if waitslots := f.waitslots[ann.origin]; waitslots != nil {
					waitslots[hash] = &txMetadataWithSeq{
						txMetadata: ann.metas[i],
						seq:        nextSeq(),
					}
				} else {
					f.waitslots[ann.origin] = map[common.Hash]*txMetadataWithSeq{
						hash: {
							txMetadata: ann.metas[i],
							seq:        nextSeq(),
						},
					}
				}
			}
			// If a new item was added to the waitlist, schedule it into the fetcher
			if hasBlob || (idleWait && len(f.waittime) > 0) {
				f.rescheduleWait(waitTimer, waitTrigger)
			}
			// If this peer is new and announced something already queued, maybe
			// request transactions from them
			if !oldPeer && len(f.announces[ann.origin]) > 0 {
				f.scheduleFetches(timeoutTimer, timeoutTrigger, map[string]struct{}{ann.origin: {}})
			}

		case <-waitTrigger:
			// At least one transaction's waiting time ran out, push all expired
			// ones into the retrieval queues
			actives := make(map[string]struct{})
			for hash, instance := range f.waittime {
				if time.Duration(f.clock.Now()-instance)+txGatherSlack > txArriveTimeout {
					// Transaction expired without propagation, schedule for retrieval
					if f.announced[hash] != nil {
						panic("announce tracker already contains waitlist item")
					}
					f.announced[hash] = f.waitlist[hash]
					for peer := range f.waitlist[hash] {
						if announces := f.announces[peer]; announces != nil {
							announces[hash] = f.waitslots[peer][hash]
						} else {
							f.announces[peer] = map[common.Hash]*txMetadataWithSeq{hash: f.waitslots[peer][hash]}
						}
						delete(f.waitslots[peer], hash)
						if len(f.waitslots[peer]) == 0 {
							delete(f.waitslots, peer)
						}
						actives[peer] = struct{}{}
					}
					delete(f.waittime, hash)
					delete(f.waitlist, hash)
				}
			}
			// If transactions are still waiting for propagation, reschedule the wait timer
			if len(f.waittime) > 0 {
				f.rescheduleWait(waitTimer, waitTrigger)
			}
			// If any peers became active and are idle, request transactions from them
			if len(actives) > 0 {
				f.scheduleFetches(timeoutTimer, timeoutTrigger, actives)
			}

		case <-timeoutTrigger:
			// Clean up any expired retrievals and avoid re-requesting them from the
			// same peer (either overloaded or malicious, useless in both cases). We
			// could also penalize (Drop), but there's nothing to gain, and if could
			// possibly further increase the load on it.
			for peer, req := range f.requests {
				// Skip the requests that have already timed out and are kept
				// dangling, so that they are counted only once.
				if req.hashes == nil {
					continue
				}
				if time.Duration(f.clock.Now()-req.time)+txGatherSlack > txFetchTimeout {
					txRequestTimeoutMeter.Mark(int64(len(req.hashes)))

					// Reschedule all the not-yet-delivered fetches to alternate peers
					for _, hash := range req.hashes {
						// Skip rescheduling hashes already delivered by someone else
						if req.stolen != nil {
							if _, ok := req.stolen[hash]; ok {
								continue
							}
						}
						// Move the delivery back from fetching to queued
						if _, ok := f.announced[hash]; ok {
							panic("announced tracker already contains alternate item")
						}
						if f.alternates[hash] != nil { // nil if tx was broadcast during fetch
							f.announced[hash] = f.alternates[hash]
						}
						delete(f.announced[hash], peer)
						if len(f.announced[hash]) == 0 {
							delete(f.announced, hash)
						}
						delete(f.announces[peer], hash)
						delete(f.alternates, hash)
						delete(f.fetching, hash)
					}
					if len(f.announces[peer]) == 0 {
						delete(f.announces, peer)
					}
					// Keep track of the request as dangling, but never expire
					f.requests[peer].hashes = nil
					txFetcherSlowPeers.Inc(1)
					if f.onRequestResult != nil {
						f.onRequestResult(peer, txFetchTimeout, true)
					}
				}
			}
			// Schedule a new transaction retrieval
			f.scheduleFetches(timeoutTimer, timeoutTrigger, nil)

			// No idea if we scheduled something or not, trigger the timer if needed
			// TODO(karalabe): this is kind of lame, can't we dump it into scheduleFetches somehow?
			f.rescheduleTimeout(timeoutTimer, timeoutTrigger)

		case delivery := <-f.cleanup:
			// Independent if the delivery was direct or broadcast, remove all
			// traces of the hash from internal trackers. That said, compare any
			// advertised metadata with the real ones and drop bad peers.
			for i, hash := range delivery.hashes {
				if _, ok := f.waitlist[hash]; ok {
					for peer, txset := range f.waitslots {
						if meta := txset[hash]; meta != nil {
							if delivery.metas[i].kind != meta.kind {
								log.Warn("Announced transaction type mismatch", "peer", peer, "tx", hash, "type", delivery.metas[i].kind, "ann", meta.kind)
								f.dropPeer(peer)
							} else if size := delivery.metas[i].sizeForVersion(meta.version); size != meta.size {
								if math.Abs(float64(size)-float64(meta.size)) > 8 {
									log.Warn("Announced transaction size mismatch", "peer", peer, "tx", hash, "size", size, "ann", meta.size)

									// Announcing a size that disagrees with the transaction served is a
									// protocol violation, so the peer is dropped. Due to the RLP vs consensus
									// format messyness, a few bytes of wiggle-room are tolerated: a difference
									// of 8 bytes or less is neither warned about nor dropped for, which is why
									// this branch is guarded above.
									//
									// TODO(karalabe): Get rid of this relaxation when clients are proven stable.
									f.dropPeer(peer)
								}
							}
						}
						delete(txset, hash)
						if len(txset) == 0 {
							delete(f.waitslots, peer)
						}
					}
					delete(f.waitlist, hash)
					delete(f.waittime, hash)
				} else {
					for peer, txset := range f.announces {
						if meta := txset[hash]; meta != nil {
							if delivery.metas[i].kind != meta.kind {
								log.Warn("Announced transaction type mismatch", "peer", peer, "tx", hash, "type", delivery.metas[i].kind, "ann", meta.kind)
								f.dropPeer(peer)
							} else if size := delivery.metas[i].sizeForVersion(meta.version); size != meta.size {
								if math.Abs(float64(size)-float64(meta.size)) > 8 {
									log.Warn("Announced transaction size mismatch", "peer", peer, "tx", hash, "size", size, "ann", meta.size)

									// Announcing a size that disagrees with the transaction served is a
									// protocol violation, so the peer is dropped. Due to the RLP vs consensus
									// format messyness, a few bytes of wiggle-room are tolerated: a difference
									// of 8 bytes or less is neither warned about nor dropped for, which is why
									// this branch is guarded above.
									//
									// TODO(karalabe): Get rid of this relaxation when clients are proven stable.
									f.dropPeer(peer)
								}
							}
						}
						delete(txset, hash)
						if len(txset) == 0 {
							delete(f.announces, peer)
						}
					}
					delete(f.announced, hash)
					delete(f.alternates, hash)

					// If a transaction currently being fetched from a different
					// origin was delivered (delivery stolen), mark it so the
					// actual delivery won't double schedule it.
					if origin, ok := f.fetching[hash]; ok && (origin != delivery.origin || !delivery.direct) {
						stolen := f.requests[origin].stolen
						if stolen == nil {
							f.requests[origin].stolen = make(map[common.Hash]struct{})
							stolen = f.requests[origin].stolen
						}
						stolen[hash] = struct{}{}
					}
					delete(f.fetching, hash)
				}
			}
			// Even if a request timed out, a provably invalid payload is a
			// protocol violation.
			if delivery.violation != nil {
				log.Warn("Disconnect peer for protocol violation", "peer", delivery.origin, "error", delivery.violation)
				f.dropPeer(delivery.origin)
			}
			// In case of a direct delivery, also reschedule anything missing
			// from the original query
			if delivery.direct {
				// Mark the requesting successful (independent of individual status)
				txRequestDoneMeter.Mark(int64(len(delivery.hashes)))

				// Make sure something was pending, nuke it
				req := f.requests[delivery.origin]
				if req == nil {
					log.Warn("Unexpected transaction delivery", "peer", delivery.origin)
					break
				}
				// A reply counts for latency only if the pool accepted a tx we
				// asked this peer for. Unrequested or rejected txs earn nothing.
				acceptedRequested := false
				for _, hash := range req.hashes {
					if _, ok := delivery.accepted[hash]; ok {
						acceptedRequested = true
						break
					}
				}
				if req.hashes == nil {
					txFetcherSlowPeers.Dec(1)
					txFetcherSlowWait.Update(time.Duration(f.clock.Now() - req.time).Nanoseconds())
				} else if f.onRequestResult != nil && acceptedRequested && delivery.arrival > req.time {
					// Measure the latency until the reply reached Enqueue,
					// skipping replies older than the request. A request that
					// timed out was reported at its timeout.
					f.onRequestResult(delivery.origin, time.Duration(delivery.arrival-req.time), false)
				}
				delete(f.requests, delivery.origin)

				// Anything not delivered should be re-scheduled (with or without
				// this peer, depending on the response cutoff)
				delivered := make(map[common.Hash]struct{})
				for _, hash := range delivery.hashes {
					delivered[hash] = struct{}{}
				}
				cutoff := len(req.hashes) // If nothing is delivered, assume everything is missing, don't retry!!!
				for i, hash := range req.hashes {
					if _, ok := delivered[hash]; ok {
						cutoff = i
					}
				}
				// Reschedule missing hashes from alternates, not-fulfilled from alt+self
				for i, hash := range req.hashes {
					// Skip rescheduling hashes already delivered by someone else
					if req.stolen != nil {
						if _, ok := req.stolen[hash]; ok {
							continue
						}
					}
					if _, ok := delivered[hash]; !ok {
						if i < cutoff {
							delete(f.alternates[hash], delivery.origin)
							delete(f.announces[delivery.origin], hash)
							if len(f.announces[delivery.origin]) == 0 {
								delete(f.announces, delivery.origin)
							}
						}
						if len(f.alternates[hash]) > 0 {
							if _, ok := f.announced[hash]; ok {
								panic(fmt.Sprintf("announced tracker already contains alternate item: %v", f.announced[hash]))
							}
							f.announced[hash] = f.alternates[hash]
						}
					}
					delete(f.alternates, hash)
					delete(f.fetching, hash)
				}
				// Something was delivered, try to reschedule requests
				f.scheduleFetches(timeoutTimer, timeoutTrigger, nil) // Partial delivery may enable others to deliver too
			}

		case drop := <-f.drop:
			// A peer was dropped, remove all traces of it
			if _, ok := f.waitslots[drop.peer]; ok {
				for hash := range f.waitslots[drop.peer] {
					delete(f.waitlist[hash], drop.peer)
					if len(f.waitlist[hash]) == 0 {
						delete(f.waitlist, hash)
						delete(f.waittime, hash)
					}
				}
				delete(f.waitslots, drop.peer)
				if len(f.waitlist) > 0 {
					f.rescheduleWait(waitTimer, waitTrigger)
				}
			}
			// Clean up any active requests
			var request *txRequest
			if request = f.requests[drop.peer]; request != nil {
				for _, hash := range request.hashes {
					// Skip rescheduling hashes already delivered by someone else
					if request.stolen != nil {
						if _, ok := request.stolen[hash]; ok {
							continue
						}
					}
					// Undelivered hash, reschedule if there's an alternative origin available
					delete(f.alternates[hash], drop.peer)
					if len(f.alternates[hash]) == 0 {
						delete(f.alternates, hash)
					} else {
						f.announced[hash] = f.alternates[hash]
						delete(f.alternates, hash)
					}
					delete(f.fetching, hash)
				}
				if request.hashes == nil {
					txFetcherSlowPeers.Dec(1)
					txFetcherSlowWait.Update(time.Duration(f.clock.Now() - request.time).Nanoseconds())
				}
				delete(f.requests, drop.peer)
			}
			// Clean up general announcement tracking
			if _, ok := f.announces[drop.peer]; ok {
				for hash := range f.announces[drop.peer] {
					delete(f.announced[hash], drop.peer)
					if len(f.announced[hash]) == 0 {
						delete(f.announced, hash)
					}
					delete(f.alternates[hash], drop.peer)
					if len(f.alternates[hash]) == 0 {
						delete(f.alternates, hash)
					}
				}
				delete(f.announces, drop.peer)
			}
			// If a request was cancelled, check if anything needs to be rescheduled
			if request != nil {
				f.scheduleFetches(timeoutTimer, timeoutTrigger, nil)
				f.rescheduleTimeout(timeoutTimer, timeoutTrigger)
			}

		case ev := <-headEventCh:
			// New head(s) added
			newHead := ev.Header
			if oldHead != nil && newHead.ParentHash != oldHead.Hash() {
				// Reorg or setHead detected, clear the cache. We could be smarter here and
				// only remove/add the diff, but this is simpler and not being exact here
				// only results in a few more fetches.
				f.txOnChainCache.Purge()
			}
			oldHead = newHead
			// Add all transactions from the new block to the on-chain cache
			for _, tx := range ev.Transactions {
				f.txOnChainCache.Add(tx.PayloadHash(), struct{}{})
			}

		case <-f.quit:
			return
		}
		// No idea what happened, but bump some sanity metrics
		txFetcherWaitingPeers.Update(int64(len(f.waitslots)))
		txFetcherWaitingHashes.Update(int64(len(f.waitlist)))
		txFetcherQueueingPeers.Update(int64(len(f.announces) - len(f.requests)))
		txFetcherQueueingHashes.Update(int64(len(f.announced)))
		txFetcherFetchingPeers.Update(int64(len(f.requests)))
		txFetcherFetchingHashes.Update(int64(len(f.fetching)))

		// Loop did something, ping the step notifier if needed (tests)
		if f.step != nil {
			f.step <- struct{}{}
		}
	}
}

// rescheduleWait iterates over all the transactions currently in the waitlist
// and schedules the movement into the fetcher for the earliest.
//
// The method has a granularity of 'txGatherSlack', since there's not much point in
// spinning over all the transactions just to maybe find one that should trigger
// a few ms earlier.
func (f *TxFetcher) rescheduleWait(timer *mclock.Timer, trigger chan struct{}) {
	if *timer != nil {
		(*timer).Stop()
	}
	now := f.clock.Now()

	earliest := now
	for _, instance := range f.waittime {
		if earliest > instance {
			earliest = instance
			if txArriveTimeout-time.Duration(now-earliest) < txGatherSlack {
				break
			}
		}
	}
	*timer = f.clock.AfterFunc(txArriveTimeout-time.Duration(now-earliest), func() {
		trigger <- struct{}{}
	})
}

// rescheduleTimeout iterates over all the transactions currently in flight and
// schedules a cleanup run when the first would trigger.
//
// The method has a granularity of 'txGatherSlack', since there's not much point in
// spinning over all the transactions just to maybe find one that should trigger
// a few ms earlier.
//
// This method is a bit "flaky" "by design". In theory the timeout timer only ever
// should be rescheduled if some request is pending. In practice, a timeout will
// cause the timer to be rescheduled every 5 secs (until the peer comes through or
// disconnects). This is a limitation of the fetcher code because we don't track
// pending requests and timed out requests separately. Without double tracking, if
// we simply didn't reschedule the timer on all-timeout then the timer would never
// be set again since len(request) > 0 => something's running.
func (f *TxFetcher) rescheduleTimeout(timer *mclock.Timer, trigger chan struct{}) {
	if *timer != nil {
		(*timer).Stop()
	}
	now := f.clock.Now()

	earliest := now
	for _, req := range f.requests {
		// If this request already timed out, skip it altogether
		if req.hashes == nil {
			continue
		}
		if earliest > req.time {
			earliest = req.time
			if txFetchTimeout-time.Duration(now-earliest) < txGatherSlack {
				break
			}
		}
	}
	*timer = f.clock.AfterFunc(txFetchTimeout-time.Duration(now-earliest), func() {
		trigger <- struct{}{}
	})
}

// scheduleFetches starts a batch of retrievals for all available idle peers.
func (f *TxFetcher) scheduleFetches(timer *mclock.Timer, timeout chan struct{}, whitelist map[string]struct{}) {
	// Gather the set of peers we want to retrieve from (default to all)
	actives := whitelist
	if actives == nil {
		actives = make(map[string]struct{})
		for peer := range f.announces {
			actives[peer] = struct{}{}
		}
	}
	if len(actives) == 0 {
		return
	}
	// For each active peer, try to schedule some transaction fetches
	idle := len(f.requests) == 0

	f.forEachPeer(actives, func(peer string) {
		if f.requests[peer] != nil {
			return // continue in the for-each
		}
		if len(f.announces[peer]) == 0 {
			return // continue in the for-each
		}
		var (
			hashes []common.Hash
			bytes  uint64
		)
		f.forEachAnnounce(f.announces[peer], func(hash common.Hash, meta txMetadata) bool {
			// If the transaction is already fetching, skip to the next one
			if _, ok := f.fetching[hash]; ok {
				return true
			}
			// Mark the hash as fetching and stash away possible alternates
			f.fetching[hash] = peer

			if _, ok := f.alternates[hash]; ok {
				panic(fmt.Sprintf("alternate tracker already contains fetching item: %v", f.alternates[hash]))
			}
			f.alternates[hash] = f.announced[hash]
			delete(f.announced, hash)

			if hashes == nil {
				hashes = make([]common.Hash, 0, maxTxRetrievals)
			}
			// Accumulate the hash and stop if the limit was reached
			hashes = append(hashes, hash)
			if len(hashes) >= maxTxRetrievals {
				return false // break in the for-each
			}
			bytes += uint64(meta.size)
			return bytes < maxTxRetrievalSize
		})
		// If any hashes were allocated, request them from the peer
		if len(hashes) > 0 {
			f.requests[peer] = &txRequest{hashes: hashes, time: f.clock.Now()}
			txRequestOutMeter.Mark(int64(len(hashes)))

			go func(peer string, hashes []common.Hash) {
				// Try to fetch the transactions, but in case of a request
				// failure (e.g. peer disconnected), reschedule the hashes.
				if err := f.fetchTxs(peer, hashes); err != nil {
					txRequestFailMeter.Mark(int64(len(hashes)))
					f.Drop(peer)
				}
			}(peer, hashes)
		}
	})
	// If a new request was fired, schedule a timeout timer
	if idle && len(f.requests) > 0 {
		f.rescheduleTimeout(timer, timeout)
	}
}

// forEachPeer does a range loop over a map of peers in production, but during
// testing it does a deterministic sorted random to allow reproducing issues.
func (f *TxFetcher) forEachPeer(peers map[string]struct{}, do func(peer string)) {
	// If we're running production, use whatever Go's map gives us
	if f.rand == nil {
		for peer := range peers {
			do(peer)
		}
		return
	}
	// We're running the test suite, make iteration deterministic
	list := make([]string, 0, len(peers))
	for peer := range peers {
		list = append(list, peer)
	}
	sort.Strings(list)
	rotateStrings(list, f.rand.Intn(len(list)))
	for _, peer := range list {
		do(peer)
	}
}

// forEachAnnounce loops over the given announcements in arrival order, invoking
// the do function for each until it returns false. We enforce an arrival
// ordering to minimize the chances of transaction nonce-gaps, which result in
// transactions being rejected by the txpool.
func (f *TxFetcher) forEachAnnounce(announces map[common.Hash]*txMetadataWithSeq, do func(hash common.Hash, meta txMetadata) bool) {
	type announcement struct {
		hash common.Hash
		meta txMetadata
		seq  uint64
	}
	// Process announcements by their arrival order
	list := make([]announcement, 0, len(announces))
	for hash, entry := range announces {
		list = append(list, announcement{hash: hash, meta: entry.txMetadata, seq: entry.seq})
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].seq < list[j].seq
	})
	for i := range list {
		if !do(list[i].hash, list[i].meta) {
			return
		}
	}
}

// rotateStrings rotates the contents of a slice by n steps. This method is only
// used in tests to simulate random map iteration but keep it deterministic.
func rotateStrings(slice []string, n int) {
	orig := make([]string, len(slice))
	copy(orig, slice)

	for i := 0; i < len(orig); i++ {
		slice[i] = orig[(i+n)%len(orig)]
	}
}
