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
	"encoding/binary"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
)

// announceTestPool holds every transaction asked about: a blob transaction if
// it has a custody, none if the custody is empty, a small dynamic fee
// transaction otherwise.
type announceTestPool map[common.Hash]types.CustodyBitmap

func (announceTestPool) Get(common.Hash) *types.Transaction { return nil }
func (announceTestPool) GetRLP(common.Hash, uint) []byte    { return nil }
func (p announceTestPool) GetMetadata(hash common.Hash) *txpool.TxMetadata {
	if custody, ok := p[hash]; ok {
		if custody.OneCount() == 0 {
			return nil
		}
		return &txpool.TxMetadata{Type: types.BlobTxType, Size: 131300, SizeWithoutBlob: 200}
	}
	return &txpool.TxMetadata{Type: types.DynamicFeeTxType, Size: 100}
}
func (announceTestPool) GetBlobHashes(common.Hash) []common.Hash { return nil }
func (announceTestPool) GetBlobCells([]common.Hash, types.CustodyBitmap) ([][]*kzg4844.Cell, [][]*kzg4844.Proof, error) {
	return nil, nil, nil
}
func (p announceTestPool) GetCustody(hash common.Hash) *types.CustodyBitmap {
	if custody, ok := p[hash]; ok {
		return &custody
	}
	return nil
}
func (p announceTestPool) Has(hash common.Hash) bool { _, ok := p[hash]; return ok }

// announcement is an announcement as the remote side received it, with the
// time since the test started.
type announcement struct {
	at     time.Duration
	hashes []common.Hash
	mask   types.CustodyBitmap
}

// startAnnouncer runs a peer's announcer against a remote side that reports
// each announcement it receives, and reads the first one only after a delay.
// It must run inside a synctest bubble.
func startAnnouncer(t *testing.T, version uint, pool announceTestPool, delay time.Duration) (*Peer, chan announcement) {
	app, net := p2p.MsgPipe()
	peer := NewPeer(version, p2p.NewPeer(enode.ID{1}, "test", nil), net, pool, pool, nil)
	got := make(chan announcement, 16)
	start := time.Now()
	go func() {
		time.Sleep(delay)
		for {
			msg, err := app.ReadMsg()
			if err != nil {
				return
			}
			var packet NewPooledTransactionHashesPacket72
			if version < ETH72 {
				var p71 NewPooledTransactionHashesPacket71
				err = msg.Decode(&p71)
				packet.Hashes = p71.Hashes
			} else {
				err = msg.Decode(&packet)
			}
			if err != nil {
				t.Errorf("failed to decode announcement: %v", err)
			}
			got <- announcement{at: time.Since(start), hashes: packet.Hashes, mask: packet.Mask}
		}
	}()
	t.Cleanup(func() { peer.Close(); app.Close() })
	return peer, got
}

// announce queues hashes and returns what the announcer sent without time
// passing.
func announce(peer *Peer, got chan announcement, hashes ...common.Hash) []announcement {
	if len(hashes) > 0 {
		peer.AsyncSendPooledTransactionHashes(hashes)
	}
	synctest.Wait()
	var sent []announcement
	for len(got) > 0 {
		sent = append(sent, <-got)
	}
	return sent
}

// testHashes returns n distinct hashes.
func testHashes(n int) []common.Hash {
	hashes := make([]common.Hash, n)
	for i := range hashes {
		binary.BigEndian.PutUint64(hashes[i][common.HashLength-8:], uint64(i+1))
	}
	return hashes
}

// Tests that an announcement goes out at once when the announcer is idle, and
// that those queued within the interval after it go out together when it ends.
func TestAnnounceInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer, got := startAnnouncer(t, ETH71, nil, 0)
		hashes := testHashes(5)

		if sent := announce(peer, got, hashes[0]); len(sent) != 1 || sent[0].at != 0 {
			t.Fatalf("isolated announcement: have %v, want one at once", sent)
		}
		time.Sleep(announceInterval / 4)
		announce(peer, got, hashes[1])
		time.Sleep(announceInterval / 4)
		if sent := announce(peer, got, hashes[2]); len(sent) != 0 {
			t.Fatalf("announcements within the interval: have %v, want none yet", sent)
		}
		time.Sleep(announceInterval)
		if sent := announce(peer, got); len(sent) != 1 || sent[0].at != announceInterval || len(sent[0].hashes) != 2 {
			t.Fatalf("collected announcement: have %v, want 2 hashes at %v", sent, announceInterval)
		}
		time.Sleep(time.Second)
		if sent := announce(peer, got, hashes[3]); len(sent) != 1 || sent[0].at != time.Second+3*announceInterval/2 {
			t.Fatalf("announcement after a pause: have %v, want one at once", sent)
		}
		// Exercise peer close with a batch still collecting
		announce(peer, got, hashes[4])
	})
	synctest.Test(t, func(t *testing.T) {
		// The first write takes half the interval: the next one starts when
		// the interval from the first one's start ends
		peer, got := startAnnouncer(t, ETH71, nil, announceInterval/2)
		hashes := testHashes(2)

		announce(peer, got, hashes[0])
		announce(peer, got, hashes[1])
		time.Sleep(announceInterval)
		if sent := announce(peer, got); len(sent) != 2 || sent[0].at != announceInterval/2 || sent[1].at != announceInterval {
			t.Fatalf("announcements after a slow write: have %v, want at %v and %v", sent, announceInterval/2, announceInterval)
		}
	})
}

// Tests that a burst makes at most one announcement per interval, with every
// hash announced once and in order.
func TestAnnounceBurstCapped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer, got := startAnnouncer(t, ETH71, nil, 0)

		const events = 100 // one a millisecond
		var (
			hashes = testHashes(events)
			sent   []announcement
			all    []common.Hash
		)
		for i := range events {
			sent = append(sent, announce(peer, got, hashes[i])...)
			time.Sleep(time.Millisecond)
		}
		time.Sleep(announceInterval)
		sent = append(sent, announce(peer, got)...)

		if want := 1 + events*int(time.Millisecond)/int(announceInterval); len(sent) > want {
			t.Errorf("announcements: have %d, want at most %d", len(sent), want)
		}
		for i, ann := range sent {
			if i > 0 && ann.at-sent[i-1].at < announceInterval {
				t.Errorf("announcement %d: %v after the previous one, want at least %v", i, ann.at-sent[i-1].at, announceInterval)
			}
			all = append(all, ann.hashes...)
		}
		if len(all) != events {
			t.Fatalf("announced hashes: have %d, want %d", len(all), events)
		}
		for i := range all {
			if all[i] != hashes[i] {
				t.Fatalf("announced hash %d: have %x, want %x", i, all[i], hashes[i])
			}
		}
	})
}

// Tests that an announcement that leaves hashes it could have taken is followed
// at once: past the size limit, and for blob transactions of another custody.
func TestAnnounceFollowedAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		perPacket := maxTxPacketSize / common.HashLength
		hashes := testHashes(2*perPacket + 13)
		peer, got := startAnnouncer(t, ETH71, announceTestPool{hashes[2*perPacket+11]: {}}, 0)

		sent := announce(peer, got, hashes[:perPacket+10]...)
		if len(sent) != 2 || sent[0].at != 0 || sent[1].at != 0 || len(sent[0].hashes) != perPacket {
			t.Fatalf("large queue: have %d announcements, want a full one and the rest, at once", len(sent))
		}
		// The second one took all there was, so the interval runs from its start
		time.Sleep(announceInterval / 2)
		announce(peer, got, hashes[perPacket+10])
		time.Sleep(announceInterval)
		if sent := announce(peer, got); len(sent) != 1 || sent[0].at != announceInterval {
			t.Fatalf("announcement after the queue: have %v, want one at %v", sent, announceInterval)
		}
		// A full one followed by nothing to send: the interval runs from its start
		time.Sleep(announceInterval)
		if sent := announce(peer, got, hashes[perPacket+11:2*perPacket+12]...); len(sent) != 1 || len(sent[0].hashes) != perPacket {
			t.Fatalf("full announcement with a stale rest: have %d, want one full", len(sent))
		}
		time.Sleep(announceInterval / 2)
		announce(peer, got, hashes[2*perPacket+12])
		time.Sleep(announceInterval)
		if sent := announce(peer, got); len(sent) != 1 || sent[0].at != 7*announceInterval/2 {
			t.Fatalf("announcement after the stale rest: have %v, want one at %v", sent, 7*announceInterval/2)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		var (
			hashes = testHashes(3)
			first  = types.NewCustodyBitmap([]uint64{0, 1})
			second = types.NewCustodyBitmap([]uint64{2, 3})
		)
		peer, got := startAnnouncer(t, ETH72, announceTestPool{hashes[0]: first, hashes[1]: second, hashes[2]: first}, 0)

		sent := announce(peer, got, hashes...)
		if len(sent) != 2 || sent[1].at != 0 || sent[0].mask != first || len(sent[0].hashes) != 2 || sent[1].mask != second {
			t.Fatalf("blob announcements: have %v, want 2 of the first custody, then 1 of the second at once", sent)
		}
	})
}

// Tests that hashes collecting go out at once when they fill an announcement,
// also when an enqueue overflows the queue, and that the queue keeps its cap
// while a write is in flight.
func TestAnnounceOverflow(t *testing.T) {
	perPacket := maxTxPacketSize / common.HashLength
	hashes := testHashes(2 + perPacket + 2*maxQueuedTxAnns)
	count := func(sent []announcement) (n int) {
		for _, ann := range sent {
			n += len(ann.hashes)
		}
		return n
	}
	synctest.Test(t, func(t *testing.T) {
		peer, got := startAnnouncer(t, ETH71, nil, 0)
		announce(peer, got, hashes[0])
		time.Sleep(announceInterval / 2)
		announce(peer, got, hashes[1])
		if sent := announce(peer, got, hashes[2:1+perPacket]...); len(sent) != 1 || sent[0].hashes[0] != hashes[1] || len(sent[0].hashes) != perPacket {
			t.Fatalf("full announcement while collecting: have %d announcements, want one full at once", len(sent))
		}
		time.Sleep(announceInterval / 2)
		announce(peer, got, hashes[1+perPacket])
		sent := announce(peer, got, hashes[2+perPacket:]...)
		if len(sent) == 0 || sent[0].hashes[0] != hashes[1+perPacket] || count(sent) != perPacket+maxQueuedTxAnns {
			t.Fatalf("overflow while collecting: have %d hashes, want the collected one first and %d", count(sent), perPacket+maxQueuedTxAnns)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		peer, got := startAnnouncer(t, ETH71, nil, announceInterval/2)
		announce(peer, got, hashes[0])
		announce(peer, got, hashes[1:2+maxQueuedTxAnns]...)
		time.Sleep(announceInterval)
		if sent := announce(peer, got); count(sent) != 1+maxQueuedTxAnns || sent[1].hashes[0] != hashes[2] {
			t.Fatalf("overflow during a write: have %d hashes, want %d without the oldest queued", count(sent), 1+maxQueuedTxAnns)
		}
	})
}
