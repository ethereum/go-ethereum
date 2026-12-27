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
	"crypto/ecdsa"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/framepool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
)

// frameTxTest is a protocol handler over a real frame pool, with a remote peer
// whose messages are read and written directly.
type frameTxTest struct {
	t       *testing.T
	gspec   *core.Genesis
	chain   *core.BlockChain
	pool    *txpool.TxPool
	handler *handler
	keys    []*ecdsa.PrivateKey // Funded accounts
	remote  *p2p.MsgPipeRW
	peer    *eth.Peer // The remote's end of the connection
	id      string    // Peer ID of the remote
}

// newFrameTxTest connects the remote to a handler whose pool holds the
// transaction of the first account.
func newFrameTxTest(t *testing.T) (*frameTxTest, *types.Transaction) {
	config := *params.AllDevChainProtocolChanges
	config.AmsterdamTime = new(uint64)
	config.BogotaTime = new(uint64)

	test := &frameTxTest{t: t, gspec: &core.Genesis{Config: &config, GasLimit: 30_000_000, Alloc: core.SystemContractAllocs()}}
	for i := range 5 {
		key, err := crypto.ToECDSA(common.BigToHash(big.NewInt(int64(i + 1))).Bytes())
		if err != nil {
			t.Fatal(err)
		}
		test.keys = append(test.keys, key)
		test.gspec.Alloc[crypto.PubkeyToAddress(key.PublicKey)] = types.Account{Balance: big.NewInt(params.Ether)}
	}
	db := rawdb.NewMemoryDatabase()
	chain, err := core.NewBlockChain(db, test.gspec, beacon.New(ethash.NewFaker()), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(chain.Stop)
	pool, err := txpool.New(1, chain, []txpool.SubPool{framepool.New(framepool.DefaultConfig, chain, nil)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	test.chain, test.pool = chain, pool

	pooled := test.sign(0)
	if err := pool.Add([]*types.Transaction{pooled}, true)[0]; err != nil {
		t.Fatal(err)
	}
	blobs := newTestTxPool()
	test.handler, err = newHandler(&handlerConfig{Database: db, Chain: chain, TxPool: pool, BlobPool: blobs, Network: 1, Sync: ethconfig.FullSync, BloomCache: 1})
	if err != nil {
		t.Fatal(err)
	}
	test.handler.Start(1000)
	t.Cleanup(test.handler.Stop)
	test.handler.synced.Store(true) // mark synced to accept transactions

	local, remote := p2p.MsgPipe()
	t.Cleanup(func() { remote.Close() })
	test.remote = remote

	localPeer := eth.NewPeer(eth.ETH70, p2p.NewPeerPipe(enode.ID{1}, "", nil, local), local, pool, blobs, nil)
	t.Cleanup(localPeer.Close)
	test.id = localPeer.ID()
	go func() {
		test.handler.runEthPeer(localPeer, func(peer *eth.Peer) error {
			return eth.Handle((*ethHandler)(test.handler), peer)
		})
		local.Close()
	}()
	test.peer = eth.NewPeer(eth.ETH70, p2p.NewPeerPipe(enode.ID{2}, "", nil, remote), remote, pool, blobs, nil)
	t.Cleanup(test.peer.Close)
	if err := test.peer.Handshake(1, chain, eth.BlockRangeUpdatePacket{LatestBlockHash: chain.CurrentBlock().Hash()}); err != nil {
		t.Fatal(err)
	}
	return test, pooled
}

// sign returns a self-paying frame transaction of the given account.
func (test *frameTxTest) sign(account int) *types.Transaction {
	key := test.keys[account]
	sender := crypto.PubkeyToAddress(key.PublicKey)
	inner := &types.FrameTx{
		ChainID: uint256.MustFromBig(test.gspec.Config.ChainID), Sender: sender,
		Frames: []types.Frame{
			{
				Mode: types.ModeProof, Target: &params.Secp256k1VerifierAddress, Value: new(uint256.Int),
				GasLimits: types.Limits{Execution: params.WarmAccountAccessAmsterdam + params.Secp256k1VerifierGas},
				Data:      append(types.Secp256k1Claim(sender, common.Hash{}), make([]byte, 65)...),
			},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 40_000}, Value: new(uint256.Int)},
		},
		Fees: types.Fees{MaxFee: uint256.NewInt(params.Ether / 10), MaxPriorityFeePerGas: uint256.NewInt(params.GWei)},
	}
	hash := types.LatestSigner(test.gspec.Config).Hash(types.NewTx(inner))
	sig, err := crypto.Sign(hash[:], key)
	if err != nil {
		test.t.Fatal(err)
	}
	proof := inner.Frames[0].Data[len(inner.Frames[0].Data)-65:]
	proof[0] = sig[64]
	copy(proof[1:], sig[:64])
	return types.NewTx(inner)
}

// variant returns the transaction with an invalid proof, which changes its
// payload hash but not its transaction hash.
func (test *frameTxTest) variant(tx *types.Transaction) *types.Transaction {
	frames := slices.Clone(tx.Frames())
	frames[0].Data = slices.Clone(frames[0].Data)
	clear(frames[0].Data[len(frames[0].Data)-65:])
	variant := types.NewTx(&types.FrameTx{
		ChainID: uint256.MustFromBig(tx.ChainId()), Nonce: tx.Nonce(), Sender: *tx.FrameSender(), Frames: frames,
		Fees: types.Fees{MaxFee: tx.FrameMaxFee(), MaxPriorityFeePerGas: uint256.MustFromBig(tx.GasTipCap())},
	})
	if variant.Hash() != tx.Hash() || variant.PayloadHash() == tx.PayloadHash() {
		test.t.Fatal("variant must differ only in its payload hash")
	}
	return variant
}

// expect reads messages up to the next one with the given code and decodes it.
func (test *frameTxTest) expect(code uint64, packet any) {
	test.t.Helper()
	timeout := time.AfterFunc(5*time.Second, func() { test.remote.Close() })
	defer timeout.Stop()
	for {
		msg, err := test.remote.ReadMsg()
		if err != nil {
			test.t.Fatalf("message %#x not received: %v", code, err)
		}
		if msg.Code != code {
			msg.Discard()
			continue
		}
		if err := msg.Decode(packet); err != nil {
			test.t.Fatal(err)
		}
		return
	}
}

func (test *frameTxTest) send(code uint64, packet any) {
	test.t.Helper()
	if err := p2p.Send(test.remote, code, packet); err != nil {
		test.t.Fatal(err)
	}
}

// announce sends the transactions' payload hashes.
func (test *frameTxTest) announce(txs ...*types.Transaction) {
	test.t.Helper()
	var ann eth.NewPooledTransactionHashesPacket71
	for _, tx := range txs {
		ann.Types = append(ann.Types, tx.Type())
		ann.Sizes = append(ann.Sizes, uint32(tx.Size()))
		ann.Hashes = append(ann.Hashes, tx.PayloadHash())
	}
	test.send(eth.NewPooledTransactionHashesMsg, ann)
}

// expectRequest reads the next request and fails unless it is for tx alone.
func (test *frameTxTest) expectRequest(tx *types.Transaction) uint64 {
	test.t.Helper()
	var req eth.GetPooledTransactionsPacket
	test.expect(eth.GetPooledTransactionsMsg, &req)
	if want := []common.Hash{tx.PayloadHash()}; !slices.Equal(req.GetPooledTransactionsRequest, want) {
		test.t.Fatalf("requested %x, want %x", req.GetPooledTransactionsRequest, want)
	}
	return req.RequestId
}

// expectPooled waits until the pool holds tx, or no longer does.
func (test *frameTxTest) expectPooled(tx *types.Transaction, want bool) {
	test.t.Helper()
	for range 500 {
		if test.pool.HasPayload(tx.PayloadHash()) == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	test.t.Fatalf("transaction %x pooled=%v, want %v", tx.PayloadHash(), !want, want)
}

// Tests that frame transactions are announced, served and broadcast by payload
// hash.
func TestFrameTxServing(t *testing.T) {
	t.Parallel()
	test, pooled := newFrameTxTest(t)

	// The pool's content is announced once the peer joins.
	var ann eth.NewPooledTransactionHashesPacket71
	test.expect(eth.NewPooledTransactionHashesMsg, &ann)
	if want := []common.Hash{pooled.PayloadHash()}; !slices.Equal(ann.Hashes, want) {
		t.Fatalf("announced %x, want %x", ann.Hashes, want)
	}
	test.send(eth.GetPooledTransactionsMsg, &eth.GetPooledTransactionsPacket{
		RequestId:                    1,
		GetPooledTransactionsRequest: []common.Hash{pooled.Hash(), test.variant(pooled).PayloadHash(), pooled.PayloadHash()},
	})
	var resp eth.PooledTransactionsPacket
	test.expect(eth.PooledTransactionsMsg, &resp)
	if txs, err := resp.List.Items(); err != nil || len(txs) != 1 || txs[0].PayloadHash() != pooled.PayloadHash() {
		t.Fatalf("served %v (%v), want only the pooled transaction", txs, err)
	}
	// The only peer gets new transactions in full, unless it knows them. A
	// variant with another proof isn't the same transaction.
	known, fresh := test.sign(1), test.sign(2)
	test.announce(known, test.variant(fresh))
	test.expectKnown(known, test.variant(fresh))
	for _, tx := range []*types.Transaction{known, fresh} {
		if err := test.pool.Add([]*types.Transaction{tx}, true)[0]; err != nil {
			t.Fatal(err)
		}
	}
	var bcast eth.TransactionsPacket
	test.expect(eth.TransactionsMsg, &bcast)
	if txs, err := bcast.Items(); err != nil || len(txs) != 1 || txs[0].PayloadHash() != fresh.PayloadHash() {
		t.Fatalf("broadcast %v (%v), want only the transaction the peer lacks", txs, err)
	}
}

// expectKnown waits until the handler has marked the transactions as known to
// the remote.
func (test *frameTxTest) expectKnown(txs ...*types.Transaction) {
	test.t.Helper()
	peer := test.handler.peers.peer(test.id)
	for range 500 {
		if !slices.ContainsFunc(txs, func(tx *types.Transaction) bool { return !peer.KnownTransaction(tx.PayloadHash()) }) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	test.t.Fatal("announced transactions not marked as known")
}

// Tests that announcements and deliveries of frame transactions are matched by
// payload hash against the pool, the chain and outstanding requests.
func TestFrameTxFetching(t *testing.T) {
	t.Parallel()
	test, pooled := newFrameTxTest(t)

	// The pooled transaction is known, but a variant of it may differ in
	// validity and has to be fetched. It turns out to be a duplicate.
	variant := test.variant(pooled)
	test.announce(pooled, variant)
	test.deliver(test.expectRequest(variant), variant)

	_, blocks, _ := core.GenerateChainWithGenesis(test.gspec, beacon.New(ethash.NewFaker()), 1, func(i int, b *core.BlockGen) {
		b.SetParentBeaconRoot(common.Hash{})
		b.AddTx(pooled)
	})
	if _, err := test.chain.InsertChain(blocks); err != nil {
		t.Fatal(err)
	}
	test.expectPooled(pooled, false)
	latency := func() time.Duration { return test.handler.peerStats.GetAllPeerStats()[test.id].RequestLatencyEMA }
	fetched, unanswered := test.sign(1), test.sign(2)
	test.announce(fetched)
	id := test.expectRequest(fetched)
	if latency() != 0 {
		t.Fatal("request latency recorded for a duplicate")
	}
	test.deliver(id, fetched)
	test.expectPooled(fetched, true)

	// Once included, a transaction is not fetched again.
	test.announce(pooled, unanswered)
	test.expectRequest(unanswered)
	if latency() == 0 {
		t.Fatal("no request latency recorded for the fetched transaction")
	}
	// The variants of a transaction are not duplicates in a delivery.
	bcast := types.Transactions{unanswered, test.variant(unanswered)}
	if err := test.peer.SendTransactions(bcast); err != nil {
		t.Fatal(err)
	}
	for _, tx := range bcast {
		if !test.peer.KnownTransaction(tx.PayloadHash()) {
			t.Fatal("sent transaction not marked as known")
		}
	}
	test.expectPooled(unanswered, true)

	// A proof that doesn't hold costs the peer its connection, before the rest
	// of the delivery is looked at.
	last := test.sign(4)
	test.send(eth.TransactionsMsg, types.Transactions{test.variant(test.sign(3)), last})
	timeout := time.AfterFunc(5*time.Second, func() { t.Error("peer not disconnected"); test.remote.Close() })
	defer timeout.Stop()
	for {
		msg, err := test.remote.ReadMsg()
		if err != nil {
			break
		}
		msg.Discard()
	}
	if test.pool.HasPayload(last.PayloadHash()) {
		t.Fatal("transaction after the invalid proof was added")
	}
}

// deliver answers a request with the given transactions.
func (test *frameTxTest) deliver(id uint64, txs ...*types.Transaction) {
	test.t.Helper()
	list, err := rlp.EncodeToRawList(txs)
	if err != nil {
		test.t.Fatal(err)
	}
	test.send(eth.PooledTransactionsMsg, &eth.PooledTransactionsPacket{RequestId: id, List: list})
}
