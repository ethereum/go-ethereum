// Copyright 2017 The go-ethereum Authors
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
	"bytes"
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/davecgh/go-spew/spew"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/blobpool"
	"github.com/ethereum/go-ethereum/core/txpool/legacypool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/assert"
)

var dumper = spew.ConfigState{Indent: "    "}

type Account struct {
	key  *ecdsa.PrivateKey
	addr common.Address
}

func newAccounts(n int) (accounts []Account) {
	for i := 0; i < n; i++ {
		key, _ := crypto.GenerateKey()
		addr := crypto.PubkeyToAddress(key.PublicKey)
		accounts = append(accounts, Account{key: key, addr: addr})
	}
	slices.SortFunc(accounts, func(a, b Account) int { return a.addr.Cmp(b.addr) })
	return accounts
}

// newTestBlockChain creates a new test blockchain. OBS: After test is done, teardown must be
// invoked in order to release associated resources.
func newTestBlockChain(t *testing.T, n int, gspec *core.Genesis, generator func(i int, b *core.BlockGen)) *core.BlockChain {
	engine := ethash.NewFaker()
	// Generate blocks for testing
	_, blocks, _ := core.GenerateChainWithGenesis(gspec, engine, n, generator)

	// Import the canonical chain
	options := &core.BlockChainConfig{
		TrieCleanLimit: 256,
		TrieDirtyLimit: 256,
		TrieTimeLimit:  5 * time.Minute,
		SnapshotLimit:  0,
		Preimages:      true,
		ArchiveMode:    true, // Archive mode
	}
	chain, err := core.NewBlockChain(rawdb.NewMemoryDatabase(), gspec, engine, options)
	if err != nil {
		t.Fatalf("failed to create tester chain: %v", err)
	}
	if n, err := chain.InsertChain(blocks); err != nil {
		t.Fatalf("block %d: failed to insert into chain: %v", n, err)
	}
	return chain
}

func accountRangeTest(t *testing.T, trie *state.Trie, statedb *state.StateDB, start common.Hash, requestedNum int, expectedNum int) state.Dump {
	result := statedb.RawDump(&state.DumpConfig{
		SkipCode:          true,
		SkipStorage:       true,
		OnlyWithAddresses: false,
		Start:             start.Bytes(),
		Max:               uint64(requestedNum),
	})

	if len(result.Accounts) != expectedNum {
		t.Fatalf("expected %d results, got %d", expectedNum, len(result.Accounts))
	}
	for addr, acc := range result.Accounts {
		if strings.HasSuffix(addr, "pre") || acc.Address == nil {
			t.Fatalf("account without prestate (address) returned: %v", addr)
		}
		if !statedb.Exist(*acc.Address) {
			t.Fatalf("account not found in state %s", acc.Address.Hex())
		}
	}
	return result
}

func TestAccountRange(t *testing.T) {
	t.Parallel()

	var (
		mdb     = rawdb.NewMemoryDatabase()
		statedb = state.NewDatabase(triedb.NewDatabase(mdb, &triedb.Config{Preimages: true}), nil)
		sdb, _  = state.New(types.EmptyRootHash, statedb)
		addrs   = [AccountRangeMaxResults * 2]common.Address{}
		m       = map[common.Address]bool{}
	)

	for i := range addrs {
		hash := common.HexToHash(fmt.Sprintf("%x", i))
		addr := common.BytesToAddress(crypto.Keccak256Hash(hash.Bytes()).Bytes())
		addrs[i] = addr
		sdb.SetBalance(addrs[i], uint256.NewInt(1), tracing.BalanceChangeUnspecified)
		if _, ok := m[addr]; ok {
			t.Fatalf("bad")
		} else {
			m[addr] = true
		}
	}
	root, _ := sdb.Commit(params.Rules{IsEIP158: true}, 0)
	sdb, _ = state.New(root, statedb)

	trie, err := statedb.OpenTrie(root)
	if err != nil {
		t.Fatal(err)
	}
	accountRangeTest(t, &trie, sdb, common.Hash{}, AccountRangeMaxResults/2, AccountRangeMaxResults/2)
	// test pagination
	firstResult := accountRangeTest(t, &trie, sdb, common.Hash{}, AccountRangeMaxResults, AccountRangeMaxResults)
	secondResult := accountRangeTest(t, &trie, sdb, common.BytesToHash(firstResult.Next), AccountRangeMaxResults, AccountRangeMaxResults)

	hList := make([]common.Hash, 0)
	for addr1, acc := range firstResult.Accounts {
		// If address is non-available, then it makes no sense to compare
		// them as they might be two different accounts.
		if acc.Address == nil {
			continue
		}
		if _, duplicate := secondResult.Accounts[addr1]; duplicate {
			t.Fatalf("pagination test failed:  results should not overlap")
		}
		hList = append(hList, crypto.Keccak256Hash(acc.Address.Bytes()))
	}
	// Test to see if it's possible to recover from the middle of the previous
	// set and get an even split between the first and second sets.
	slices.SortFunc(hList, common.Hash.Cmp)
	middleH := hList[AccountRangeMaxResults/2]
	middleResult := accountRangeTest(t, &trie, sdb, middleH, AccountRangeMaxResults, AccountRangeMaxResults)
	missing, infirst, insecond := 0, 0, 0
	for h := range middleResult.Accounts {
		if _, ok := firstResult.Accounts[h]; ok {
			infirst++
		} else if _, ok := secondResult.Accounts[h]; ok {
			insecond++
		} else {
			missing++
		}
	}
	if missing != 0 {
		t.Fatalf("%d hashes in the 'middle' set were neither in the first not the second set", missing)
	}
	if infirst != AccountRangeMaxResults/2 {
		t.Fatalf("Imbalance in the number of first-test results: %d != %d", infirst, AccountRangeMaxResults/2)
	}
	if insecond != AccountRangeMaxResults/2 {
		t.Fatalf("Imbalance in the number of second-test results: %d != %d", insecond, AccountRangeMaxResults/2)
	}
}

func TestEmptyAccountRange(t *testing.T) {
	t.Parallel()

	var (
		statedb = state.NewDatabaseForTesting()
		st, _   = state.New(types.EmptyRootHash, statedb)
	)
	// Commit(although nothing to flush) and re-init the statedb
	st.Commit(params.Rules{IsEIP158: true}, 0)
	st, _ = state.New(types.EmptyRootHash, statedb)

	results := st.RawDump(&state.DumpConfig{
		SkipCode:          true,
		SkipStorage:       true,
		OnlyWithAddresses: true,
		Max:               uint64(AccountRangeMaxResults),
	})
	if bytes.Equal(results.Next, (common.Hash{}).Bytes()) {
		t.Fatalf("Empty results should not return a second page")
	}
	if len(results.Accounts) != 0 {
		t.Fatalf("Empty state should not return addresses: %v", results.Accounts)
	}
}

func TestStorageRangeAt(t *testing.T) {
	t.Parallel()

	// Create a state where account 0x010000... has a few storage entries.
	var (
		mdb    = rawdb.NewMemoryDatabase()
		tdb    = triedb.NewDatabase(mdb, &triedb.Config{Preimages: true})
		db     = state.NewDatabase(tdb, nil)
		sdb, _ = state.New(types.EmptyRootHash, db)
		addr   = common.Address{0x01}
		keys   = []common.Hash{ // hashes of Keys of storage
			common.HexToHash("340dd630ad21bf010b4e676dbfa9ba9a02175262d1fa356232cfde6cb5b47ef2"),
			common.HexToHash("426fcb404ab2d5d8e61a3d918108006bbb0a9be65e92235bb10eefbdb6dcd053"),
			common.HexToHash("48078cfed56339ea54962e72c37c7f588fc4f8e5bc173827ba75cb10a63a96a5"),
			common.HexToHash("5723d2c3a83af9b735e3b7f21531e5623d183a9095a56604ead41f3582fdfb75"),
		}
		storage = storageMap{
			keys[0]: {Key: &common.Hash{0x02}, Value: common.Hash{0x01}},
			keys[1]: {Key: &common.Hash{0x04}, Value: common.Hash{0x02}},
			keys[2]: {Key: &common.Hash{0x01}, Value: common.Hash{0x03}},
			keys[3]: {Key: &common.Hash{0x03}, Value: common.Hash{0x04}},
		}
	)
	for _, entry := range storage {
		sdb.SetState(addr, *entry.Key, entry.Value)
	}
	root, _ := sdb.Commit(params.Rules{}, 0)
	sdb, _ = state.New(root, db)

	// Check a few combinations of limit and start/end.
	tests := []struct {
		start []byte
		limit int
		want  StorageRangeResult
	}{
		{
			start: []byte{}, limit: 0,
			want: StorageRangeResult{storageMap{}, &keys[0]},
		},
		{
			start: []byte{}, limit: 100,
			want: StorageRangeResult{storage, nil},
		},
		{
			start: []byte{}, limit: 2,
			want: StorageRangeResult{storageMap{keys[0]: storage[keys[0]], keys[1]: storage[keys[1]]}, &keys[2]},
		},
		{
			start: []byte{0x00}, limit: 4,
			want: StorageRangeResult{storage, nil},
		},
		{
			start: []byte{0x40}, limit: 2,
			want: StorageRangeResult{storageMap{keys[1]: storage[keys[1]], keys[2]: storage[keys[2]]}, &keys[3]},
		},
	}
	for _, test := range tests {
		result, err := storageRangeAt(sdb, addr, test.start, test.limit)
		if err != nil {
			t.Error(err)
		}
		if !reflect.DeepEqual(result, test.want) {
			t.Fatalf("wrong result for range %#x.., limit %d:\ngot %s\nwant %s",
				test.start, test.limit, dumper.Sdump(result), dumper.Sdump(&test.want))
		}
	}
}

func TestStorageRangeAtTxIndex(t *testing.T) {
	t.Parallel()

	// Contract bytecode: SSTORE(calldataload(0), calldataload(32))
	// PUSH1 0x20, CALLDATALOAD, PUSH1 0x00, CALLDATALOAD, SSTORE, STOP
	storeCode := []byte{0x60, 0x20, 0x35, 0x60, 0x00, 0x35, 0x55, 0x00}
	// Self-destruct contract bytecode: PUSH1 0x00, SELFDESTRUCT
	destructCode := []byte{0x60, 0x00, 0xff}
	// Initcode that writes slot 0x01 = 0xaa and returns 1 byte runtime code (STOP):
	// PUSH1 0xaa, PUSH1 0x01, SSTORE, PUSH1 0x01, PUSH1 0x00, RETURN
	deployInitCode := []byte{0x60, 0xaa, 0x60, 0x01, 0x55, 0x60, 0x01, 0x60, 0x00, 0xf3}

	var (
		slot1   = common.HexToHash("0x01")
		slot2   = common.HexToHash("0x02")
		slot3   = common.HexToHash("0x03")
		slot4   = common.HexToHash("0x04")
		val1Old = common.HexToHash("0x11")
		val1New = common.HexToHash("0x12")
		val2Old = common.HexToHash("0x22")
		val3    = common.HexToHash("0x33")
		val4    = common.HexToHash("0x44")
		valA    = common.HexToHash("0xaa")

		storeAddr    = common.HexToAddress("0x0000000000000000000000000000000000001001")
		destructAddr = common.HexToAddress("0x0000000000000000000000000000000000001002")
	)

	makeCalldata := func(slot, val common.Hash) []byte {
		data := make([]byte, 64)
		copy(data[:32], slot.Bytes())
		copy(data[32:], val.Bytes())
		return data
	}

	for _, scheme := range []string{rawdb.HashScheme, rawdb.PathScheme} {
		t.Run(scheme, func(t *testing.T) {
			t.Parallel()

			sender := newAccounts(1)[0]
			// Use Homestead-era chain config so SELFDESTRUCT clears storage across transactions.
			cfg := new(params.ChainConfig)
			*cfg = *params.TestChainConfig
			cfg.CancunTime = nil
			cfg.PragueTime = nil
			cfg.OsakaTime = nil
			cfg.BPO1Time = nil
			cfg.BPO2Time = nil
			cfg.BPO3Time = nil
			cfg.BPO4Time = nil
			cfg.BPO5Time = nil
			cfg.AmsterdamTime = nil

			genesis := &core.Genesis{
				Config: cfg,
				Alloc: types.GenesisAlloc{
					sender.addr: {Balance: new(big.Int).Mul(big.NewInt(10), big.NewInt(params.Ether))},
					storeAddr: {
						Code: storeCode,
						Storage: map[common.Hash]common.Hash{
							slot1: val1Old,
							slot2: val2Old,
							slot3: val3,
						},
					},
					destructAddr: {
						Code: destructCode,
						Storage: map[common.Hash]common.Hash{
							slot1: val1Old,
						},
					},
				},
			}

			signer := types.LatestSigner(cfg)
			deployedAddr := crypto.CreateAddress(sender.addr, 3)

			engine := ethash.NewFaker()
			_, blocks, _ := core.GenerateChainWithGenesis(genesis, engine, 1, func(_ int, b *core.BlockGen) {
				addCall := func(nonce uint64, to *common.Address, data []byte) {
					tx, err := types.SignTx(types.NewTx(&types.LegacyTx{
						Nonce:    nonce,
						To:       to,
						Value:    common.Big0,
						Gas:      200_000,
						GasPrice: b.BaseFee(),
						Data:     data,
					}), signer, sender.key)
					if err != nil {
						t.Fatalf("failed to sign tx %d: %v", nonce, err)
					}
					b.AddTx(tx)
				}
				// tx 0: overwrite slot1 = val1New
				addCall(0, &storeAddr, makeCalldata(slot1, val1New))
				// tx 1: delete slot2 = 0
				addCall(1, &storeAddr, makeCalldata(slot2, common.Hash{}))
				// tx 2: insert slot4 = val4
				addCall(2, &storeAddr, makeCalldata(slot4, val4))
				// tx 3: deploy new contract whose initcode sets slot1 = valA
				addCall(3, nil, deployInitCode)
				// tx 4: self-destruct destructAddr
				addCall(4, &destructAddr, nil)
				// tx 5: no-op transfer so txIndex=5 observes state after tx 3 and tx 4
				addCall(5, &sender.addr, nil)
			})

			opts := &core.BlockChainConfig{
				TrieCleanLimit: 256,
				TrieDirtyLimit: 256,
				TrieTimeLimit:  5 * time.Minute,
				SnapshotLimit:  0,
				Preimages:      true,
				ArchiveMode:    true,
				StateScheme:    scheme,
			}
			chain, err := core.NewBlockChain(rawdb.NewMemoryDatabase(), genesis, engine, opts)
			if err != nil {
				t.Fatalf("failed to create chain (%s): %v", scheme, err)
			}
			defer chain.Stop()
			if n, err := chain.InsertChain(blocks); err != nil {
				t.Fatalf("block %d insert failed (%s): %v", n, scheme, err)
			}

			eth := &Ethereum{blockchain: chain}
			eth.APIBackend = &EthAPIBackend{eth: eth}
			api := NewDebugAPI(eth)

			block := blocks[0]
			blockRef := rpc.BlockNumberOrHashWithHash(block.Hash(), false)
			ctx := context.Background()

			checkSlots := func(txIdx int, addr common.Address, want map[common.Hash]common.Hash) {
				t.Helper()
				res, err := api.StorageRangeAt(ctx, blockRef, txIdx, addr, nil, 1024)
				if err != nil {
					t.Fatalf("StorageRangeAt(tx=%d, addr=%s) error: %v", txIdx, addr.Hex(), err)
				}
				if res.NextKey != nil {
					t.Fatalf("StorageRangeAt(tx=%d, addr=%s) unexpected NextKey: %s", txIdx, addr.Hex(), res.NextKey.Hex())
				}
				if len(res.Storage) != len(want) {
					t.Fatalf("StorageRangeAt(tx=%d, addr=%s) got %d entries (%v), want %d (%v)", txIdx, addr.Hex(), len(res.Storage), res.Storage, len(want), want)
				}
				for rawKey, wantVal := range want {
					keyHash := crypto.Keccak256Hash(rawKey.Bytes())
					entry, ok := res.Storage[keyHash]
					if !ok {
						t.Fatalf("StorageRangeAt(tx=%d, addr=%s) missing slot %s (hash %s)", txIdx, addr.Hex(), rawKey.Hex(), keyHash.Hex())
					}
					if entry.Value != wantVal {
						t.Fatalf("StorageRangeAt(tx=%d, addr=%s) slot %s = %s, want %s", txIdx, addr.Hex(), rawKey.Hex(), entry.Value.Hex(), wantVal.Hex())
					}
					if entry.Key == nil || *entry.Key != rawKey {
						t.Fatalf("StorageRangeAt(tx=%d, addr=%s) slot %s preimage = %v, want %s", txIdx, addr.Hex(), rawKey.Hex(), entry.Key, rawKey.Hex())
					}
				}
			}

			// txIndex 0: pre-block storage
			checkSlots(0, storeAddr, map[common.Hash]common.Hash{slot1: val1Old, slot2: val2Old, slot3: val3})
			// txIndex 1: after tx 0 overwrote slot1
			checkSlots(1, storeAddr, map[common.Hash]common.Hash{slot1: val1New, slot2: val2Old, slot3: val3})
			// txIndex 2: after tx 1 deleted slot2
			checkSlots(2, storeAddr, map[common.Hash]common.Hash{slot1: val1New, slot3: val3})
			// txIndex 3: after tx 2 inserted slot4
			checkSlots(3, storeAddr, map[common.Hash]common.Hash{slot1: val1New, slot3: val3, slot4: val4})
			// txIndex 4: newly deployed contract (from tx 3) has slot1 = valA even though parent storageRoot was empty
			checkSlots(4, deployedAddr, map[common.Hash]common.Hash{slot1: valA})
			// txIndex 5: self-destructed contract (from tx 4) has empty storage
			checkSlots(5, destructAddr, map[common.Hash]common.Hash{})
			// Missing account returns empty storage with nil NextKey
			checkSlots(3, common.HexToAddress("0xdead"), map[common.Hash]common.Hash{})
			// maxResult == 0 returns empty Storage map and non-nil NextKey pointing to first slot
			zeroRes, err := api.StorageRangeAt(ctx, blockRef, 3, storeAddr, nil, 0)
			if err != nil {
				t.Fatalf("StorageRangeAt(maxResult=0) failed: %v", err)
			}
			if len(zeroRes.Storage) != 0 || zeroRes.NextKey == nil {
				t.Fatalf("StorageRangeAt(maxResult=0) got storage=%v nextKey=%v, want empty storage and non-nil nextKey", zeroRes.Storage, zeroRes.NextKey)
			}

			// Verify pagination across mixed persisted + in-memory mutated slots at txIndex=3.
			collected := make(storageMap)
			var start hexutil.Bytes
			for pages := 0; pages < 10; pages++ {
				res, err := api.StorageRangeAt(ctx, blockRef, 3, storeAddr, start, 1)
				if err != nil {
					t.Fatalf("paginated StorageRangeAt page %d failed: %v", pages, err)
				}
				for k, v := range res.Storage {
					collected[k] = v
				}
				if res.NextKey == nil {
					break
				}
				start = res.NextKey.Bytes()
			}
			if len(collected) != 3 {
				t.Fatalf("paginated StorageRangeAt collected %d slots, want 3", len(collected))
			}
			for rawKey, wantVal := range map[common.Hash]common.Hash{slot1: val1New, slot3: val3, slot4: val4} {
				if got := collected[crypto.Keccak256Hash(rawKey.Bytes())].Value; got != wantVal {
					t.Fatalf("paginated slot %s = %s, want %s", rawKey.Hex(), got.Hex(), wantVal.Hex())
				}
			}
		})
	}
}

func TestGetModifiedAccounts(t *testing.T) {
	t.Parallel()

	// Initialize test accounts
	accounts := newAccounts(4)
	genesis := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc: types.GenesisAlloc{
			accounts[0].addr: {Balance: big.NewInt(params.Ether)},
			accounts[1].addr: {Balance: big.NewInt(params.Ether)},
			accounts[2].addr: {Balance: big.NewInt(params.Ether)},
			accounts[3].addr: {Balance: big.NewInt(params.Ether)},
		},
	}
	genBlocks := 1
	signer := types.HomesteadSigner{}
	blockChain := newTestBlockChain(t, genBlocks, genesis, func(_ int, b *core.BlockGen) {
		// Transfer from account[0] to account[1]
		//    value: 1000 wei
		//    fee:   0 wei
		for _, account := range accounts[:3] {
			tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{
				Nonce:    0,
				To:       &accounts[3].addr,
				Value:    big.NewInt(1000),
				Gas:      params.TxGas,
				GasPrice: b.BaseFee(),
				Data:     nil}),
				signer, account.key)
			b.AddTx(tx)
		}
	})
	defer blockChain.Stop()

	// Create a debug API instance.
	api := NewDebugAPI(&Ethereum{blockchain: blockChain})

	// Test GetModifiedAccountsByNumber
	t.Run("GetModifiedAccountsByNumber", func(t *testing.T) {
		addrs, err := api.GetModifiedAccountsByNumber(uint64(genBlocks), nil)
		assert.NoError(t, err)
		assert.Len(t, addrs, len(accounts)+1) // +1 for the coinbase
		for _, account := range accounts {
			if !slices.Contains(addrs, account.addr) {
				t.Fatalf("account %s not found in modified accounts", account.addr.Hex())
			}
		}
	})

	// Test GetModifiedAccountsByHash
	t.Run("GetModifiedAccountsByHash", func(t *testing.T) {
		header := blockChain.GetHeaderByNumber(uint64(genBlocks))
		addrs, err := api.GetModifiedAccountsByHash(header.Hash(), nil)
		assert.NoError(t, err)
		assert.Len(t, addrs, len(accounts)+1) // +1 for the coinbase
		for _, account := range accounts {
			if !slices.Contains(addrs, account.addr) {
				t.Fatalf("account %s not found in modified accounts", account.addr.Hex())
			}
		}
	})
}

// TestExecutionWitnessMissingBlock ensures that debug_executionWitness returns
// an error, rather than panicking, when the requested block does not exist.
// BlockByNumberOrHash returns a nil block without an error for an unknown hash,
// which previously caused a nil pointer dereference.
func TestExecutionWitnessMissingBlock(t *testing.T) {
	t.Parallel()

	accounts := newAccounts(1)
	genesis := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc: types.GenesisAlloc{
			accounts[0].addr: {Balance: big.NewInt(params.Ether)},
		},
	}
	blockChain := newTestBlockChain(t, 1, genesis, func(_ int, _ *core.BlockGen) {})
	defer blockChain.Stop()

	eth := &Ethereum{blockchain: blockChain}
	eth.APIBackend = &EthAPIBackend{eth: eth}
	api := NewDebugAPI(eth)

	// A hash that does not correspond to any known block. This makes
	// BlockByNumberOrHash return (nil, nil).
	missing := rpc.BlockNumberOrHashWithHash(common.HexToHash("0xdeadbeef"), false)
	_, err := api.ExecutionWitness(missing)
	assert.Error(t, err, "expected an error for a missing block, got nil")
}

func TestDebugAPI_ClearTxpool(t *testing.T) {
	// Create test key and genesis
	testKey, _ := crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	testAddress := crypto.PubkeyToAddress(testKey.PublicKey)
	testFunds := big.NewInt(1000_000_000_000_000)
	testGspec := &core.Genesis{
		Config: params.MergedTestChainConfig,
		Alloc: types.GenesisAlloc{
			testAddress: {Balance: testFunds},
		},
		Difficulty: common.Big0,
		BaseFee:    big.NewInt(params.InitialBaseFee),
	}
	testSigner := types.LatestSignerForChainID(testGspec.Config.ChainID)

	// Initialize backend
	db := rawdb.NewMemoryDatabase()
	engine := beacon.New(ethash.NewFaker())
	chain, _ := core.NewBlockChain(db, testGspec, engine, nil)

	txconfig := legacypool.DefaultConfig
	txconfig.Journal = "" // Don't litter the disk with test journals

	blobPool := blobpool.New(blobpool.Config{Datadir: ""}, chain, nil)
	legacyPool := legacypool.New(txconfig, chain)
	pool, _ := txpool.New(txconfig.PriceLimit, chain, []txpool.SubPool{legacyPool, blobPool})

	eth := &Ethereum{
		blockchain: chain,
		txPool:     pool,
	}

	// Create debug API
	api := NewDebugAPI(eth)

	// Create and add a test transaction
	tx := types.NewTransaction(0, common.Address{1}, big.NewInt(1000), params.TxGas, big.NewInt(params.InitialBaseFee), nil)
	signedTx, err := types.SignTx(tx, testSigner, testKey)
	if err != nil {
		t.Fatalf("Failed to sign transaction: %v", err)
	}

	// Add transaction to pool
	errs := pool.Add([]*types.Transaction{signedTx}, true)
	if errs[0] != nil {
		t.Logf("Note: Transaction addition returned: %v (this may be expected)", errs[0])
	}

	// Verify we tried to add a transaction
	t.Logf("Transaction added to pool from: %s", testAddress.Hex())

	// Clear the transaction pool
	err = api.ClearTxpool()
	if err != nil {
		t.Fatalf("ClearTxpool failed: %v", err)
	}

	// Verify the pool is empty after clear
	pool.Sync()
	pending, _ := pool.Pending(txpool.PendingFilter{})
	if len(pending) > 0 {
		t.Errorf("Expected empty pool after clear, but found %d accounts with pending transactions", len(pending))
	}

	t.Log("Successfully cleared transaction pool")
}
