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

package deps_test

import (
	"fmt"
	"io"
	"testing"

	"github.com/ethereum/go-ethereum/internal/jsre"
	"github.com/ethereum/go-ethereum/internal/jsre/deps"
)

// TestArrayOutputOffsets decodes an array followed by a scalar. A dynamic
// array takes one offset word in the head, even if its elements are arrays.
func TestArrayOutputOffsets(t *testing.T) {
	t.Parallel()

	re := jsre.New("", io.Discard)
	defer re.Stop(false)
	if err := re.Compile("bignumber.js", deps.BigNumberJS); err != nil {
		t.Fatal(err)
	}
	if err := re.Compile("web3.js", deps.Web3JS); err != nil {
		t.Fatal(err)
	}
	if _, err := re.Run(`
		var Web3 = require("web3"), web3 = new Web3();
		function decode(arrayType, result) {
			var abi = [{type: "function", name: "get", constant: true, inputs: [],
				outputs: [{type: arrayType}, {type: "uint256"}]}];
			var contract = web3.eth.contract(abi).at("0x0000000000000000000000000000000000000001");
			web3.eth.call = function () { return result; };
			return JSON.stringify(contract.get());
		}
	`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		kind  string
		words []int
		want  string
	}{
		{"uint256[2]", []int{1, 2, 42}, `[["1","2"],"42"]`},
		{"uint256[2][]", []int{64, 42, 1, 1, 2}, `[[["1","2"]],"42"]`},
		{"uint256[3][]", []int{64, 99, 1, 5, 6, 7}, `[[["5","6","7"]],"99"]`},
	} {
		data := "0x"
		for _, word := range tc.words {
			data += fmt.Sprintf("%064x", word)
		}
		got, err := re.Run(fmt.Sprintf("decode(%q, %q)", tc.kind, data))
		if err != nil {
			t.Fatal(err)
		}
		if got.String() != tc.want {
			t.Errorf("%s: got %s, want %s", tc.kind, got, tc.want)
		}
	}
}
