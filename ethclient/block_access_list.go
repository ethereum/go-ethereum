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

package ethclient

import (
	"context"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"
)

// BlockAccessListEntry describes the state changes of a single account within
// a block access list, keyed by the transaction that caused them.
type BlockAccessListEntry struct {
	Address        common.Address        `json:"address"`
	StorageChanges []StorageChangesEntry `json:"storageChanges"`
	StorageReads   []hexutil.U256        `json:"storageReads"`
	BalanceChanges []BalanceChangeEntry  `json:"balanceChanges"`
	NonceChanges   []NonceChangeEntry    `json:"nonceChanges"`
	CodeChanges    []CodeChangeEntry     `json:"codeChanges"`
}

// BalanceChangeEntry records the post-state balance of an account at a block
// access index.
type BalanceChangeEntry struct {
	BlockAccessIndex hexutil.Uint64 `json:"blockAccessIndex"`
	PostBalance      *hexutil.U256  `json:"postBalance"`
}

// CodeChangeEntry records the code deployed to an account at a block access
// index.
type CodeChangeEntry struct {
	BlockAccessIndex hexutil.Uint64 `json:"blockAccessIndex"`
	NewCode          hexutil.Bytes  `json:"newCode"`
}

// NonceChangeEntry records the post-state nonce of an account at a block
// access index.
type NonceChangeEntry struct {
	BlockAccessIndex hexutil.Uint64 `json:"blockAccessIndex"`
	PostNonce        hexutil.Uint64 `json:"postNonce"`
}

// StorageChangeEntry records the post-state value of a storage slot at a
// block access index.
type StorageChangeEntry struct {
	BlockAccessIndex hexutil.Uint64 `json:"blockAccessIndex"`
	PostValue        *hexutil.U256  `json:"postValue"`
}

// StorageChangesEntry pairs a storage key with the writes performed on it.
type StorageChangesEntry struct {
	Slot        *hexutil.U256        `json:"slot"`
	SlotChanges []StorageChangeEntry `json:"slotChanges"`
}

// The execution-apis schema uses 32-byte data for storage keys and values.
// Geth and some other clients encode them as hex quantities instead.
type storageWord hexutil.U256

func (w *storageWord) UnmarshalJSON(input []byte) error {
	// A full storage word has two quotes, a 0x prefix and 64 hex digits.
	if len(input) != 4+2*common.HashLength {
		return (*hexutil.U256)(w).UnmarshalJSON(input)
	}
	var h common.Hash
	if err := h.UnmarshalJSON(input); err != nil {
		return err
	}
	(*uint256.Int)(w).SetBytes(h[:])
	return nil
}

// rpcBlockAccessListEntry accepts both the Geth and execution-apis names
// without changing the JSON representation of BlockAccessListEntry.
type rpcBlockAccessListEntry struct {
	Address        common.Address `json:"address"`
	StorageReads   []storageWord  `json:"storageReads"`
	StorageChanges []struct {
		StorageChangesEntry
		Key     *storageWord `json:"key"`
		Changes []struct {
			Index hexutil.Uint64 `json:"index"`
			Value *storageWord   `json:"value"`
		} `json:"changes"`
	} `json:"storageChanges"`
	BalanceChanges []struct {
		BalanceChangeEntry
		Index *hexutil.Uint64 `json:"index"`
		Value *hexutil.U256   `json:"value"`
	} `json:"balanceChanges"`
	NonceChanges []struct {
		NonceChangeEntry
		Index *hexutil.Uint64 `json:"index"`
		Value hexutil.Uint64  `json:"value"`
	} `json:"nonceChanges"`
	CodeChanges []struct {
		CodeChangeEntry
		Index *hexutil.Uint64 `json:"index"`
		Code  hexutil.Bytes   `json:"code"`
	} `json:"codeChanges"`
}

func (a *rpcBlockAccessListEntry) decode() BlockAccessListEntry {
	entry := BlockAccessListEntry{Address: a.Address}
	if a.StorageReads != nil {
		entry.StorageReads = make([]hexutil.U256, len(a.StorageReads))
	}
	for i, read := range a.StorageReads {
		entry.StorageReads[i] = hexutil.U256(read)
	}
	if a.StorageChanges != nil {
		entry.StorageChanges = make([]StorageChangesEntry, len(a.StorageChanges))
	}
	for i, slot := range a.StorageChanges {
		if slot.Key != nil {
			slot.Slot = (*hexutil.U256)(slot.Key)
			slot.SlotChanges = make([]StorageChangeEntry, len(slot.Changes))
			for j, change := range slot.Changes {
				slot.SlotChanges[j] = StorageChangeEntry{BlockAccessIndex: change.Index, PostValue: (*hexutil.U256)(change.Value)}
			}
		}
		entry.StorageChanges[i] = slot.StorageChangesEntry
	}
	if a.BalanceChanges != nil {
		entry.BalanceChanges = make([]BalanceChangeEntry, len(a.BalanceChanges))
	}
	for i, c := range a.BalanceChanges {
		if c.Index != nil {
			c.BlockAccessIndex, c.PostBalance = *c.Index, c.Value
		}
		entry.BalanceChanges[i] = c.BalanceChangeEntry
	}
	if a.NonceChanges != nil {
		entry.NonceChanges = make([]NonceChangeEntry, len(a.NonceChanges))
	}
	for i, c := range a.NonceChanges {
		if c.Index != nil {
			c.BlockAccessIndex, c.PostNonce = *c.Index, c.Value
		}
		entry.NonceChanges[i] = c.NonceChangeEntry
	}
	if a.CodeChanges != nil {
		entry.CodeChanges = make([]CodeChangeEntry, len(a.CodeChanges))
	}
	for i, c := range a.CodeChanges {
		if c.Index != nil {
			c.BlockAccessIndex, c.NewCode = *c.Index, c.Code
		}
		entry.CodeChanges[i] = c.CodeChangeEntry
	}
	return entry
}

// GetBlockAccessList returns the block access list of the given block.
func (ec *Client) GetBlockAccessList(ctx context.Context, blockNrOrHash rpc.BlockNumberOrHash) ([]BlockAccessListEntry, error) {
	var result []rpcBlockAccessListEntry
	if err := ec.c.CallContext(ctx, &result, "eth_getBlockAccessList", blockNrOrHash); err != nil {
		return nil, err
	}
	if result == nil {
		return nil, ethereum.NotFound
	}
	entries := make([]BlockAccessListEntry, len(result))
	for i := range result {
		entries[i] = result[i].decode()
	}
	return entries, nil
}
