// Copyright 2025 The go-ethereum Authors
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
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"reflect"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/blobpool"
	"github.com/ethereum/go-ethereum/core/txpool/legacypool"
	"github.com/ethereum/go-ethereum/core/txpool/locals"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/internal/ethapi"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/triedb/database"
	"github.com/holiman/uint256"
)

var (
	key, _  = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	address = crypto.PubkeyToAddress(key.PublicKey)
	funds   = big.NewInt(1000_000_000_000_000)
	gspec   = &core.Genesis{
		Config: params.MergedTestChainConfig,
		Alloc: types.GenesisAlloc{
			address: {Balance: funds},
		},
		Difficulty: common.Big0,
		BaseFee:    big.NewInt(params.InitialBaseFee),
	}
	signer = types.LatestSignerForChainID(gspec.Config.ChainID)
)

func initBackend(withLocal bool) *EthAPIBackend {
	return initBackendWithConfig(withLocal, legacypool.DefaultConfig)
}

func initBackendWithConfig(withLocal bool, txconfig legacypool.Config) *EthAPIBackend {
	var (
		// Create a database pre-initialize with a genesis block
		db     = rawdb.NewMemoryDatabase()
		engine = beacon.New(ethash.NewFaker())
	)
	chain, _ := core.NewBlockChain(db, gspec, engine, nil)

	txconfig.Journal = "" // Don't litter the disk with test journals

	blobPool := blobpool.New(blobpool.Config{Datadir: ""}, chain, nil)
	legacyPool := legacypool.New(txconfig, chain)
	txpool, _ := txpool.New(txconfig.PriceLimit, chain, []txpool.SubPool{legacyPool, blobPool})

	eth := &Ethereum{
		blockchain: chain,
		txPool:     txpool,
	}
	if withLocal {
		eth.localTxTracker = locals.New("", time.Minute, gspec.Config, txpool)
	}
	return &EthAPIBackend{
		eth: eth,
	}
}

func makeTx(nonce uint64, gasPrice *big.Int, amount *big.Int, key *ecdsa.PrivateKey) *types.Transaction {
	if gasPrice == nil {
		gasPrice = big.NewInt(params.GWei)
	}
	if amount == nil {
		amount = big.NewInt(1000)
	}
	tx, _ := types.SignTx(types.NewTransaction(nonce, common.Address{0x00}, amount, params.TxGas, gasPrice, nil), signer, key)
	return tx
}

type unsignedAuth struct {
	nonce uint64
	key   *ecdsa.PrivateKey
}

func pricedSetCodeTx(nonce uint64, gaslimit uint64, gasFee, tip *uint256.Int, key *ecdsa.PrivateKey, unsigned []unsignedAuth) *types.Transaction {
	var authList []types.SetCodeAuthorization
	for _, u := range unsigned {
		auth, _ := types.SignSetCode(u.key, types.SetCodeAuthorization{
			ChainID: *uint256.MustFromBig(gspec.Config.ChainID),
			Address: common.Address{0x42},
			Nonce:   u.nonce,
		})
		authList = append(authList, auth)
	}
	return pricedSetCodeTxWithAuth(nonce, gaslimit, gasFee, tip, key, authList)
}

func pricedSetCodeTxWithAuth(nonce uint64, gaslimit uint64, gasFee, tip *uint256.Int, key *ecdsa.PrivateKey, authList []types.SetCodeAuthorization) *types.Transaction {
	return types.MustSignNewTx(key, signer, &types.SetCodeTx{
		ChainID:    uint256.MustFromBig(gspec.Config.ChainID),
		Nonce:      nonce,
		GasTipCap:  tip,
		GasFeeCap:  gasFee,
		Gas:        gaslimit,
		To:         common.Address{},
		Value:      uint256.NewInt(100),
		Data:       nil,
		AccessList: nil,
		AuthList:   authList,
	})
}

func TestSendTx(t *testing.T) {
	testSendTx(t, false)
	testSendTx(t, true)
}

func TestSendTxEIP2681(t *testing.T) {
	b := initBackend(false)

	// Test EIP-2681: nonce overflow should be rejected
	tx := makeTx(uint64(math.MaxUint64), nil, nil, key) // max uint64 nonce
	err := b.SendTx(context.Background(), tx)
	if err == nil {
		t.Fatal("Expected EIP-2681 nonce overflow error, but transaction was accepted")
	}
	if !errors.Is(err, core.ErrNonceMax) {
		t.Errorf("Expected core.ErrNonceMax, got: %v", err)
	}

	// Test normal case: should succeed
	normalTx := makeTx(0, nil, nil, key)
	err = b.SendTx(context.Background(), normalTx)
	if err != nil {
		t.Errorf("Normal transaction should succeed, got error: %v", err)
	}
}

func testSendTx(t *testing.T, withLocal bool) {
	b := initBackend(withLocal)

	txA := pricedSetCodeTx(0, 250000, uint256.NewInt(params.GWei), uint256.NewInt(params.GWei), key, []unsignedAuth{{nonce: 0, key: key}})
	if err := b.SendTx(context.Background(), txA); err != nil {
		t.Fatalf("Failed to submit tx: %v", err)
	}
	for {
		pending, _ := b.TxPool().ContentFrom(address)
		if len(pending) == 1 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	txB := makeTx(1, nil, nil, key)
	err := b.SendTx(context.Background(), txB)

	if withLocal {
		if err != nil {
			t.Fatalf("Unexpected error sending tx: %v", err)
		}
	} else {
		if !errors.Is(err, txpool.ErrInflightTxLimitReached) {
			t.Fatalf("Unexpected error, want: %v, got: %v", txpool.ErrInflightTxLimitReached, err)
		}
	}
}

func TestBlockTagNotFound(t *testing.T) {
	b := initBackend(false)
	for number, want := range map[rpc.BlockNumber]error{
		rpc.SafeBlockNumber:      ethapi.ErrSafeBlockNotFound,
		rpc.FinalizedBlockNumber: ethapi.ErrFinalizedBlockNotFound,
	} {
		if _, err := b.HeaderByNumber(context.Background(), number); !errors.Is(err, want) {
			t.Errorf("header %v: have %v, want %v", number, err, want)
		}
		if _, err := b.BlockByNumber(context.Background(), number); !errors.Is(err, want) {
			t.Errorf("block %v: have %v, want %v", number, err, want)
		}
	}
}

func TestStateAtBlockUnavailable(t *testing.T) {
	for _, scheme := range []string{rawdb.HashScheme, rawdb.PathScheme} {
		db := rawdb.NewMemoryDatabase()
		chain, err := core.NewBlockChain(db, gspec, beacon.New(ethash.NewFaker()), core.DefaultConfig().WithStateScheme(scheme))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(chain.Stop)
		b := &EthAPIBackend{eth: &Ethereum{blockchain: chain, chainDb: db}}

		// Neither the state of this block nor its parent is known.
		block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(1), ParentHash: common.Hash{1}, Root: common.Hash{2}})
		if _, _, err := b.StateAtBlock(context.Background(), block, nil, true, false); !errors.Is(err, database.ErrStateUnavailable) {
			t.Errorf("%s: have %v, want %v", scheme, err, database.ErrStateUnavailable)
		}
	}
}

// TestBlobBaseFeeNextBlock checks that eth_blobBaseFee reports the blob base fee
// of the block following the head, and not the one of the head itself.
func TestBlobBaseFeeNextBlock(t *testing.T) {
	var (
		zero   = uint64(0)
		config = *params.MergedTestChainConfig
	)
	config.CancunTime = &zero
	config.PragueTime = nil
	config.OsakaTime = nil
	config.BlobScheduleConfig = params.DefaultBlobSchedule

	// The genesis block carries a large excess blob gas, but no blob gas used. The
	// first block therefore has a lower blob base fee than the genesis block, which
	// makes the two candidate readings of eth_blobBaseFee distinguishable.
	excess := uint64(10_000_000)
	genesis := &core.Genesis{
		Config:        &config,
		BaseFee:       big.NewInt(params.InitialBaseFee),
		ExcessBlobGas: &excess,
		BlobGasUsed:   new(uint64),
	}
	engine := beacon.New(ethash.NewFaker())

	// Assemble the block that will be built on top of the head and read the blob
	// base fee the consensus rules assign to it.
	db, blocks, _ := core.GenerateChainWithGenesis(genesis, engine, 1, nil)
	if len(blocks) != 1 {
		t.Fatalf("generated %d blocks", len(blocks))
	}
	chain, err := core.NewBlockChain(db, genesis, engine, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(chain.Stop)

	next := blocks[0]
	want := eip4844.CalcBlobFee(&config, next.Header())
	if head := eip4844.CalcBlobFee(&config, chain.CurrentHeader()); head.Cmp(want) == 0 {
		t.Fatalf("test setup broken: head and next blob fee are both %v", head)
	}

	b := &EthAPIBackend{eth: &Ethereum{blockchain: chain, chainDb: db}}
	if have := b.BlobBaseFee(context.Background()); have == nil || have.Cmp(want) != 0 {
		t.Errorf("blob base fee mismatch: have %v, want %v", have, want)
	}
}

// Tests that txpool_transactionStatus reports what the legacy pool withholds
// from peers, and why, with delayed announcements and without.
func TestPoolTransactionStatus(t *testing.T) {
	t.Parallel()

	var (
		lowfee  = makeTx(0, big.NewInt(params.GWei/2), nil, key) // Far below the next base fee
		blocked = makeTx(1, big.NewInt(params.GWei), nil, key)   // Fits the next block, behind lowfee
		queued  = makeTx(3, big.NewInt(params.GWei), nil, key)   // Behind a nonce gap
		unknown = makeTx(4, big.NewInt(params.GWei), nil, key)   // Never added
	)
	for _, delay := range []bool{false, true} {
		config := legacypool.DefaultConfig
		config.NoDelayAnnounce = !delay
		b := initBackendWithConfig(false, config)
		t.Cleanup(func() {
			b.eth.txPool.Close()
			b.eth.blockchain.Stop()
		})

		for i, err := range b.TxPool().Add([]*types.Transaction{lowfee, blocked, queued}, true) {
			if err != nil {
				t.Fatalf("delay %v: failed to add transaction %d: %v", delay, i, err)
			}
		}
		var (
			api       = ethapi.NewTxPoolAPI(b)
			wantLow   = &ethapi.PoolTransactionStatus{Status: "pending"}
			wantBlock = &ethapi.PoolTransactionStatus{Status: "pending"}
		)
		if delay {
			// The lowest base fee of the next block, on the head or replacing it
			head := b.CurrentHeader()
			lowest := eip1559.CalcBaseFee(b.ChainConfig(), head)
			if head.BaseFee.Cmp(lowest) < 0 {
				lowest = head.BaseFee
			}
			wantLow = &ethapi.PoolTransactionStatus{Status: "pending", Withheld: "lowfee", MinFeeCaps: []ethapi.PoolFeeCaps{{MaxFeePerGas: (*hexutil.Big)(lowest)}}}
			wantBlock = &ethapi.PoolTransactionStatus{Status: "pending", Withheld: "blocked"}
		}
		for _, tt := range []struct {
			name string
			tx   *types.Transaction
			want *ethapi.PoolTransactionStatus
		}{
			{"lowfee", lowfee, wantLow},
			{"blocked", blocked, wantBlock},
			{"queued", queued, &ethapi.PoolTransactionStatus{Status: "queued"}},
			{"unknown", unknown, nil},
		} {
			if have := api.TransactionStatus(tt.tx.Hash()); !reflect.DeepEqual(have, tt.want) {
				haveJSON, _ := json.Marshal(have)
				wantJSON, _ := json.Marshal(tt.want)
				t.Errorf("delay %v, %s: have %s, want %s", delay, tt.name, haveJSON, wantJSON)
			}
		}
	}
}
