// Copyright 2024 The go-ethereum Authors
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

package types

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/beacon/merkle"
	"github.com/ethereum/go-ethereum/common"

	// beacon chain forks
	"github.com/attestantio/go-eth2-client/spec/capella"
	"github.com/attestantio/go-eth2-client/spec/deneb"
)

type headerObject interface {
	HashTreeRoot() ([32]byte, error)
}

type ExecutionHeader struct {
	obj  headerObject
	root merkle.Value
}

// ExecutionHeaderFromJSON decodes an execution header from JSON data provided by
// the beacon chain API.
func ExecutionHeaderFromJSON(forkName string, data []byte) (*ExecutionHeader, error) {
	var obj headerObject
	switch forkName {
	case "capella":
		obj = new(capella.ExecutionPayloadHeader)
	case "deneb", "electra", "fulu": // note: the payload type was not changed in electra/fulu
		obj = new(deneb.ExecutionPayloadHeader)
	default:
		return nil, fmt.Errorf("unsupported fork: %s", forkName)
	}
	if err := json.Unmarshal(data, obj); err != nil {
		return nil, err
	}
	root, err := obj.HashTreeRoot()
	if err != nil {
		return nil, fmt.Errorf("failed to compute payload header root: %v", err)
	}
	return &ExecutionHeader{obj: obj, root: merkle.Value(root)}, nil
}

func NewExecutionHeader(obj headerObject) *ExecutionHeader {
	switch obj.(type) {
	case *capella.ExecutionPayloadHeader:
	case *deneb.ExecutionPayloadHeader:
	default:
		panic(fmt.Errorf("unsupported ExecutionPayloadHeader type %T", obj))
	}
	root, err := obj.HashTreeRoot()
	if err != nil {
		panic(fmt.Errorf("failed to compute payload header root: %v", err))
	}
	return &ExecutionHeader{obj: obj, root: merkle.Value(root)}
}

func (eh *ExecutionHeader) PayloadRoot() merkle.Value {
	return eh.root
}

// IsEmpty returns true if the header is the zero header of its format.
func (eh *ExecutionHeader) IsEmpty() bool {
	var empty headerObject
	switch eh.obj.(type) {
	case *capella.ExecutionPayloadHeader:
		empty = new(capella.ExecutionPayloadHeader)
	case *deneb.ExecutionPayloadHeader:
		empty = new(deneb.ExecutionPayloadHeader)
	default:
		panic(fmt.Errorf("unsupported ExecutionPayloadHeader type %T", eh.obj))
	}
	root, err := empty.HashTreeRoot()
	if err != nil {
		panic(fmt.Errorf("failed to compute payload header root: %v", err))
	}
	return eh.root == merkle.Value(root)
}

// CapellaRoot returns the root of the header in the Capella format. A header of a
// later format that belongs to a Capella block has no fields added after Capella set.
func (eh *ExecutionHeader) CapellaRoot() (merkle.Value, error) {
	switch obj := eh.obj.(type) {
	case *capella.ExecutionPayloadHeader:
		return eh.root, nil
	case *deneb.ExecutionPayloadHeader:
		if obj.BlobGasUsed != 0 || obj.ExcessBlobGas != 0 {
			return merkle.Value{}, errors.New("blob gas fields in a Capella payload header")
		}
		header := &capella.ExecutionPayloadHeader{
			ParentHash:       obj.ParentHash,
			FeeRecipient:     obj.FeeRecipient,
			StateRoot:        obj.StateRoot,
			ReceiptsRoot:     obj.ReceiptsRoot,
			LogsBloom:        obj.LogsBloom,
			PrevRandao:       obj.PrevRandao,
			BlockNumber:      obj.BlockNumber,
			GasLimit:         obj.GasLimit,
			GasUsed:          obj.GasUsed,
			Timestamp:        obj.Timestamp,
			ExtraData:        obj.ExtraData,
			BlockHash:        obj.BlockHash,
			TransactionsRoot: obj.TransactionsRoot,
			WithdrawalsRoot:  obj.WithdrawalsRoot,
		}
		if obj.BaseFeePerGas != nil {
			// The Capella header stores the base fee little-endian.
			baseFee := obj.BaseFeePerGas.Bytes32()
			for i := range baseFee {
				header.BaseFeePerGas[i] = baseFee[len(baseFee)-1-i]
			}
		}
		root, err := header.HashTreeRoot()
		if err != nil {
			return merkle.Value{}, fmt.Errorf("failed to compute payload header root: %v", err)
		}
		return merkle.Value(root), nil
	default:
		panic(fmt.Errorf("unsupported ExecutionPayloadHeader type %T", obj))
	}
}

func (eh *ExecutionHeader) BlockHash() common.Hash {
	switch obj := eh.obj.(type) {
	case *capella.ExecutionPayloadHeader:
		return common.Hash(obj.BlockHash)
	case *deneb.ExecutionPayloadHeader:
		return common.Hash(obj.BlockHash)
	default:
		panic(fmt.Errorf("unsupported ExecutionPayloadHeader type %T", obj))
	}
}
