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

package miner

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"fmt"
	"math/big"
	"math/rand"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/blobpool"
	"github.com/ethereum/go-ethereum/core/txpool/legacypool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/miner/parallel"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// Contracts of the parallel fill's workloads.
var (
	// counterCode increments slot 0.
	counterCode = common.FromHex("0x60005460010160005500")
	// payCode sends one wei to the fee recipient, and revertPayCode then reverts.
	payCode       = common.FromHex("0x6000600060006000600141" + "5af15000")
	revertPayCode = common.FromHex("0x6000600060006000600141" + "5af150" + "60006000fd")
	// revertCode writes slot 1 and reverts.
	revertCode = common.FromHex("0x600160015560006000fd")
	// destructCode self-destructs to the caller: under EIP-6780 a contract
	// created before only sends its balance.
	destructCode = common.FromHex("0x33ff")
	// factoryCode creates, with the call's value, a contract whose init code
	// self-destructs to the factory.
	factoryCode = common.FromHex("0x6133ff60005260026" + "01e34f05000")
	// drainCode sends the balance of the account running it to the caller.
	drainCode = common.FromHex("0x600060006000600047335af15000")
	// payoutCode sends one wei to the caller, while it has any.
	payoutCode = common.FromHex("0x6000600060006000600133" + "5af15000")
	// readCode stores the fee recipient's balance in slot 0.
	readCode = common.FromHex("0x413160005500")
	// create2Code creates a contract with salt 0 from metaInit.
	create2Code = common.FromHex("0x73" + "6000546001016000556133ff6000526002601ef3" + "6000526000601460" + "0c6000f55000")
	// selfDelegateCode delegates the account running it to the address in the
	// call's data (EIP-7851).
	selfDelegateCode = common.FromHex("0x5f35a7")

	// Init code: SSTORE(5, 0x2a), then deploy a STOP.
	deployInit = common.FromHex("0x602a60055560006000536001" + "6000f3")
	// Init code: SSTORE(5, 0x2a), then self-destruct to the caller or to
	// itself, deleting the contract in its creation.
	destructInit = common.FromHex("0x602a60055533ff")
	burnInit     = common.FromHex("0x602a60055530ff")
	// Init code: increment slot 0, then deploy destructCode. Before EIP-6780,
	// the contract it makes deletes itself and its storage when called, and
	// create2Code makes it again, also after a transfer recreated the account
	// as a plain one.
	metaInit = common.FromHex("0x6000546001016000556133ff6000526002601ef3")
)

// parallelBlob is a blob of the workloads, as the blob pool keeps it.
type parallelBlob struct {
	hash       common.Hash
	commitment kzg4844.Commitment
	proofs     []kzg4844.Proof
	cells      []kzg4844.Cell
}

// parallelBlobs computes the workloads' blobs once.
var parallelBlobs = sync.OnceValue(func() []parallelBlob {
	var blobs []parallelBlob
	for i := range 3 {
		blob := &kzg4844.Blob{byte(i + 1)}
		commitment, err := kzg4844.BlobToCommitment(blob)
		if err != nil {
			panic(err)
		}
		proofs, err := kzg4844.ComputeCellProofs(blob)
		if err != nil {
			panic(err)
		}
		cells, err := kzg4844.ComputeCells([]kzg4844.Blob{*blob})
		if err != nil {
			panic(err)
		}
		hash := kzg4844.CalcBlobHashV1(sha256.New(), &commitment)
		blobs = append(blobs, parallelBlob{hash: hash, commitment: commitment, proofs: proofs, cells: cells})
	}
	return blobs
})

type parallelWorkload struct {
	config       *params.ChainConfig
	alloc        types.GenesisAlloc
	keys         []*ecdsa.PrivateKey // senders
	addrs        []common.Address
	delegated    []int            // senders delegated to drainCode
	redelegating []common.Address // accounts running selfDelegateCode, from Bogota
	nonces       map[int]uint64
	contracts    map[string]common.Address
	txs          []*types.Transaction
	rand         *rand.Rand

	// Blob transactions have senders of their own: the pool keeps an
	// account's transactions in one subpool.
	blobKeys   []*ecdsa.PrivateKey
	blobNonces []uint64
	blobTxs    []*blobpool.BlobTxForPool

	excessBlobGas *uint64 // the genesis's, if not none
}

func newParallelWorkload(config *params.ChainConfig, seed int64) *parallelWorkload {
	w := &parallelWorkload{
		config:    config,
		alloc:     core.SystemContractAllocs(),
		nonces:    make(map[int]uint64),
		contracts: make(map[string]common.Address),
		rand:      rand.New(rand.NewSource(seed)),
	}
	for i, code := range [][]byte{counterCode, payCode, revertPayCode, revertCode, destructCode, factoryCode, drainCode, payoutCode, readCode, create2Code} {
		addr := common.BigToAddress(big.NewInt(int64(0xc000 + i)))
		w.alloc[addr] = types.Account{Code: code, Nonce: 1, Balance: big.NewInt(params.GWei)}
		w.contracts[[]string{"counter", "pay", "revertPay", "revert", "destruct", "factory", "drain", "payout", "read", "create2"}[i]] = addr
	}
	// The contract create2Code makes, there already, with storage.
	meta := crypto.CreateAddress2(w.contracts["create2"], common.Hash{}, crypto.Keccak256(metaInit))
	w.alloc[meta] = types.Account{Code: destructCode, Nonce: 1, Balance: big.NewInt(params.GWei), Storage: map[common.Hash]common.Hash{{}: {1}}}
	w.contracts["meta"] = meta
	// The payout runs dry after a few calls.
	w.alloc[w.contracts["payout"]] = types.Account{Code: payoutCode, Nonce: 1, Balance: big.NewInt(5)}
	// Few senders make long nonce chains and hot accounts, many make wide
	// blocks.
	senders := 4
	if w.rand.Intn(2) == 0 {
		senders = 48
	}
	for i := range senders + 8 {
		key, _ := crypto.GenerateKey()
		addr := crypto.PubkeyToAddress(key.PublicKey)
		w.keys = append(w.keys, key)
		w.addrs = append(w.addrs, addr)
		account := types.Account{Balance: new(big.Int).Mul(big.NewInt(100), big.NewInt(params.Ether))}
		switch {
		case i >= senders+4:
			// Authorities of set-code transactions: one transaction each.
		case i >= senders:
			// Delegated to the drainer: one transaction each, which fails
			// once someone drained the account.
			if config.IsPrague(common.Big0, 0) {
				account.Code = types.AddressToEIP7702Delegation(w.contracts["drain"])
			}
			account.Balance = big.NewInt(params.Ether)
			w.delegated = append(w.delegated, i)
		default:
			// Creations at funded addresses.
			for n := range 3 {
				w.alloc[crypto.CreateAddress(addr, uint64(n))] = types.Account{Balance: big.NewInt(params.GWei)}
			}
		}
		w.alloc[addr] = account
	}
	if config.IsBogota(common.Big0, 0) {
		w.contracts["selfDelegate"] = common.BigToAddress(big.NewInt(0xc0ff))
		w.alloc[w.contracts["selfDelegate"]] = types.Account{Code: selfDelegateCode, Nonce: 1}
		for i := range 2 {
			addr := common.BigToAddress(big.NewInt(int64(0xd000 + i)))
			w.alloc[addr] = types.Account{Code: types.AddressToEIP7702Delegation(w.contracts["selfDelegate"]), Balance: big.NewInt(params.GWei)}
			w.redelegating = append(w.redelegating, addr)
		}
	}
	if config.IsCancun(common.Big0, 0) {
		for range 4 {
			key, _ := crypto.GenerateKey()
			w.blobKeys = append(w.blobKeys, key)
			w.blobNonces = append(w.blobNonces, 0)
			w.alloc[crypto.PubkeyToAddress(key.PublicKey)] = types.Account{Balance: new(big.Int).Mul(big.NewInt(100), big.NewInt(params.Ether))}
		}
	}
	return w
}

func (w *parallelWorkload) signer() types.Signer { return types.LatestSigner(w.config) }

// add signs a transaction from sender i.
func (w *parallelWorkload) add(i int, to *common.Address, value *big.Int, gas uint64, data []byte) *types.Transaction {
	tip := big.NewInt(int64(1+w.rand.Intn(20)) * params.GWei)
	tx := types.MustSignNewTx(w.keys[i], w.signer(), &types.DynamicFeeTx{
		ChainID:   w.config.ChainID,
		Nonce:     w.nonces[i],
		To:        to,
		Value:     value,
		Gas:       gas,
		GasFeeCap: new(big.Int).Add(tip, big.NewInt(20*params.GWei)),
		GasTipCap: tip,
		Data:      data,
	})
	w.nonces[i]++
	w.txs = append(w.txs, tx)
	return tx
}

// setCode signs a set-code transaction from sender i delegating authority to
// target.
func (w *parallelWorkload) setCode(i, authority int, target common.Address) {
	auth, err := types.SignSetCode(w.keys[authority], types.SetCodeAuthorization{
		ChainID: *uint256.MustFromBig(w.config.ChainID),
		Address: target,
		Nonce:   0,
	})
	if err != nil {
		panic(err)
	}
	tip := uint256.NewInt(uint64(1+w.rand.Intn(20)) * params.GWei)
	tx := types.MustSignNewTx(w.keys[i], w.signer(), &types.SetCodeTx{
		ChainID:   uint256.MustFromBig(w.config.ChainID),
		Nonce:     w.nonces[i],
		To:        w.addrs[authority],
		Gas:       300_000,
		GasFeeCap: new(uint256.Int).Add(tip, uint256.NewInt(20*params.GWei)),
		GasTipCap: tip,
		AuthList:  []types.SetCodeAuthorization{auth},
	})
	w.nonces[i]++
	w.txs = append(w.txs, tx)
}

// blobTx signs a blob transaction with n blobs from blob sender i. The blob
// pool hands out its transactions with one time, so two with equal tips would
// come out in the order of the heap's layout, which differs between builds and
// between the fills: each gets a tip of its own.
func (w *parallelWorkload) blobTx(i, n int) {
	var (
		tip    = uint256.NewInt(uint64(1+w.rand.Intn(20))*params.GWei + uint64(len(w.blobTxs)) + 1)
		hashes []common.Hash
		sc     = &types.BlobTxCellSidecar{Version: types.BlobSidecarVersion1, Custody: types.CustodyBitmapAll}
	)
	for _, blob := range parallelBlobs()[:n] {
		hashes = append(hashes, blob.hash)
		sc.Commitments = append(sc.Commitments, blob.commitment)
		sc.Proofs = append(sc.Proofs, blob.proofs...)
		sc.Cells = append(sc.Cells, blob.cells...)
	}
	tx := types.MustSignNewTx(w.blobKeys[i], w.signer(), &types.BlobTx{
		ChainID:    uint256.MustFromBig(w.config.ChainID),
		Nonce:      w.blobNonces[i],
		To:         w.addrs[w.rand.Intn(len(w.addrs))],
		Value:      uint256.NewInt(1),
		Gas:        100_000,
		GasFeeCap:  new(uint256.Int).Add(tip, uint256.NewInt(20*params.GWei)),
		GasTipCap:  tip,
		BlobFeeCap: uint256.NewInt(params.GWei),
		BlobHashes: hashes,
	})
	w.blobNonces[i]++
	w.blobTxs = append(w.blobTxs, &blobpool.BlobTxForPool{Tx: tx, CellSidecar: sc})
}

// generate makes the workload's transactions: transfers, calls of a hot
// counter, payments to the fee recipient (in calls that revert too), reads of
// its balance, reverts, contract creations and self-destructions, payouts from
// a contract running dry, a contract deleted and created again at one address
// before Cancun, EIP-7702 delegations from Prague, from Cancun blob
// transactions with more blobs than the block takes, and from Bogota calls of
// accounts running selfDelegateCode, which delegates each to the counter or
// again to the contract holding the code; later calls of the account follow
// the new delegation (EIP-7851). The fill skips the transactions of drained
// delegated accounts and of authorities whose nonce a delegation used.
//
// With tight gas limits, the workload holds the transfers and calls alone, and
// the candidates of one run of the engine need more gas than the block has.
func (w *parallelWorkload) generate(n int, tight bool) {
	senders := len(w.keys) - 8
	pick := func() int { return w.rand.Intn(senders) }
	to := func(addr common.Address) *common.Address { return &addr }
	value := func() *big.Int { return big.NewInt(w.rand.Int63n(params.GWei)) }
	transferGas, callGas, kinds := uint64(100_000), uint64(200_000), 14
	if !w.config.IsCancun(common.Big0, 0) {
		kinds = 17 // the contract at meta can be deleted, and created again
	}
	if tight {
		transferGas, callGas, kinds = params.TxGas, 100_000, 8
	}

	// The delegated and the authorities send their only transactions first:
	// the pool takes no more from them.
	for n, i := range w.delegated {
		if n%2 == 0 {
			w.add(i, to(w.addrs[pick()]), big.NewInt(params.Ether/2), 100_000, nil)
		} else {
			w.add(i, to(w.contracts["counter"]), nil, 100_000, nil)
		}
	}
	for i := senders + 4; i < senders+8; i++ {
		w.add(i, to(w.addrs[pick()]), value(), 100_000, nil)
	}
	for range n {
		i := pick()
		switch w.rand.Intn(kinds) {
		case 0, 1:
			w.add(i, to(w.addrs[pick()]), value(), transferGas, nil)
		case 2:
			// a new account, which costs state gas under Amsterdam
			w.add(i, to(common.BigToAddress(big.NewInt(w.rand.Int63()))), value(), 250_000, nil)
		case 3, 4:
			w.add(i, to(w.contracts["counter"]), nil, callGas, nil)
		case 5:
			w.add(i, to(w.contracts["pay"]), nil, callGas, nil)
		case 6:
			w.add(i, to(w.contracts["revertPay"]), nil, callGas, nil)
		case 7:
			w.add(i, to(w.contracts["revert"]), nil, callGas, nil)
		case 8:
			init := [][]byte{deployInit, destructInit, burnInit}[w.rand.Intn(3)]
			w.add(i, nil, value(), 500_000, init)
		case 9:
			if w.rand.Intn(2) == 0 {
				w.add(i, to(w.contracts["destruct"]), nil, 200_000, nil)
			} else {
				w.add(i, to(w.contracts["factory"]), value(), 500_000, nil)
			}
		case 10:
			// Drain a delegated account, or call an authority.
			if w.rand.Intn(2) == 0 {
				w.add(i, to(w.addrs[w.delegated[w.rand.Intn(len(w.delegated))]]), nil, 200_000, nil)
			} else {
				w.add(i, to(w.addrs[senders+4+w.rand.Intn(4)]), nil, 200_000, nil)
			}
		case 11:
			if w.config.IsPrague(common.Big0, 0) {
				w.setCode(i, senders+4+w.rand.Intn(4), w.contracts["counter"])
			} else {
				w.add(i, to(w.addrs[pick()]), value(), transferGas, nil)
			}
		case 12:
			w.add(i, to(w.contracts["payout"]), nil, callGas, nil)
		case 13:
			w.add(i, to(w.contracts["read"]), nil, callGas, nil)
		case 14:
			w.add(i, to(w.contracts["meta"]), nil, callGas, nil)
		case 15:
			w.add(i, to(w.contracts["meta"]), value(), transferGas, nil)
		case 16:
			w.add(i, to(w.contracts["create2"]), nil, 300_000, nil)
		}
	}
	for range 4 * len(w.redelegating) {
		target := []common.Address{w.contracts["counter"], w.contracts["selfDelegate"]}[w.rand.Intn(2)]
		addr := w.redelegating[w.rand.Intn(len(w.redelegating))]
		w.add(pick(), &addr, nil, callGas, common.LeftPadBytes(target.Bytes(), 32))
	}
	for i := range w.blobKeys {
		for range 1 + w.rand.Intn(3) {
			w.blobTx(i, 1+w.rand.Intn(3))
		}
	}
}

// genesis returns the genesis of the workload's chain.
func (w *parallelWorkload) genesis(gasLimit uint64) *core.Genesis {
	return &core.Genesis{
		Config:        w.config,
		Alloc:         w.alloc,
		GasLimit:      gasLimit,
		BaseFee:       big.NewInt(params.InitialBaseFee),
		Difficulty:    common.Big0,
		ExcessBlobGas: w.excessBlobGas,
	}
}

// newParallelTestMiner returns a miner on the workload's genesis, with its
// transactions in the pool.
func newParallelTestMiner(t *testing.T, w *parallelWorkload, gasLimit uint64) *Miner {
	return newParallelTestMinerConfig(t, w, gasLimit, &core.BlockChainConfig{ArchiveMode: true})
}

// newParallelTestMinerConfig is newParallelTestMiner on a chain with the given
// configuration.
func newParallelTestMinerConfig(t *testing.T, w *parallelWorkload, gasLimit uint64, cfg *core.BlockChainConfig) *Miner {
	engine := beacon.New(ethash.NewFaker())
	gspec := w.genesis(gasLimit)
	chain, err := core.NewBlockChain(rawdb.NewMemoryDatabase(), gspec, engine, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(chain.Stop)
	var (
		subpools = []txpool.SubPool{legacypool.New(testTxPoolConfig, chain)}
		blobs    *blobpool.BlobPool
	)
	if len(w.blobTxs) > 0 {
		blobs = blobpool.New(blobpool.Config{}, chain, nil)
		subpools = append(subpools, blobs)
	}
	pool, _ := txpool.New(testTxPoolConfig.PriceLimit, chain, subpools)
	t.Cleanup(func() { pool.Close() })

	for _, tx := range w.blobTxs {
		if err := blobs.AddPooledTx(tx); err != nil {
			t.Fatalf("blob pool: %v", err)
		}
	}

	// The ordering breaks ties in tip by arrival time, and a tie in both by the
	// heap's layout, which differs between builds. Clocks that tick coarsely
	// (Windows') give many of the transactions one time: give each its own, in
	// the order they were made.
	start := time.Now()
	for i, tx := range w.txs {
		tx.SetTime(start.Add(time.Duration(i)))
	}
	accepted := 0
	for _, err := range pool.Add(w.txs, true) {
		if err == nil {
			accepted++
		}
	}
	if accepted < len(w.txs)*9/10 {
		t.Fatalf("pool took %d of %d transactions", accepted, len(w.txs))
	}
	config := testConfig
	config.GasCeil = gspec.GasLimit
	config.Recommit = time.Hour // no build ends before its fill
	return New(&testWorkerBackend{chain: chain, txPool: pool}, config, engine)
}

func (miner *Miner) parallelTestParams(coinbase common.Address) *generateParams {
	parent := miner.chain.CurrentBlock()
	params := &generateParams{
		timestamp:   parent.Time + 12,
		forceTime:   true,
		parentHash:  parent.Hash(),
		coinbase:    coinbase,
		random:      common.Hash{0x01},
		withdrawals: types.Withdrawals{{Index: 1, Validator: 2, Address: coinbase, Amount: 1}},
	}
	if miner.chainConfig.IsCancun(new(big.Int).Add(parent.Number, common.Big1), params.timestamp) {
		params.beaconRoot = &common.Hash{0x02}
	}
	if miner.chainConfig.IsAmsterdam(new(big.Int).Add(parent.Number, common.Big1), params.timestamp) {
		params.slotNum = new(uint64)
	}
	return params
}

// forkConfig returns a merged chain config whose latest fork from genesis on
// is fork: shanghai, osaka, amsterdam or bogota.
func forkConfig(fork string) *params.ChainConfig {
	config := *params.MergedTestChainConfig
	config.BlobScheduleConfig = params.DefaultBlobSchedule
	switch fork {
	case "shanghai":
		config.CancunTime, config.PragueTime, config.OsakaTime = nil, nil, nil
		config.BlobScheduleConfig = nil
	case "amsterdam":
		config.AmsterdamTime = new(uint64)
	case "bogota":
		config.AmsterdamTime, config.BogotaTime = new(uint64), new(uint64)
	}
	return &config
}

// TestParallelFill builds blocks of random workloads sequentially and with the
// parallel engine, and checks that they are the same.
func TestParallelFill(t *testing.T) {
	var total parallel.Stats
	for _, fork := range []string{"shanghai", "osaka", "amsterdam", "bogota"} {
		config := forkConfig(fork)
		for seed := int64(1); seed <= 8; seed++ {
			t.Run(fmt.Sprintf("%s/%d", fork, seed), func(t *testing.T) {
				w := newParallelWorkload(config, seed)
				// Half the blocks take all the transactions, half fill up.
				fill := seed%2 == 1
				w.generate(150+w.rand.Intn(100), fill)
				gasLimit := map[bool]uint64{false: 30_000_000, true: 4_000_000}[fill]
				if seed == 2 {
					gasLimit = 1 << 62 // a planning budget of four times the gas overflows
				}
				miner := newParallelTestMiner(t, w, gasLimit)

				// The fee recipient is one of the senders, or not; some
				// senders go first.
				coinbase := common.Address{0xcb}
				if w.rand.Intn(2) == 0 {
					coinbase = w.addrs[0]
				}
				miner.SetPrioAddresses(w.addrs[1:3])

				build := func(workers int) *newPayloadResult {
					miner.config.ParallelWorkers = workers
					res := miner.generateWork(context.Background(), miner.parallelTestParams(coinbase), false)
					if res.err != nil {
						t.Fatalf("%d workers: %v", workers, res.err)
					}
					return res
				}
				want := build(0)
				if len(want.block.Transactions()) < 20 {
					t.Fatalf("only %d transactions in the block", len(want.block.Transactions()))
				}
				blobs := 0
				for _, tx := range want.block.Transactions() {
					blobs += len(tx.BlobHashes())
				}
				if len(w.blobTxs) > 0 && !fill && blobs == 0 {
					t.Fatal("no blob transactions in the block")
				}
				if len(w.redelegating) > 0 && !fill {
					// Every call of the accounts that delegate themselves is
					// in the block and succeeds, and in one of them a call
					// runs the counter by the delegation an earlier call made.
					calls := 0
					for i, tx := range want.block.Transactions() {
						if tx.To() == nil || !slices.Contains(w.redelegating, *tx.To()) {
							continue
						}
						if want.receipts[i].Status != types.ReceiptStatusSuccessful {
							t.Fatalf("transaction %d, a call of %x, failed", i, *tx.To())
						}
						calls++
					}
					if n := 4 * len(w.redelegating); calls != n {
						t.Fatalf("%d calls of the accounts that delegate themselves in the block, want %d", calls, n)
					}
					if !slices.ContainsFunc(w.redelegating, func(addr common.Address) bool {
						return want.stateDB.GetState(addr, common.Hash{}) != (common.Hash{})
					}) {
						t.Fatal("no call ran the counter by a delegation an earlier call made")
					}
				}
				for _, workers := range []int{2, 4, 8} {
					have := build(workers)
					if have.block.Hash() != want.block.Hash() {
						t.Errorf("%d workers: block %x, want %x\n%s", workers, have.block.Hash(), want.block.Hash(), blockDiff(have.block, want.block))
					}
					if !reflect.DeepEqual(have.sidecars, want.sidecars) {
						t.Errorf("%d workers: %d sidecars differ from the %d of the sequential fill", workers, len(have.sidecars), len(want.sidecars))
					}
				}
				// Count what the engine did on a fill alone.
				miner.config.ParallelWorkers = 4
				env, err := miner.prepareWork(context.Background(), miner.parallelTestParams(coinbase), false)
				if err != nil {
					t.Fatal(err)
				}
				defer env.discard()
				if err := miner.fillTransactions(context.Background(), nil, env); err != nil {
					t.Fatal(err)
				}
				if env.parallel == nil || env.parallel.engine == nil {
					t.Fatal("block not filled by the engine")
				}
				s := env.parallel.engine.Stats()
				total.Applied += s.Applied
				total.Stale += s.Stale
				total.Failed += s.Failed
				total.Skipped += s.Skipped
				t.Logf("%d transactions, %d blobs; %+v", len(want.block.Transactions()), blobs, s)
			})
		}
	}
	if total.Applied == 0 || total.Stale == 0 || total.Failed == 0 || total.Skipped == 0 {
		t.Errorf("workloads don't cover the committer: %+v", total)
	}
}

func blockDiff(have, want *types.Block) string {
	h, w := have.Header(), want.Header()
	s := fmt.Sprintf("transactions %d, want %d; gas %d, want %d\nroot %x, want %x\nreceipts %x, want %x",
		len(have.Transactions()), len(want.Transactions()), h.GasUsed, w.GasUsed, h.Root, w.Root, h.ReceiptHash, w.ReceiptHash)
	if h.BlockAccessListHash != nil && w.BlockAccessListHash != nil {
		s += fmt.Sprintf("\naccess list %x, want %x", *h.BlockAccessListHash, *w.BlockAccessListHash)
	}
	for i, tx := range want.Transactions() {
		if i >= len(have.Transactions()) || have.Transactions()[i].Hash() != tx.Hash() {
			s += fmt.Sprintf("\nfirst different transaction at %d", i)
			break
		}
	}
	return s
}
