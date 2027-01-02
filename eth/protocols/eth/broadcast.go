// Copyright 2020 The go-ethereum Authors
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
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
)

const (
	// This is the target size for the packs of transactions or announcements. A
	// pack can get larger than this if a single transactions exceeds this size.
	maxTxPacketSize = 100 * 1024

	// announceInterval is the shortest time between the starts of two transaction
	// announcements to a peer, unless the first left hashes it could have taken.
	// Hashes queued within the interval go out together when it ends.
	announceInterval = 10 * time.Millisecond
)

// broadcastTransactions is a write loop that schedules transaction broadcasts
// to the remote peer. The goal is to have an async writer that does not lock up
// node internals and at the same time rate limits queued data.
func (p *Peer) broadcastTransactions() {
	var (
		queue  []common.Hash         // Queue of hashes to broadcast as full transactions
		done   chan struct{}         // Non-nil if background broadcaster is running
		fail   = make(chan error, 1) // Channel used to receive network error
		failed bool                  // Flag whether a send failed, discard everything onward
	)
	for {
		// If there's no in-flight broadcast running, check if a new one is needed
		if done == nil && len(queue) > 0 {
			// Pile transaction until we reach our allowed network limit
			var (
				hashesCount uint64
				txs         []*types.Transaction
				size        common.StorageSize
			)
			for i := 0; i < len(queue) && size < maxTxPacketSize; i++ {
				if tx := p.txpool.Get(queue[i]); tx != nil {
					txs = append(txs, tx)
					size += common.StorageSize(tx.Size())
				}
				hashesCount++
			}
			queue = queue[:copy(queue, queue[hashesCount:])]

			// If there's anything available to transfer, fire up an async writer
			if len(txs) > 0 {
				done = make(chan struct{})
				go func() {
					if err := p.SendTransactions(txs); err != nil {
						fail <- err
						return
					}
					close(done)
					p.Log().Trace("Sent transactions", "count", len(txs))
				}()
			}
		}
		// Transfer goroutine may or may not have been started, listen for events
		select {
		case hashes := <-p.txBroadcast:
			// If the connection failed, discard all transaction events
			if failed {
				continue
			}
			// New batch of transactions to be broadcast, queue them (with cap)
			queue = append(queue, hashes...)
			if len(queue) > maxQueuedTxs {
				// Fancy copy and resize to ensure buffer doesn't grow indefinitely
				queue = queue[:copy(queue, queue[len(queue)-maxQueuedTxs:])]
			}

		case <-done:
			done = nil

		case <-fail:
			failed = true

		case <-p.term:
			return
		}
	}
}

// announceTransactions is a write loop that schedules transaction broadcasts
// to the remote peer. The goal is to have an async writer that does not lock up
// node internals and at the same time rate limits queued data.
func (p *Peer) announceTransactions() {
	var (
		queue  []common.Hash         // Queue of hashes to announce as transaction stubs
		done   chan struct{}         // Non-nil if background announcer is running
		fail   = make(chan error, 1) // Channel used to receive network error
		failed bool                  // Flag whether a send failed, discard everything onward

		last  time.Time          // Start of the last announcement
		drain bool               // Whether the next announcement may go at once
		timer = time.NewTimer(0) // Timer for the end of the announce interval
		wait  <-chan time.Time   // Non-nil while collecting until the interval ends
	)
	timer.Stop()
	defer timer.Stop()

	for {
		// If the last announcement started less than the interval ago, collect
		// until the interval ends, unless the queue fills an announcement
		if done == nil && wait == nil && len(queue) > 0 && !drain && len(queue)*common.HashLength < maxTxPacketSize {
			if rest := announceInterval - time.Since(last); rest > 0 {
				timer.Reset(rest)
				wait = timer.C
			}
		}
		// If there's no in-flight announce running, check if a new one is needed
		if done == nil && wait == nil && len(queue) > 0 {
			// Pile transaction hashes until we reach our allowed network limit
			var (
				count        int
				pending      []common.Hash
				pendingTypes []byte
				pendingSizes []uint32
				mask         types.CustodyBitmap
				size         common.StorageSize
				processed    = make(map[int]bool)
				skipped      bool // Whether blob txs of another custody were left for later
			)
			for count = 0; count < len(queue) && size < maxTxPacketSize; count++ {
				if meta := p.txpool.GetMetadata(queue[count]); meta != nil {
					custody := p.blobpool.GetCustody(queue[count])
					if !announceable(p.version, custody) {
						// Left in the queue: the fetcher may still complete the set.
						continue
					}
					if custody != nil {
						// Blob txs should be batched into the same announcement
						// if they share the same custody.
						if mask.OneCount() == 0 {
							// This is the first blob tx in this batch, so use its
							// custody as a mask in this batch.
							mask = *custody
						} else {
							if mask != *custody {
								// Leave this in the queue so that it can be included
								// in a later announcement.
								skipped = true
								continue
							}
						}
					}
					pending = append(pending, queue[count])
					pendingTypes = append(pendingTypes, meta.Type)
					if p.version >= ETH72 && meta.SizeWithoutBlob > 0 {
						pendingSizes = append(pendingSizes, uint32(meta.SizeWithoutBlob))
					} else {
						pendingSizes = append(pendingSizes, uint32(meta.Size))
					}
					size += common.HashLength
				}
				processed[count] = true
			}
			// If the announcement left hashes it could have taken, the next one
			// may go at once
			drain = count < len(queue) || skipped

			// Shift and trim queue using processed map
			var remaining []common.Hash
			for i, h := range queue {
				if !processed[i] {
					remaining = append(remaining, h)
				}
			}
			queue = remaining
			if len(queue) > maxQueuedTxAnns {
				queue = queue[:copy(queue, queue[len(queue)-maxQueuedTxAnns:])]
			}

			// If there's anything available to transfer, fire up an async writer
			if len(pending) > 0 {
				last = time.Now()
				done = make(chan struct{})
				go func() {
					if err := p.sendPooledTransactionHashes(pending, pendingTypes, pendingSizes, mask); err != nil {
						fail <- err
						return
					}
					close(done)
					p.Log().Trace("Sent transaction announcements", "count", len(pending), "mask", mask, "tx", pending)
				}()
			}
		}
		// Transfer goroutine may or may not have been started, listen for events
		select {
		case hashes := <-p.txAnnounce:
			// If the connection failed, discard all transaction events
			if failed {
				continue
			}
			// New batch of transactions to be broadcast, queue them (with cap)
			queue = append(queue, hashes...)
			if wait != nil && len(queue)*common.HashLength >= maxTxPacketSize {
				// A full announcement doesn't wait, and goes before the cap
				// could drop collected hashes
				timer.Stop()
				wait = nil
			} else if len(queue) > maxQueuedTxAnns {
				// Fancy copy and resize to ensure buffer doesn't grow indefinitely
				queue = queue[:copy(queue, queue[len(queue)-maxQueuedTxAnns:])]
			}

		case <-wait:
			wait = nil

		case <-done:
			done = nil

		case <-fail:
			failed = true

		case <-p.term:
			return
		}
	}
}

// announceable reports whether the peer can retrieve the transaction.
func announceable(version uint, custody *types.CustodyBitmap) bool {
	return version >= ETH72 || custody == nil || custody.OneCount() >= kzg4844.DataPerBlob
}
