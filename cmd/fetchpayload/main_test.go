// Copyright 2026 The go-ethereum Authors
// This file is part of go-ethereum.
//
// go-ethereum is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// go-ethereum is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with go-ethereum. If not, see <http://www.gnu.org/licenses/>.

package main

import (
	"encoding/json"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
)

// TestWitnessHeaderEncodings checks that a witness decodes to the same headers
// whether the node returns them as JSON objects or as RLP.
func TestWitnessHeaderEncodings(t *testing.T) {
	var (
		blobGas = uint64(131072)
		root    = common.HexToHash("0x01")
		headers = []*types.Header{
			{Number: big.NewInt(21), Difficulty: big.NewInt(0), GasLimit: 60_000_000, Time: 1_700_000_000, Extra: []byte("parent")},
			{
				Number: big.NewInt(22), Difficulty: big.NewInt(0), GasLimit: 60_000_000, GasUsed: 21000, Time: 1_700_000_012,
				BaseFee: big.NewInt(7), WithdrawalsHash: &root, BlobGasUsed: &blobGas, ExcessBlobGas: &blobGas,
				ParentBeaconRoot: &root, RequestsHash: &root,
			},
		}
		objects, strings []json.RawMessage
	)
	for _, header := range headers {
		object, err := json.Marshal(header)
		if err != nil {
			t.Fatal(err)
		}
		enc, err := rlp.EncodeToBytes(header)
		if err != nil {
			t.Fatal(err)
		}
		str, _ := json.Marshal(hexutil.Bytes(enc))
		objects, strings = append(objects, object), append(strings, str)
	}
	for name, encoded := range map[string][]json.RawMessage{"objects": objects, "RLP": strings} {
		list, _ := json.Marshal(encoded)
		input := fmt.Sprintf(`{"headers":%s,"codes":["0x6001"],"state":["0xc180","0x80"],"keys":null}`, list)

		var witness rpcWitness
		if err := json.Unmarshal([]byte(input), &witness); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(witness.Headers) != len(headers) {
			t.Fatalf("%s: %d headers, want %d", name, len(witness.Headers), len(headers))
		}
		for i, header := range headers {
			if have, want := witness.Headers[i].Hash(), header.Hash(); have != want {
				t.Errorf("%s: header %d has hash %x, want %x", name, i, have, want)
			}
		}
		if len(witness.Codes) != 1 || len(witness.State) != 2 || len(witness.Keys) != 0 {
			t.Errorf("%s: %d codes, %d nodes and %d keys, want 1, 2 and 0", name, len(witness.Codes), len(witness.State), len(witness.Keys))
		}
	}
	// A header that is neither is an error, not an empty header.
	for _, header := range []string{`"0xc0"`, `"0x"`, `"zz"`, `null`, `{}`, `7`} {
		var witness rpcWitness
		if err := json.Unmarshal([]byte(`{"headers":[`+header+`]}`), &witness); err == nil {
			t.Errorf("header %s: decoded without an error", header)
		}
	}
}
