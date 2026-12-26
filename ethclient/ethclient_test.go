// Copyright 2016 The go-ethereum Authors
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

package ethclient_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"
)

// Verify that Client implements the ethereum interfaces.
var (
	_ = ethereum.ChainReader(&ethclient.Client{})
	_ = ethereum.TransactionReader(&ethclient.Client{})
	_ = ethereum.ChainStateReader(&ethclient.Client{})
	_ = ethereum.ChainSyncReader(&ethclient.Client{})
	_ = ethereum.ContractCaller(&ethclient.Client{})
	_ = ethereum.GasEstimator(&ethclient.Client{})
	_ = ethereum.GasPricer(&ethclient.Client{})
	_ = ethereum.LogFilterer(&ethclient.Client{})
	_ = ethereum.PendingStateReader(&ethclient.Client{})
	// _ = ethereum.PendingStateEventer(&ethclient.Client{})
	_ = ethereum.PendingContractCaller(&ethclient.Client{})
)

var (
	testKey, _         = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	testAddr           = crypto.PubkeyToAddress(testKey.PublicKey)
	testBalance        = big.NewInt(2e15)
	revertContractAddr = common.HexToAddress("290f1b36649a61e369c6276f6d29463335b4400c")
	revertCode         = common.FromHex("7f08c379a0000000000000000000000000000000000000000000000000000000006000526020600452600a6024527f75736572206572726f7200000000000000000000000000000000000000000000604452604e6000fd")
)

// newAccountTransferGas is the gas of a value transfer that creates its recipient,
// the EIP-2780 intrinsic gas plus the EIP-8037 account creation.
const newAccountTransferGas = params.TxBaseCost2780 + params.ColdAccountAccessAmsterdam + params.TxValueCost2780 + params.AccountCreationSize*params.CostPerStateByte

var genesis = &core.Genesis{
	Config: params.AllDevChainProtocolChanges,
	// The config activates every fork from genesis, so the system contracts it
	// calls into have to be deployed for the chain to be valid.
	Alloc:     genesisAlloc(),
	ExtraData: []byte("test genesis"),
	Timestamp: 9000,
	BaseFee:   big.NewInt(params.InitialBaseFee),
}

var testTx1 = types.MustSignNewTx(testKey, types.LatestSigner(genesis.Config), &types.LegacyTx{
	Nonce:    0,
	Value:    big.NewInt(12),
	GasPrice: big.NewInt(params.InitialBaseFee),
	Gas:      params.TxGas,
	To:       &common.Address{2},
})

var testTx2 = types.MustSignNewTx(testKey, types.LatestSigner(genesis.Config), &types.LegacyTx{
	Nonce:    1,
	Value:    big.NewInt(8),
	GasPrice: big.NewInt(params.InitialBaseFee),
	Gas:      params.TxGas,
	To:       &common.Address{2},
})

func newTestBackend(config *node.Config) (*node.Node, []*types.Block, error) {
	// Generate test chain.
	blocks := generateTestChain()

	// Create node
	if config == nil {
		config = new(node.Config)
	}
	n, err := node.New(config)
	if err != nil {
		return nil, nil, fmt.Errorf("can't create new node: %v", err)
	}
	// Create Ethereum Service
	ecfg := &ethconfig.Config{Genesis: genesis, RPCGasCap: 1000000}
	ethservice, err := eth.New(n, ecfg)
	if err != nil {
		return nil, nil, fmt.Errorf("can't create new ethereum service: %v", err)
	}
	// Ensure tx pool starts the background operation
	txPool := ethservice.TxPool()
	if err = txPool.Sync(); err != nil {
		return nil, nil, fmt.Errorf("can't sync transaction pool: %v", err)
	}

	// Import the test chain.
	if err := n.Start(); err != nil {
		return nil, nil, fmt.Errorf("can't start test node: %v", err)
	}
	if _, err := ethservice.BlockChain().InsertChain(blocks[1:]); err != nil {
		return nil, nil, fmt.Errorf("can't import test blocks: %v", err)
	}
	// Ensure the tx indexing is fully generated
	for ; ; time.Sleep(time.Millisecond * 100) {
		progress, err := ethservice.BlockChain().TxIndexProgress()
		if err == nil && progress.Done() {
			break
		}
	}
	return n, blocks, nil
}

func generateTestChain() []*types.Block {
	generate := func(i int, g *core.BlockGen) {
		g.OffsetTime(5)
		g.SetExtra([]byte("test"))
		if i == 1 {
			// Test transactions are included in block #2.
			g.AddTx(testTx1)
			g.AddTx(testTx2)
		}
	}
	_, blocks, _ := core.GenerateChainWithGenesis(genesis, beacon.New(ethash.NewFaker()), 2, generate)
	return append([]*types.Block{genesis.ToBlock()}, blocks...)
}

func TestEthClient(t *testing.T) {
	backend, chain, err := newTestBackend(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := backend.Attach()
	defer backend.Close()
	defer client.Close()

	tests := map[string]struct {
		test func(t *testing.T)
	}{
		"Header": {
			func(t *testing.T) { testHeader(t, chain, client) },
		},
		"BalanceAt": {
			func(t *testing.T) { testBalanceAt(t, client) },
		},
		"TxInBlockInterrupted": {
			func(t *testing.T) { testTransactionInBlock(t, client) },
		},
		"ChainID": {
			func(t *testing.T) { testChainID(t, client) },
		},
		"GetBlock": {
			func(t *testing.T) { testGetBlock(t, client) },
		},
		"StatusFunctions": {
			func(t *testing.T) { testStatusFunctions(t, client) },
		},
		"CallContract": {
			func(t *testing.T) { testCallContract(t, client) },
		},
		"CallContractAtHash": {
			func(t *testing.T) { testCallContractAtHash(t, client) },
		},
		"AtFunctions": {
			func(t *testing.T) { testAtFunctions(t, client) },
		},
		"TransactionSender": {
			func(t *testing.T) { testTransactionSender(t, client) },
		},
	}

	t.Parallel()
	for name, tt := range tests {
		t.Run(name, tt.test)
	}
}

func testHeader(t *testing.T, chain []*types.Block, client *rpc.Client) {
	tests := map[string]struct {
		block   *big.Int
		want    *types.Header
		wantErr error
	}{
		"genesis": {
			block: big.NewInt(0),
			want:  chain[0].Header(),
		},
		"first_block": {
			block: big.NewInt(1),
			want:  chain[1].Header(),
		},
		"future_block": {
			block:   big.NewInt(1000000000),
			want:    nil,
			wantErr: ethereum.NotFound,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ec := ethclient.NewClient(client)
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()

			got, err := ec.HeaderByNumber(ctx, tt.block)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("HeaderByNumber(%v) error = %q, want %q", tt.block, err, tt.wantErr)
			}
			if got != nil && got.Number != nil && got.Number.Sign() == 0 {
				got.Number = big.NewInt(0) // hack to make DeepEqual work
			}
			if got.Hash() != tt.want.Hash() {
				t.Fatalf("HeaderByNumber(%v) got = %v, want %v", tt.block, got, tt.want)
			}
		})
	}
}

func testBalanceAt(t *testing.T, client *rpc.Client) {
	tests := map[string]struct {
		account common.Address
		block   *big.Int
		want    *big.Int
		wantErr error
	}{
		"valid_account_genesis": {
			account: testAddr,
			block:   big.NewInt(0),
			want:    testBalance,
		},
		"valid_account": {
			account: testAddr,
			block:   big.NewInt(1),
			want:    testBalance,
		},
		"non_existent_account": {
			account: common.Address{1},
			block:   big.NewInt(1),
			want:    big.NewInt(0),
		},
		"future_block": {
			account: testAddr,
			block:   big.NewInt(1000000000),
			want:    big.NewInt(0),
			wantErr: errors.New("header not found"),
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ec := ethclient.NewClient(client)
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()

			got, err := ec.BalanceAt(ctx, tt.account, tt.block)
			if tt.wantErr != nil && (err == nil || err.Error() != tt.wantErr.Error()) {
				t.Fatalf("BalanceAt(%x, %v) error = %q, want %q", tt.account, tt.block, err, tt.wantErr)
			}
			if got.Cmp(tt.want) != 0 {
				t.Fatalf("BalanceAt(%x, %v) = %v, want %v", tt.account, tt.block, got, tt.want)
			}
		})
	}
}

func testTransactionInBlock(t *testing.T, client *rpc.Client) {
	ec := ethclient.NewClient(client)

	// Get current block by number.
	block, err := ec.BlockByNumber(context.Background(), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Test tx in block not found.
	if _, err := ec.TransactionInBlock(context.Background(), block.Hash(), 20); err != ethereum.NotFound {
		t.Fatal("error should be ethereum.NotFound")
	}

	// Test tx in block found.
	tx, err := ec.TransactionInBlock(context.Background(), block.Hash(), 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tx.Hash() != testTx1.Hash() {
		t.Fatalf("unexpected transaction: %v", tx)
	}

	tx, err = ec.TransactionInBlock(context.Background(), block.Hash(), 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tx.Hash() != testTx2.Hash() {
		t.Fatalf("unexpected transaction: %v", tx)
	}

	// Test pending block
	_, err = ec.BlockByNumber(context.Background(), big.NewInt(int64(rpc.PendingBlockNumber)))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func testChainID(t *testing.T, client *rpc.Client) {
	ec := ethclient.NewClient(client)
	id, err := ec.ChainID(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id == nil || id.Cmp(params.AllDevChainProtocolChanges.ChainID) != 0 {
		t.Fatalf("ChainID returned wrong number: %+v", id)
	}
}

func testGetBlock(t *testing.T, client *rpc.Client) {
	ec := ethclient.NewClient(client)

	// Get current block number
	blockNumber, err := ec.BlockNumber(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if blockNumber != 2 {
		t.Fatalf("BlockNumber returned wrong number: %d", blockNumber)
	}
	// Get current block by number
	block, err := ec.BlockByNumber(context.Background(), new(big.Int).SetUint64(blockNumber))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if block.NumberU64() != blockNumber {
		t.Fatalf("BlockByNumber returned wrong block: want %d got %d", blockNumber, block.NumberU64())
	}
	// Get current block by hash
	blockH, err := ec.BlockByHash(context.Background(), block.Hash())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if block.Hash() != blockH.Hash() {
		t.Fatalf("BlockByHash returned wrong block: want %v got %v", block.Hash().Hex(), blockH.Hash().Hex())
	}
	// Get header by number
	header, err := ec.HeaderByNumber(context.Background(), new(big.Int).SetUint64(blockNumber))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if block.Header().Hash() != header.Hash() {
		t.Fatalf("HeaderByNumber returned wrong header: want %v got %v", block.Header().Hash().Hex(), header.Hash().Hex())
	}
	// Get header by hash
	headerH, err := ec.HeaderByHash(context.Background(), block.Hash())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if block.Header().Hash() != headerH.Hash() {
		t.Fatalf("HeaderByHash returned wrong header: want %v got %v", block.Header().Hash().Hex(), headerH.Hash().Hex())
	}
}

func testStatusFunctions(t *testing.T, client *rpc.Client) {
	ec := ethclient.NewClient(client)

	// Sync progress
	progress, err := ec.SyncProgress(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if progress != nil {
		t.Fatalf("unexpected progress: %v", progress)
	}

	// NetworkID
	networkID, err := ec.NetworkID(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if networkID.Cmp(big.NewInt(1337)) != 0 {
		t.Fatalf("unexpected networkID: %v", networkID)
	}

	// SuggestGasPrice
	gasPrice, err := ec.SuggestGasPrice(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gasPrice.Cmp(big.NewInt(1000000000)) != 0 {
		t.Fatalf("unexpected gas price: %v", gasPrice)
	}

	// SuggestGasTipCap
	gasTipCap, err := ec.SuggestGasTipCap(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gasTipCap.Cmp(big.NewInt(234375000)) != 0 {
		t.Fatalf("unexpected gas tip cap: %v", gasTipCap)
	}

	// BlobBaseFee
	blobBaseFee, err := ec.BlobBaseFee(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if blobBaseFee.Cmp(big.NewInt(1)) != 0 {
		t.Fatalf("unexpected blob base fee: %v", blobBaseFee)
	}

	// FeeHistory
	history, err := ec.FeeHistory(context.Background(), 1, big.NewInt(2), []float64{95, 99})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := &ethereum.FeeHistory{
		OldestBlock: big.NewInt(2),
		Reward: [][]*big.Int{
			{
				big.NewInt(234375000),
				big.NewInt(234375000),
			},
		},
		BaseFee: []*big.Int{
			big.NewInt(765625000),
			big.NewInt(671627818),
		},
		GasUsedRatio: []float64{0.008912678667376286},
	}
	if !reflect.DeepEqual(history, want) {
		t.Fatalf("FeeHistory result doesn't match expected: (got: %v, want: %v)", history, want)
	}

	// FeeHistory without reward percentiles
	history, err = ec.FeeHistory(context.Background(), 1, big.NewInt(2), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(history.Reward) != 0 || len(history.BaseFee) != 2 {
		t.Fatalf("unexpected fee history: %v", history)
	}
}

func testCallContractAtHash(t *testing.T, client *rpc.Client) {
	ec := ethclient.NewClient(client)

	// EstimateGas. The zero address is the coinbase of block 2, so the estimate
	// at the head doesn't create it but the call at block 1 does.
	msg := ethereum.CallMsg{
		From:  testAddr,
		To:    &common.Address{},
		Gas:   newAccountTransferGas,
		Value: big.NewInt(1),
	}
	gas, err := ec.EstimateGas(context.Background(), msg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gas != 21000 {
		t.Fatalf("unexpected gas price: %v", gas)
	}
	block, err := ec.HeaderByNumber(context.Background(), big.NewInt(1))
	if err != nil {
		t.Fatalf("BlockByNumber error: %v", err)
	}
	// CallContract
	if _, err := ec.CallContractAtHash(context.Background(), msg, block.Hash()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func testCallContract(t *testing.T, client *rpc.Client) {
	ec := ethclient.NewClient(client)

	// EstimateGas. The zero address is the coinbase of block 2, so the estimate
	// at the head doesn't create it but the call at block 1 does.
	msg := ethereum.CallMsg{
		From:  testAddr,
		To:    &common.Address{},
		Gas:   newAccountTransferGas,
		Value: big.NewInt(1),
	}
	gas, err := ec.EstimateGas(context.Background(), msg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gas != 21000 {
		t.Fatalf("unexpected gas price: %v", gas)
	}
	// CallContract
	if _, err := ec.CallContract(context.Background(), msg, big.NewInt(1)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// PendingCallContract
	if _, err := ec.PendingCallContract(context.Background(), msg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func testAtFunctions(t *testing.T, client *rpc.Client) {
	ec := ethclient.NewClient(client)

	block, err := ec.HeaderByNumber(context.Background(), big.NewInt(1))
	if err != nil {
		t.Fatalf("BlockByNumber error: %v", err)
	}

	// send a transaction for some interesting pending status
	if err := sendTransaction(ec); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// wait for the transaction to be included in the pending block
	for {
		// Check pending transaction count
		pending, err := ec.PendingTransactionCount(context.Background())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if pending == 1 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Query balance
	balance, err := ec.BalanceAt(context.Background(), testAddr, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	hashBalance, err := ec.BalanceAtHash(context.Background(), testAddr, block.Hash())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if balance.Cmp(hashBalance) == 0 {
		t.Fatalf("unexpected balance at hash: %v %v", balance, hashBalance)
	}
	penBalance, err := ec.PendingBalanceAt(context.Background(), testAddr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if balance.Cmp(penBalance) == 0 {
		t.Fatalf("unexpected balance: %v %v", balance, penBalance)
	}
	// NonceAt
	nonce, err := ec.NonceAt(context.Background(), testAddr, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	hashNonce, err := ec.NonceAtHash(context.Background(), testAddr, block.Hash())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if hashNonce == nonce {
		t.Fatalf("unexpected nonce at hash: %v %v", nonce, hashNonce)
	}
	penNonce, err := ec.PendingNonceAt(context.Background(), testAddr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if penNonce != nonce+1 {
		t.Fatalf("unexpected nonce: %v %v", nonce, penNonce)
	}
	// StorageAt
	storage, err := ec.StorageAt(context.Background(), testAddr, common.Hash{}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	hashStorage, err := ec.StorageAtHash(context.Background(), testAddr, common.Hash{}, block.Hash())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !bytes.Equal(storage, hashStorage) {
		t.Fatalf("unexpected storage at hash: %v %v", storage, hashStorage)
	}
	penStorage, err := ec.PendingStorageAt(context.Background(), testAddr, common.Hash{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !bytes.Equal(storage, penStorage) {
		t.Fatalf("unexpected storage: %v %v", storage, penStorage)
	}
	// CodeAt
	code, err := ec.CodeAt(context.Background(), testAddr, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	hashCode, err := ec.CodeAtHash(context.Background(), common.Address{}, block.Hash())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !bytes.Equal(code, hashCode) {
		t.Fatalf("unexpected code at hash: %v %v", code, hashCode)
	}
	penCode, err := ec.PendingCodeAt(context.Background(), testAddr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !bytes.Equal(code, penCode) {
		t.Fatalf("unexpected code: %v %v", code, penCode)
	}
	// Use HeaderByNumber to get a header for EstimateGasAtBlock and EstimateGasAtBlockHash
	latestHeader, err := ec.HeaderByNumber(context.Background(), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// EstimateGasAtBlock
	msg := ethereum.CallMsg{
		From:  testAddr,
		To:    &common.Address{},
		Gas:   21000,
		Value: big.NewInt(1),
	}
	gas, err := ec.EstimateGasAtBlock(context.Background(), msg, latestHeader.Number)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gas != 21000 {
		t.Fatalf("unexpected gas limit: %v", gas)
	}
	// EstimateGasAtBlockHash
	gas, err = ec.EstimateGasAtBlockHash(context.Background(), msg, latestHeader.Hash())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gas != 21000 {
		t.Fatalf("unexpected gas limit: %v", gas)
	}

	// Verify that sender address of pending transaction is saved in cache.
	pendingBlock, err := ec.BlockByNumber(context.Background(), big.NewInt(int64(rpc.PendingBlockNumber)))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// No additional RPC should be required, ensure the server is not asked by
	// canceling the context.
	sender, err := ec.TransactionSender(newCanceledContext(), pendingBlock.Transactions()[0], pendingBlock.Hash(), 0)
	if err != nil {
		t.Fatal("unable to recover sender:", err)
	}
	if sender != testAddr {
		t.Fatal("wrong sender:", sender)
	}
}

func testTransactionSender(t *testing.T, client *rpc.Client) {
	ec := ethclient.NewClient(client)
	ctx := context.Background()

	// Retrieve testTx1 via RPC.
	block2, err := ec.HeaderByNumber(ctx, big.NewInt(2))
	if err != nil {
		t.Fatal("can't get block 1:", err)
	}
	tx1, err := ec.TransactionInBlock(ctx, block2.Hash(), 0)
	if err != nil {
		t.Fatal("can't get tx:", err)
	}
	if tx1.Hash() != testTx1.Hash() {
		t.Fatalf("wrong tx hash %v, want %v", tx1.Hash(), testTx1.Hash())
	}

	// The sender address is cached in tx1, so no additional RPC should be required in
	// TransactionSender. Ensure the server is not asked by canceling the context here.
	sender1, err := ec.TransactionSender(newCanceledContext(), tx1, block2.Hash(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if sender1 != testAddr {
		t.Fatal("wrong sender:", sender1)
	}

	// Now try to get the sender of testTx2, which was not fetched through RPC.
	// TransactionSender should query the server here.
	sender2, err := ec.TransactionSender(ctx, testTx2, block2.Hash(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if sender2 != testAddr {
		t.Fatal("wrong sender:", sender2)
	}
}

func TestBlockReceiptsPreservesCanonicalFlag(t *testing.T) {
	srv := rpc.NewServer()
	service := &blockReceiptsTestService{calls: make(chan rpc.BlockNumberOrHash, 1)}
	if err := srv.RegisterName("eth", service); err != nil {
		t.Fatalf("failed to register service: %v", err)
	}
	defer srv.Stop()

	client := rpc.DialInProc(srv)
	defer client.Close()

	ec := ethclient.NewClient(client)
	defer ec.Close()

	hash := common.HexToHash("0x01")
	ref := rpc.BlockNumberOrHashWithHash(hash, true)

	if _, err := ec.BlockReceipts(context.Background(), ref); err != nil {
		t.Fatalf("BlockReceipts returned error: %v", err)
	}

	select {
	case call := <-service.calls:
		if call.BlockHash == nil || *call.BlockHash != hash {
			t.Fatalf("unexpected block hash: got %v, want %v", call.BlockHash, hash)
		}
		if !call.RequireCanonical {
			t.Fatalf("requireCanonical flag was lost: %+v", call)
		}
	default:
		t.Fatal("service was not called")
	}
}

type blockReceiptsTestService struct {
	calls chan rpc.BlockNumberOrHash
}

func (s *blockReceiptsTestService) GetBlockReceipts(ctx context.Context, block rpc.BlockNumberOrHash) ([]*types.Receipt, error) {
	s.calls <- block
	return []*types.Receipt{}, nil
}

func newCanceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	<-ctx.Done() // Ensure the close of the Done channel
	return ctx
}

func sendTransaction(ec *ethclient.Client) error {
	chainID, err := ec.ChainID(context.Background())
	if err != nil {
		return err
	}
	nonce, err := ec.NonceAt(context.Background(), testAddr, nil)
	if err != nil {
		return err
	}

	signer := types.LatestSignerForChainID(chainID)
	tx, err := types.SignNewTx(testKey, signer, &types.LegacyTx{
		Nonce:    nonce,
		To:       &common.Address{2},
		Value:    big.NewInt(1),
		Gas:      22000,
		GasPrice: big.NewInt(params.InitialBaseFee),
	})
	if err != nil {
		return err
	}
	return ec.SendTransaction(context.Background(), tx)
}

// Here we show how to get the error message of reverted contract call.
func ExampleRevertErrorData() {
	// First create an ethclient.Client instance.
	ctx := context.Background()
	ec, _ := ethclient.DialContext(ctx, exampleNode.HTTPEndpoint())

	// Call the contract.
	// Note we expect the call to return an error.
	contract := common.HexToAddress("290f1b36649a61e369c6276f6d29463335b4400c")
	call := ethereum.CallMsg{To: &contract, Gas: 30000}
	result, err := ec.CallContract(ctx, call, nil)
	if len(result) > 0 {
		panic("got result")
	}
	if err == nil {
		panic("call did not return error")
	}

	// Extract the low-level revert data from the error.
	revertData, ok := ethclient.RevertErrorData(err)
	if !ok {
		panic("unpacking revert failed")
	}
	fmt.Printf("revert: %x\n", revertData)

	// Parse the revert data to obtain the error message.
	message, err := abi.UnpackRevert(revertData)
	if err != nil {
		panic("parsing ABI error failed: " + err.Error())
	}
	fmt.Println("message:", message)

	// Output:
	// revert: 08c379a00000000000000000000000000000000000000000000000000000000000000020000000000000000000000000000000000000000000000000000000000000000a75736572206572726f72
	// message: user error
}

func TestSimulateV1(t *testing.T) {
	backend, _, err := newTestBackend(nil)
	if err != nil {
		t.Fatalf("Failed to create test backend: %v", err)
	}
	defer backend.Close()

	client := ethclient.NewClient(backend.Attach())
	defer client.Close()

	ctx := context.Background()

	// Get current base fee
	header, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		t.Fatalf("Failed to get header: %v", err)
	}

	// Simple test: transfer ETH from one account to another
	from := testAddr
	to := common.HexToAddress("0x0000000000000000000000000000000000000001")
	value := big.NewInt(100)
	gas := uint64(300000)
	maxFeePerGas := new(big.Int).Mul(header.BaseFee, big.NewInt(2))

	opts := ethclient.SimulateOptions{
		BlockStateCalls: []ethclient.SimulateBlock{
			{
				Calls: []ethereum.CallMsg{
					{
						From:      from,
						To:        &to,
						Value:     value,
						Gas:       gas,
						GasFeeCap: maxFeePerGas,
					},
				},
			},
		},
		Validation: true,
	}

	results, err := client.SimulateV1(ctx, opts, nil)
	if err != nil {
		t.Fatalf("SimulateV1 failed: %v", err)
	}

	if len(results) != 1 {
		t.Fatalf("expected 1 block result, got %d", len(results))
	}

	if len(results[0].Calls) != 1 {
		t.Fatalf("expected 1 call result, got %d", len(results[0].Calls))
	}

	// Check that the transaction succeeded
	if results[0].Calls[0].Status != 1 {
		t.Errorf("expected status 1 (success), got %d", results[0].Calls[0].Status)
	}

	if results[0].Calls[0].Error != nil {
		t.Errorf("expected no error, got %v", results[0].Calls[0].Error)
	}
	if results[0].Calls[0].MaxUsedGas == 0 {
		t.Error("expected maxUsedGas to be set")
	}
	if results[0].Calls[0].MaxUsedGas < results[0].Calls[0].GasUsed {
		t.Errorf("expected maxUsedGas >= gasUsed, got %d < %d", results[0].Calls[0].MaxUsedGas, results[0].Calls[0].GasUsed)
	}
}

func TestSimulateV1WithBlockOverrides(t *testing.T) {
	backend, _, err := newTestBackend(nil)
	if err != nil {
		t.Fatalf("Failed to create test backend: %v", err)
	}
	defer backend.Close()

	client := ethclient.NewClient(backend.Attach())
	defer client.Close()

	ctx := context.Background()

	// Get current base fee
	header, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		t.Fatalf("Failed to get header: %v", err)
	}

	from := testAddr
	to := common.HexToAddress("0x0000000000000000000000000000000000000001")
	value := big.NewInt(100)
	gas := uint64(300000)
	maxFeePerGas := new(big.Int).Mul(header.BaseFee, big.NewInt(2))

	// Override timestamp only
	timestamp := uint64(1234567890)

	opts := ethclient.SimulateOptions{
		BlockStateCalls: []ethclient.SimulateBlock{
			{
				BlockOverrides: &ethereum.BlockOverrides{
					Time: timestamp,
				},
				Calls: []ethereum.CallMsg{
					{
						From:      from,
						To:        &to,
						Value:     value,
						Gas:       gas,
						GasFeeCap: maxFeePerGas,
					},
				},
			},
		},
		Validation: true,
	}

	results, err := client.SimulateV1(ctx, opts, nil)
	if err != nil {
		t.Fatalf("SimulateV1 with block overrides failed: %v", err)
	}

	if len(results) != 1 {
		t.Fatalf("expected 1 block result, got %d", len(results))
	}

	// Verify the timestamp was overridden
	if results[0].Timestamp != timestamp {
		t.Errorf("expected timestamp %d, got %d", timestamp, results[0].Timestamp)
	}
}

func TestSimulateV1WithStateOverrides(t *testing.T) {
	backend, _, err := newTestBackend(nil)
	if err != nil {
		t.Fatalf("Failed to create test backend: %v", err)
	}
	defer backend.Close()

	client := ethclient.NewClient(backend.Attach())
	defer client.Close()

	ctx := context.Background()

	// Get current base fee
	header, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		t.Fatalf("Failed to get header: %v", err)
	}

	from := testAddr
	to := common.HexToAddress("0x0000000000000000000000000000000000000001")
	value := big.NewInt(1000000000000000000) // 1 ETH
	gas := uint64(300000)
	maxFeePerGas := new(big.Int).Mul(header.BaseFee, big.NewInt(2))

	// Override the balance of the 'from' address
	balanceStr := "1000000000000000000000"
	balance := new(big.Int)
	balance.SetString(balanceStr, 10)

	stateOverrides := map[common.Address]ethereum.OverrideAccount{
		from: {
			Balance: balance,
		},
	}

	opts := ethclient.SimulateOptions{
		BlockStateCalls: []ethclient.SimulateBlock{
			{
				StateOverrides: stateOverrides,
				Calls: []ethereum.CallMsg{
					{
						From:      from,
						To:        &to,
						Value:     value,
						Gas:       gas,
						GasFeeCap: maxFeePerGas,
					},
				},
			},
		},
		Validation: true,
	}

	results, err := client.SimulateV1(ctx, opts, nil)
	if err != nil {
		t.Fatalf("SimulateV1 with state overrides failed: %v", err)
	}

	if len(results) != 1 {
		t.Fatalf("expected 1 block result, got %d", len(results))
	}

	if results[0].Calls[0].Status != 1 {
		t.Errorf("expected status 1 (success), got %d", results[0].Calls[0].Status)
	}
}

func TestSimulateV1WithBlockNumberOrHash(t *testing.T) {
	backend, _, err := newTestBackend(nil)
	if err != nil {
		t.Fatalf("Failed to create test backend: %v", err)
	}
	defer backend.Close()

	client := ethclient.NewClient(backend.Attach())
	defer client.Close()

	ctx := context.Background()

	// Get current base fee
	header, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		t.Fatalf("Failed to get header: %v", err)
	}

	from := testAddr
	to := common.HexToAddress("0x0000000000000000000000000000000000000001")
	value := big.NewInt(100)
	gas := uint64(300000)
	maxFeePerGas := new(big.Int).Mul(header.BaseFee, big.NewInt(2))

	opts := ethclient.SimulateOptions{
		BlockStateCalls: []ethclient.SimulateBlock{
			{
				Calls: []ethereum.CallMsg{
					{
						From:      from,
						To:        &to,
						Value:     value,
						Gas:       gas,
						GasFeeCap: maxFeePerGas,
					},
				},
			},
		},
		Validation: true,
	}

	// Simulate on the latest block
	latest := rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber)
	results, err := client.SimulateV1(ctx, opts, &latest)
	if err != nil {
		t.Fatalf("SimulateV1 with latest block failed: %v", err)
	}

	if len(results) != 1 {
		t.Fatalf("expected 1 block result, got %d", len(results))
	}
}

// genesisAlloc funds the test accounts on top of the system contracts every
// enabled fork calls into.
func genesisAlloc() types.GenesisAlloc {
	alloc := core.SystemContractAllocs()
	alloc[testAddr] = types.Account{Balance: testBalance}
	alloc[revertContractAddr] = types.Account{Code: revertCode}
	return alloc
}

// blockAccessListTestService serves either a Geth access list or a raw RPC response.
type blockAccessListTestService struct {
	response any
}

func (s *blockAccessListTestService) GetBlockAccessList(ctx context.Context, block rpc.BlockNumberOrHash) (any, error) {
	return s.response, nil
}

// testBlockAccessList builds the fixture through the construction API the
// block builder uses.
func testBlockAccessList() *bal.BlockAccessList {
	addr1 := common.HexToAddress("0x000f3df6d732807ef1319fb7b8bb8522d0beac02")
	addr2 := common.HexToAddress("0x8943545177806ed17b9f23f0a21ee5948ecaa776")
	b := bal.NewConstructionBlockAccessList()
	b.StorageWrite(0, addr1, common.HexToHash("0x152f"), common.HexToHash("0x01"))
	b.StorageRead(addr1, common.HexToHash("0x02"))
	b.BalanceChange(1, addr2, uint256.NewInt(1000000000000000000))
	b.NonceChange(addr2, 1, 1)
	return b.ToEncodingObj()
}

func TestGetBlockAccessList(t *testing.T) {
	srv := rpc.NewServer()
	service := &blockAccessListTestService{
		response: testBlockAccessList(),
	}
	if err := srv.RegisterName("eth", service); err != nil {
		t.Fatalf("failed to register service: %v", err)
	}
	defer srv.Stop()

	client := rpc.DialInProc(srv)
	defer client.Close()

	ec := ethclient.NewClient(client)
	defer ec.Close()

	hash := common.HexToHash("0x01")
	ref := rpc.BlockNumberOrHashWithHash(hash, true)

	entries, err := ec.GetBlockAccessList(context.Background(), ref)
	if err != nil {
		t.Fatalf("GetBlockAccessList returned error: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}
	addr1 := common.HexToAddress("0x000f3df6d732807ef1319fb7b8bb8522d0beac02")
	addr2 := common.HexToAddress("0x8943545177806ed17b9f23f0a21ee5948ecaa776")
	if entries[0].Address != addr1 || entries[1].Address != addr2 {
		t.Fatalf("unexpected entry addresses: %s, %s", entries[0].Address, entries[1].Address)
	}
	storage := entries[0].StorageChanges
	if len(storage) != 1 || storage[0].Slot == nil || (*uint256.Int)(storage[0].Slot).CmpUint64(0x152f) != 0 {
		t.Fatalf("unexpected storage changes: %+v", entries[0].StorageChanges)
	}
	if len(storage[0].SlotChanges) != 1 || storage[0].SlotChanges[0].BlockAccessIndex != 0 {
		t.Fatalf("unexpected slot changes: %+v", storage[0].SlotChanges)
	}
	if pv := storage[0].SlotChanges[0].PostValue; pv == nil || (*uint256.Int)(pv).CmpUint64(1) != 0 {
		t.Fatalf("unexpected post value: %v", storage[0].SlotChanges[0].PostValue)
	}
	if len(entries[0].StorageReads) != 1 || (*uint256.Int)(&entries[0].StorageReads[0]).CmpUint64(2) != 0 {
		t.Fatalf("unexpected storage reads: %+v", entries[0].StorageReads)
	}
	balance := entries[1].BalanceChanges[0].PostBalance
	if balance == nil || (*uint256.Int)(balance).CmpUint64(1000000000000000000) != 0 {
		t.Fatalf("unexpected balance change: %v", entries[1].BalanceChanges[0].PostBalance)
	}
	if entries[1].NonceChanges[0].PostNonce != 1 {
		t.Fatalf("unexpected nonce change: %+v", entries[1].NonceChanges)
	}

	// A null result maps to ethereum.NotFound, an empty result decodes to an
	// empty list.
	service.response = nil
	if _, err := ec.GetBlockAccessList(context.Background(), ref); !errors.Is(err, ethereum.NotFound) {
		t.Fatalf("expected ethereum.NotFound for null result, got %v", err)
	}
	var empty bal.BlockAccessList
	service.response = &empty
	got, err := ec.GetBlockAccessList(context.Background(), ref)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("expected empty list, got %v err=%v", got, err)
	}
}

func TestGetBlockAccessListExecutionAPI(t *testing.T) {
	srv := rpc.NewServer()
	defer srv.Stop()
	service := new(blockAccessListTestService)
	if err := srv.RegisterName("eth", service); err != nil {
		t.Fatal(err)
	}
	ec := ethclient.NewClient(rpc.DialInProc(srv))
	defer ec.Close()
	ref := rpc.BlockNumberOrHashWithNumber(1)

	// The execution-apis schema uses index/value and key/changes. Storage
	// words are 32-byte data, though some clients return quantities.
	for _, tc := range []struct {
		name  string
		width int
	}{
		{"quantity", 1},
		{"padded", 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			word := func(n int) string { return fmt.Sprintf("0x%0*x", tc.width, n) }
			service.response = json.RawMessage(fmt.Sprintf(`[{
				"address":"0x0000000000000000000000000000000000000001",
				"storageChanges":[{"key":"%s","changes":[{"index":"0x2","value":"%s"}]}],
				"storageReads":["%s"],
				"balanceChanges":[{"index":"0x3","value":"0x4"}],
				"nonceChanges":[{"index":"0x0","value":"0x5"}],
				"codeChanges":[{"index":"0x6","code":"0x6000"}]
			}]`, word(1), word(2), word(3)))
			got, err := ec.GetBlockAccessList(t.Context(), ref)
			if err != nil {
				t.Fatal(err)
			}
			want := []ethclient.BlockAccessListEntry{{
				Address: common.HexToAddress("0x1"),
				StorageChanges: []ethclient.StorageChangesEntry{{
					Slot:        &hexutil.U256{1},
					SlotChanges: []ethclient.StorageChangeEntry{{BlockAccessIndex: 2, PostValue: &hexutil.U256{2}}},
				}},
				StorageReads:   []hexutil.U256{{3}},
				BalanceChanges: []ethclient.BalanceChangeEntry{{BlockAccessIndex: 3, PostBalance: &hexutil.U256{4}}},
				NonceChanges:   []ethclient.NonceChangeEntry{{BlockAccessIndex: 0, PostNonce: 5}},
				CodeChanges:    []ethclient.CodeChangeEntry{{BlockAccessIndex: 6, NewCode: hexutil.Bytes{0x60, 0}}},
			}}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("access list mismatch: got %+v, want %+v", got, want)
			}
		})
	}

	// Only full 32-byte data may have leading zeroes. Other inputs should
	// retain the quantity decoder's validation.
	for _, invalid := range []string{`"0x01"`, `null`, `"0x000000000000000000000000000000000000000000000000000000000000000g"`} {
		service.response = json.RawMessage(fmt.Sprintf(`[{"storageReads":[%s]}]`, invalid))
		if _, err := ec.GetBlockAccessList(t.Context(), ref); err == nil {
			t.Errorf("accepted invalid storage read %s", invalid)
		}
	}
}
