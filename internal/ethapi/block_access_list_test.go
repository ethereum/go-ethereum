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

package ethapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/history"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
)

// TestGetBlockAccessList exercises eth_getBlockAccessList against a chain
// with the Amsterdam fork active, asserting that the stored block access list
// is returned for number, tag and hash lookups, and that the JSON encoding
// matches the core/types/bal package output.
func TestGetBlockAccessList(t *testing.T) {
	t.Parallel()
	accounts := newAccounts(2)

	cfg := *params.MergedTestChainConfig
	cfg.AmsterdamTime = uint64Ptr(0) // activate the block access list fork

	genBlocks := 3
	api := NewBlockChainAPI(newTestBackend(t, genBlocks, &core.Genesis{
		Config: &cfg,
		Alloc:  types.GenesisAlloc{accounts[0].addr: {Balance: big.NewInt(params.Ether)}},
	}, beacon.New(ethash.NewFaker()), func(i int, b *core.BlockGen) {
		tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    uint64(i),
			To:       &accounts[1].addr,
			Value:    big.NewInt(1000),
			Gas:      params.TxGas,
			GasPrice: b.BaseFee(),
		}), types.HomesteadSigner{}, accounts[0].key)
		b.AddTx(tx)
		b.SetPoS()
	}))

	latest := rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber)

	// Resolve the latest block once for the by-hash lookup below.
	block, err := api.b.BlockByNumberOrHash(context.Background(), latest)
	if err != nil {
		t.Fatalf("failed to resolve latest block: %v", err)
	}

	var testSuite = []struct {
		name string
		ref  rpc.BlockNumberOrHash
	}{
		{"by-number", latest},
		{"by-hash", rpc.BlockNumberOrHashWithHash(block.Hash(), false)},
	}
	for _, tc := range testSuite {
		t.Run(tc.name, func(t *testing.T) {
			al, err := api.GetBlockAccessList(context.Background(), tc.ref)
			if err != nil {
				t.Fatalf("GetBlockAccessList error: %v", err)
			}
			if al == nil {
				t.Fatal("expected a non-nil access list")
			}
			if len(*al) == 0 {
				t.Fatal("expected a non-empty access list for a block with transactions")
			}
			// The list is sorted lexicographically by address; the coinbase
			// (recorded even when untouched) and both transfer accounts must
			// be present.
			var found [3]bool
			want := []common.Address{{}, accounts[0].addr, accounts[1].addr}
			for i, entry := range *al {
				if i > 0 && bytes.Compare((*al)[i-1].Address[:], entry.Address[:]) >= 0 {
					t.Fatalf("access list not sorted at index %d: %s >= %s", i, (*al)[i-1].Address, entry.Address)
				}
				for j, addr := range want {
					if entry.Address == addr {
						found[j] = true
					}
				}
			}
			for j, addr := range want {
				if !found[j] {
					t.Fatalf("access list missing expected account %s", addr)
				}
			}
		})
	}

	// The JSON encoding must match the core/types/bal package output: all
	// change lists are arrays (never null) and the inner objects carry the
	// bal package's field names.
	al, err := api.GetBlockAccessList(context.Background(), latest)
	if err != nil {
		t.Fatalf("GetBlockAccessList error: %v", err)
	}
	blob, err := json.Marshal(al)
	if err != nil {
		t.Fatalf("json.Marshal error: %v", err)
	}
	if bytes.Contains(blob, []byte("null")) {
		t.Fatalf("marshaled access list contains null: %s", blob)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(blob, &decoded); err != nil {
		t.Fatalf("json.Unmarshal error: %v", err)
	}
	for _, entry := range decoded {
		for _, want := range []string{"address", "balanceChanges", "nonceChanges", "codeChanges", "storageChanges", "storageReads"} {
			if _, ok := entry[want]; !ok {
				t.Fatalf("access list entry missing field %q: %s", want, blob)
			}
		}
		assertChangeKeys(t, entry["storageChanges"], false, "slot", "slotChanges")
		if slots, ok := entry["storageChanges"].([]any); ok {
			for _, slot := range slots {
				assertChangeKeys(t, slot.(map[string]any)["slotChanges"], false, "blockAccessIndex", "postValue")
			}
		}
		assertChangeKeys(t, entry["codeChanges"], false, "blockAccessIndex", "newCode")
	}
	// The sender has balance and nonce changes in every block; pin their
	// exact key sets.
	sender := findEntry(t, decoded, accounts[0].addr)
	assertChangeKeys(t, sender["balanceChanges"], true, "blockAccessIndex", "postBalance")
	assertChangeKeys(t, sender["nonceChanges"], true, "blockAccessIndex", "postNonce")

	// The pending tag serves null: the pending block's access list is not
	// durable.
	if al, err := api.GetBlockAccessList(context.Background(), rpc.BlockNumberOrHashWithNumber(rpc.PendingBlockNumber)); al != nil || err != nil {
		t.Fatalf("expected null for pending block, got list=%v err=%v", al, err)
	}

	// Unknown blocks must yield null, not an error -- by number and by hash.
	if al, err := api.GetBlockAccessList(context.Background(), rpc.BlockNumberOrHashWithNumber(rpc.BlockNumber(genBlocks+100))); al != nil || err != nil {
		t.Fatalf("expected null for unknown block, got list=%v err=%v", al, err)
	}
	if al, err := api.GetBlockAccessList(context.Background(), rpc.BlockNumberOrHashWithHash(common.Hash{0xaa}, false)); al != nil || err != nil {
		t.Fatalf("expected null for unknown hash, got list=%v err=%v", al, err)
	}

	// Header lookup failures pass through, except the unknown-hash case which
	// the RPC spec requires to be null.
	errAPI := NewBlockChainAPI(errHeaderBackend{api.b})
	if al, err := errAPI.GetBlockAccessList(context.Background(), rpc.BlockNumberOrHashWithHash(block.Hash(), false)); al != nil || err != nil {
		t.Fatalf("expected null for unknown hash, got list=%v err=%v", al, err)
	}
	if _, err := errAPI.GetBlockAccessList(context.Background(), rpc.BlockNumberOrHashWithHash(block.Hash(), true)); err == nil {
		t.Fatal("expected requireCanonical to propagate the header error")
	}
	if _, err := errAPI.GetBlockAccessList(context.Background(), rpc.BlockNumberOrHashWithNumber(rpc.BlockNumber(1))); err == nil {
		t.Fatal("expected number-path error to propagate")
	}

	// A pruned access list must return 4444.
	rawdb.DeleteAccessList(api.b.ChainDb(), block.Hash(), block.NumberU64())
	if _, err := api.GetBlockAccessList(context.Background(), latest); !errors.As(err, new(*history.PrunedHistoryError)) {
		t.Fatalf("expected pruned history error, got %v", err)
	}
}

// TestGetBlockAccessListPreFork checks that blocks before Amsterdam return
// -32001.
func TestGetBlockAccessListPreFork(t *testing.T) {
	t.Parallel()

	api := NewBlockChainAPI(newTestBackend(t, 1, &core.Genesis{
		Config: params.MergedTestChainConfig,
	}, beacon.New(ethash.NewFaker()), func(i int, b *core.BlockGen) {
		b.SetPoS()
	}))
	_, err := api.GetBlockAccessList(context.Background(), rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber))
	var rpcErr rpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.ErrorCode() != ErrCodeResourceNotFound {
		t.Fatalf("expected error %d, got %v", ErrCodeResourceNotFound, err)
	}
}

// TestGetRawBlockAccessList exercises debug_getRawBlockAccessList against a
// chain with the Amsterdam fork active, asserting that the stored RLP matches
// the header's block access list hash for number and hash lookups, and that
// unknown, pending and pruned blocks return the specified errors.
func TestGetRawBlockAccessList(t *testing.T) {
	t.Parallel()
	accounts := newAccounts(2)

	cfg := *params.MergedTestChainConfig
	cfg.AmsterdamTime = uint64Ptr(0) // activate the block access list fork

	genBlocks := 3
	backend := newTestBackend(t, genBlocks, &core.Genesis{
		Config: &cfg,
		Alloc:  types.GenesisAlloc{accounts[0].addr: {Balance: big.NewInt(params.Ether)}},
	}, beacon.New(ethash.NewFaker()), func(i int, b *core.BlockGen) {
		tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    uint64(i),
			To:       &accounts[1].addr,
			Value:    big.NewInt(1000),
			Gas:      params.TxGas,
			GasPrice: b.BaseFee(),
		}), types.HomesteadSigner{}, accounts[0].key)
		b.AddTx(tx)
		b.SetPoS()
	})
	api := NewDebugAPI(backend)

	latest := rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber)
	block, err := backend.BlockByNumberOrHash(context.Background(), latest)
	if err != nil {
		t.Fatalf("failed to resolve latest block: %v", err)
	}
	if block.BlockAccessListHash() == nil {
		t.Fatal("latest block has no access list hash")
	}

	var testSuite = []struct {
		name string
		ref  rpc.BlockNumberOrHash
	}{
		{"by-number", latest},
		{"by-hash", rpc.BlockNumberOrHashWithHash(block.Hash(), false)},
	}
	for _, tc := range testSuite {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := api.GetRawBlockAccessList(context.Background(), tc.ref)
			if err != nil {
				t.Fatalf("GetRawBlockAccessList error: %v", err)
			}
			if len(raw) == 0 {
				t.Fatal("expected non-empty access list RLP")
			}
			if got := crypto.Keccak256Hash(raw); got != *block.BlockAccessListHash() {
				t.Fatalf("access list hash mismatch: got %s, want %s", got, *block.BlockAccessListHash())
			}
			var accessList bal.BlockAccessList
			if err := rlp.DecodeBytes(raw, &accessList); err != nil {
				t.Fatalf("failed to decode access list RLP: %v", err)
			}
			if len(accessList) == 0 {
				t.Fatal("expected a non-empty access list for a block with transactions")
			}
		})
	}

	assertNotFound := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("expected a resource-not-found error, got nil")
		}
		var rpcErr rpc.Error
		if !errors.As(err, &rpcErr) || rpcErr.ErrorCode() != ErrCodeResourceNotFound {
			t.Fatalf("expected error %d, got %v", ErrCodeResourceNotFound, err)
		}
	}

	// The pending block and unknown blocks must return -32001.
	_, err = api.GetRawBlockAccessList(context.Background(), rpc.BlockNumberOrHashWithNumber(rpc.PendingBlockNumber))
	assertNotFound(t, err)
	_, err = api.GetRawBlockAccessList(context.Background(), rpc.BlockNumberOrHashWithNumber(rpc.BlockNumber(genBlocks+100)))
	assertNotFound(t, err)
	_, err = api.GetRawBlockAccessList(context.Background(), rpc.BlockNumberOrHashWithHash(common.Hash{0xaa}, false))
	assertNotFound(t, err)

	// Header lookup failures pass through, except the unknown-hash case which
	// the RPC spec requires to be -32001.
	errAPI := NewDebugAPI(errHeaderBackend{backend})
	_, err = errAPI.GetRawBlockAccessList(context.Background(), rpc.BlockNumberOrHashWithHash(block.Hash(), false))
	assertNotFound(t, err)
	if _, err := errAPI.GetRawBlockAccessList(context.Background(), rpc.BlockNumberOrHashWithHash(block.Hash(), true)); err == nil {
		t.Fatal("expected requireCanonical to propagate the header error")
	}
	if _, err := errAPI.GetRawBlockAccessList(context.Background(), rpc.BlockNumberOrHashWithNumber(rpc.BlockNumber(1))); err == nil {
		t.Fatal("expected number-path error to propagate")
	}

	// A pruned access list must return 4444.
	rawdb.DeleteAccessList(api.b.ChainDb(), block.Hash(), block.NumberU64())
	if _, err := api.GetRawBlockAccessList(context.Background(), latest); !errors.As(err, new(*history.PrunedHistoryError)) {
		t.Fatalf("expected pruned history error, got %v", err)
	}
}

// TestGetRawBlockAccessListStorage checks that the raw getter answers for
// every block in the chain, agrees with eth_getBlockAccessList, and keeps
// working after the block bodies and receipts are pruned.
func TestGetRawBlockAccessListStorage(t *testing.T) {
	t.Parallel()
	accounts := newAccounts(2)
	cfg := *params.MergedTestChainConfig
	cfg.AmsterdamTime = uint64Ptr(0)

	genBlocks := 3
	backend := newTestBackend(t, genBlocks, &core.Genesis{
		Config: &cfg,
		Alloc:  types.GenesisAlloc{accounts[0].addr: {Balance: big.NewInt(params.Ether)}},
	}, beacon.New(ethash.NewFaker()), func(i int, b *core.BlockGen) {
		tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    uint64(i),
			To:       &accounts[1].addr,
			Value:    big.NewInt(1000),
			Gas:      params.TxGas,
			GasPrice: b.BaseFee(),
		}), types.HomesteadSigner{}, accounts[0].key)
		b.AddTx(tx)
		b.SetPoS()
	})
	var (
		ctx   = context.Background()
		debug = NewDebugAPI(backend)
		chain = NewBlockChainAPI(backend)
	)

	// Every block must answer, and the raw bytes must be the encoding of the
	// decoded access list.
	for i := 1; i <= genBlocks; i++ {
		ref := rpc.BlockNumberOrHashWithNumber(rpc.BlockNumber(i))
		raw, err := debug.GetRawBlockAccessList(ctx, ref)
		if err != nil {
			t.Fatalf("block %d: GetRawBlockAccessList error: %v", i, err)
		}
		al, err := chain.GetBlockAccessList(ctx, ref)
		if err != nil {
			t.Fatalf("block %d: GetBlockAccessList error: %v", i, err)
		}
		want, err := rlp.EncodeToBytes(al)
		if err != nil {
			t.Fatalf("block %d: failed to encode access list: %v", i, err)
		}
		if !bytes.Equal(raw, want) {
			t.Fatalf("block %d: raw access list mismatch: got %x, want %x", i, raw, want)
		}
	}

	// The access list must stay retrievable after the body and receipts are
	// pruned.
	block, err := backend.BlockByNumberOrHash(ctx, rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber))
	if err != nil {
		t.Fatalf("failed to resolve latest block: %v", err)
	}
	rawdb.DeleteBody(backend.ChainDb(), block.Hash(), block.NumberU64())
	rawdb.DeleteReceipts(backend.ChainDb(), block.Hash(), block.NumberU64())
	raw, err := debug.GetRawBlockAccessList(ctx, rpc.BlockNumberOrHashWithHash(block.Hash(), false))
	if err != nil {
		t.Fatalf("GetRawBlockAccessList after body/receipt pruning: %v", err)
	}
	if got := crypto.Keccak256Hash(raw); got != *block.BlockAccessListHash() {
		t.Fatalf("access list hash mismatch after pruning: got %s, want %s", got, *block.BlockAccessListHash())
	}
}

// TestGetRawBlockAccessListEmpty checks that an empty access list is returned
// as the empty RLP list rather than being mistaken for missing data.
func TestGetRawBlockAccessListEmpty(t *testing.T) {
	t.Parallel()
	cfg := *params.MergedTestChainConfig
	cfg.AmsterdamTime = uint64Ptr(0)

	backend := newTestBackend(t, 1, &core.Genesis{
		Config: &cfg,
	}, beacon.New(ethash.NewFaker()), func(i int, b *core.BlockGen) {
		b.SetPoS()
	})
	var (
		ctx   = context.Background()
		debug = NewDebugAPI(backend)
		chain = NewBlockChainAPI(backend)
		ref   = rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber)
	)
	block, err := backend.BlockByNumberOrHash(ctx, ref)
	if err != nil {
		t.Fatalf("failed to resolve latest block: %v", err)
	}
	empty, err := rlp.EncodeToBytes(bal.BlockAccessList{})
	if err != nil {
		t.Fatalf("failed to encode empty access list: %v", err)
	}
	rawdb.WriteAccessListRLP(backend.ChainDb(), block.Hash(), block.NumberU64(), empty)

	raw, err := debug.GetRawBlockAccessList(ctx, ref)
	if err != nil {
		t.Fatalf("GetRawBlockAccessList error: %v", err)
	}
	if !bytes.Equal(raw, empty) {
		t.Fatalf("empty access list RLP mismatch: got %x, want %x", raw, empty)
	}
	al, err := chain.GetBlockAccessList(ctx, ref)
	if err != nil {
		t.Fatalf("GetBlockAccessList error: %v", err)
	}
	if al == nil || len(*al) != 0 {
		t.Fatalf("expected empty decoded access list, got %v", al)
	}
}

// TestGetRawBlockAccessListRPC checks that debug_getRawBlockAccessList is
// exposed over JSON-RPC, accepts tags, numbers and block hash objects, and
// returns the error codes required by the specification.
func TestGetRawBlockAccessListRPC(t *testing.T) {
	t.Parallel()
	accounts := newAccounts(2)
	cfg := *params.MergedTestChainConfig
	cfg.AmsterdamTime = uint64Ptr(0)

	backend := newTestBackend(t, 2, &core.Genesis{
		Config: &cfg,
		Alloc:  types.GenesisAlloc{accounts[0].addr: {Balance: big.NewInt(params.Ether)}},
	}, beacon.New(ethash.NewFaker()), func(i int, b *core.BlockGen) {
		tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    uint64(i),
			To:       &accounts[1].addr,
			Value:    big.NewInt(1000),
			Gas:      params.TxGas,
			GasPrice: b.BaseFee(),
		}), types.HomesteadSigner{}, accounts[0].key)
		b.AddTx(tx)
		b.SetPoS()
	})
	var (
		ctx = context.Background()
		srv = rpc.NewServer()
	)
	if err := srv.RegisterName("debug", NewDebugAPI(backend)); err != nil {
		t.Fatal(err)
	}
	client := rpc.DialInProc(srv)
	defer client.Close()

	block, err := backend.BlockByNumberOrHash(ctx, rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber))
	if err != nil {
		t.Fatalf("failed to resolve latest block: %v", err)
	}

	// Tags, numbers and hash objects must all resolve to the same bytes.
	refs := []any{
		"latest",
		hexutil.Uint64(block.NumberU64()),
		map[string]any{"blockHash": block.Hash()},
	}
	for _, ref := range refs {
		var raw hexutil.Bytes
		if err := client.CallContext(ctx, &raw, "debug_getRawBlockAccessList", ref); err != nil {
			t.Fatalf("debug_getRawBlockAccessList(%v) error: %v", ref, err)
		}
		if got := crypto.Keccak256Hash(raw); got != *block.BlockAccessListHash() {
			t.Fatalf("debug_getRawBlockAccessList(%v): hash mismatch: got %s, want %s", ref, got, *block.BlockAccessListHash())
		}
	}

	codeOf := func(err error) int {
		var rpcErr rpc.Error
		if errors.As(err, &rpcErr) {
			return rpcErr.ErrorCode()
		}
		return 0
	}
	var raw hexutil.Bytes
	if err := client.CallContext(ctx, &raw, "debug_getRawBlockAccessList", "pending"); codeOf(err) != ErrCodeResourceNotFound {
		t.Fatalf("pending block: expected error %d, got %v", ErrCodeResourceNotFound, err)
	}
	if err := client.CallContext(ctx, &raw, "debug_getRawBlockAccessList", map[string]any{"blockHash": common.Hash{0xaa}}); codeOf(err) != ErrCodeResourceNotFound {
		t.Fatalf("unknown hash: expected error %d, got %v", ErrCodeResourceNotFound, err)
	}
	rawdb.DeleteAccessList(backend.ChainDb(), block.Hash(), block.NumberU64())
	if err := client.CallContext(ctx, &raw, "debug_getRawBlockAccessList", "latest"); codeOf(err) != 4444 {
		t.Fatalf("pruned access list: expected error 4444, got %v", err)
	}
}

// TestGetRawBlockAccessListPreFork checks that blocks before Amsterdam return
// -32001.
func TestGetRawBlockAccessListPreFork(t *testing.T) {
	t.Parallel()

	backend := newTestBackend(t, 1, &core.Genesis{
		Config: params.MergedTestChainConfig,
	}, beacon.New(ethash.NewFaker()), func(i int, b *core.BlockGen) {
		b.SetPoS()
	})
	_, err := NewDebugAPI(backend).GetRawBlockAccessList(context.Background(), rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber))
	var rpcErr rpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.ErrorCode() != ErrCodeResourceNotFound {
		t.Fatalf("expected error %d, got %v", ErrCodeResourceNotFound, err)
	}
}

// assertChangeKeys verifies the exact key set of the first element of a
// marshaled change array, catching both renames and added fields. With
// nonEmpty it fails on empty arrays instead of skipping them.
func assertChangeKeys(t *testing.T, v any, nonEmpty bool, keys ...string) {
	t.Helper()
	arr, ok := v.([]any)
	if !ok || len(arr) == 0 {
		if nonEmpty {
			t.Fatalf("expected non-empty change array, got %v", v)
		}
		return
	}
	entry, ok := arr[0].(map[string]any)
	if !ok {
		t.Fatalf("expected object entries, got %v", arr[0])
	}
	if len(entry) != len(keys) {
		t.Fatalf("entry has keys %v, want exactly %v", entry, keys)
	}
	for _, key := range keys {
		if _, ok := entry[key]; !ok {
			t.Fatalf("entry missing key %q", key)
		}
	}
}

// findEntry returns the access list entry of the given account.
func findEntry(t *testing.T, decoded []map[string]any, addr common.Address) map[string]any {
	t.Helper()
	for _, entry := range decoded {
		if common.HexToAddress(entry["address"].(string)) == addr {
			return entry
		}
	}
	t.Fatalf("no access list entry for %s", addr)
	return nil
}

// errHeaderBackend wraps a backend, failing every header lookup like the real
// one does for unknown hashes and canonicality violations.
type errHeaderBackend struct {
	Backend
}

func (b errHeaderBackend) HeaderByNumberOrHash(ctx context.Context, blockNrOrHash rpc.BlockNumberOrHash) (*types.Header, error) {
	return nil, errors.New("header for hash not found")
}

func uint64Ptr(v uint64) *uint64 { return &v }
