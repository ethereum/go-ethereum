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

package types

import (
	"bytes"
	"fmt"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
)

// The types below have the fields of the types with a generated decoder, and
// no methods: package rlp decodes them through reflection.
type (
	reflHeader       Header
	reflExtblock     extblock
	reflLog          Log
	reflReceiptRLP   receiptRLP
	reflStateAccount StateAccount
	reflWithdrawal   Withdrawal
	reflAccessTuple  AccessTuple
	reflLegacyTx     LegacyTx
	reflAccessListTx AccessListTx
	reflDynamicFeeTx DynamicFeeTx
	reflBlobTx       BlobTx
	reflSetCodeTx    SetCodeTx
)

// TestGeneratedDecoderErrors checks that the generated decoders accept the
// inputs the reflection-based decoder accepts, and reject the others with its
// errors: tools match on the text of these.
//
// One difference is known and not among the inputs: for a byte array given with
// a size prefix longer than its size needs, the generated decoder adds the type
// and the field to "non-canonical size information", which the other does not.
func TestGeneratedDecoderErrors(t *testing.T) {
	var (
		addr       = common.HexToAddress("0x095e7baea6a6c7c4c2dfeb977efac326af552d87")
		hash       = common.HexToHash("0x1dcc4de8dec75d7aab85b567b6ccd41ad312451b948a7413f0a142fd40d49347")
		number     = uint64(7)
		accessList = AccessList{{Address: addr, StorageKeys: []common.Hash{hash}}}
		header     = &Header{
			Difficulty:          big.NewInt(1),
			Number:              big.NewInt(2),
			GasLimit:            3,
			Extra:               []byte{4},
			BaseFee:             big.NewInt(5),
			WithdrawalsHash:     &hash,
			BlobGasUsed:         &number,
			ExcessBlobGas:       &number,
			ParentBeaconRoot:    &hash,
			RequestsHash:        &hash,
			BlockAccessListHash: &hash,
			SlotNumber:          &number,
		}
		legacyTx = &LegacyTx{
			Nonce: 1, GasPrice: big.NewInt(2), Gas: 3, To: &addr, Value: big.NewInt(4), Data: []byte{5},
			V: big.NewInt(27), R: big.NewInt(6), S: big.NewInt(7),
		}
		dynamicFeeTx = &DynamicFeeTx{
			ChainID: big.NewInt(1), Nonce: 1, GasTipCap: big.NewInt(2), GasFeeCap: big.NewInt(3), Gas: 4,
			To: &addr, Value: big.NewInt(5), Data: []byte{6}, AccessList: accessList,
			V: big.NewInt(1), R: big.NewInt(7), S: big.NewInt(8),
		}
		log = &Log{Address: addr, Topics: []common.Hash{hash}, Data: []byte{1}}
	)
	checkGeneratedDecoder[Header, reflHeader](t, header)
	checkGeneratedDecoder[extblock, reflExtblock](t, &extblock{
		Header:      header,
		Txs:         []*Transaction{NewTx(legacyTx), NewTx(dynamicFeeTx)},
		Uncles:      []*Header{header},
		Withdrawals: []*Withdrawal{{Index: 1, Validator: 2, Address: addr, Amount: 3}},
	})
	checkGeneratedDecoder[Log, reflLog](t, log)
	checkGeneratedDecoder[receiptRLP, reflReceiptRLP](t, &receiptRLP{
		PostStateOrStatus: receiptStatusSuccessfulRLP, CumulativeGasUsed: 1, Logs: []*Log{log},
	})
	checkGeneratedDecoder[StateAccount, reflStateAccount](t, &StateAccount{
		Nonce: 1, Balance: uint256.NewInt(2), Root: hash, CodeHash: hash[:],
	})
	checkGeneratedDecoder[Withdrawal, reflWithdrawal](t, &Withdrawal{Index: 1, Validator: 2, Address: addr, Amount: 3})
	checkGeneratedDecoder[AccessTuple, reflAccessTuple](t, &accessList[0])
	checkGeneratedDecoder[LegacyTx, reflLegacyTx](t, legacyTx)
	checkGeneratedDecoder[AccessListTx, reflAccessListTx](t, &AccessListTx{
		ChainID: big.NewInt(1), Nonce: 1, GasPrice: big.NewInt(2), Gas: 3, To: &addr, Value: big.NewInt(4),
		Data: []byte{5}, AccessList: accessList, V: big.NewInt(1), R: big.NewInt(6), S: big.NewInt(7),
	})
	checkGeneratedDecoder[DynamicFeeTx, reflDynamicFeeTx](t, dynamicFeeTx)
	checkGeneratedDecoder[BlobTx, reflBlobTx](t, &BlobTx{
		ChainID: uint256.NewInt(1), Nonce: 1, GasTipCap: uint256.NewInt(2), GasFeeCap: uint256.NewInt(3), Gas: 4,
		To: addr, Value: uint256.NewInt(5), Data: []byte{6}, AccessList: accessList,
		BlobFeeCap: uint256.NewInt(7), BlobHashes: []common.Hash{hash},
		V: uint256.NewInt(1), R: uint256.NewInt(8), S: uint256.NewInt(9),
	})
	checkGeneratedDecoder[SetCodeTx, reflSetCodeTx](t, &SetCodeTx{
		ChainID: uint256.NewInt(1), Nonce: 1, GasTipCap: uint256.NewInt(2), GasFeeCap: uint256.NewInt(3), Gas: 4,
		To: addr, Value: uint256.NewInt(5), Data: []byte{6}, AccessList: accessList,
		AuthList: []SetCodeAuthorization{{
			ChainID: *uint256.NewInt(1), Address: addr, Nonce: 1, V: 1, R: *uint256.NewInt(2), S: *uint256.NewInt(3),
		}},
		V: uint256.NewInt(1), R: uint256.NewInt(8), S: uint256.NewInt(9),
	})
}

// checkGeneratedDecoder decodes variations of the encoding of val into T, which
// has a generated decoder, and into R, which is T without its methods.
func checkGeneratedDecoder[T, R any](t *testing.T, val *T) {
	var (
		generated  = reflect.TypeFor[T]().String()
		reflection = reflect.TypeFor[R]().String()
	)
	enc, err := rlp.EncodeToBytes(val)
	if err != nil {
		t.Fatalf("%s: %v", generated, err)
	}
	if err := rlp.DecodeBytes(enc, new(T)); err != nil {
		t.Fatalf("%s: %v", generated, err)
	}
	mutateRLP(enc, func(input []byte) {
		got, want := new(T), new(R)
		gotErr, wantErr := rlp.DecodeBytes(input, got), rlp.DecodeBytes(input, want)
		if gotErr == nil && wantErr == nil {
			gotEnc, _ := rlp.EncodeToBytes(got)
			wantEnc, _ := rlp.EncodeToBytes(want)
			if !bytes.Equal(gotEnc, wantEnc) {
				t.Errorf("%s, input %x\ndecoded value encodes as %x\n                want %x", generated, input, gotEnc, wantEnc)
			}
			return
		}
		// The errors of the reflection-based decoder name its type.
		wantText := strings.ReplaceAll(fmt.Sprint(wantErr), reflection, generated)
		if fmt.Sprint(gotErr) != wantText {
			t.Errorf("%s, input %x\nerror %v\n want %v", generated, input, gotErr, wantText)
		}
	})
}

// mutateRLP calls fn with variations of the encoded value enc. Each value in
// it, at any depth, is replaced by values of other kinds and sizes, and each
// list is given with its last element dropped, and with an element added.
func mutateRLP(enc []byte, fn func([]byte)) {
	for _, replacement := range [][]byte{
		{0x80},             // empty string
		{0xc0},             // empty list
		{0x01},             // single byte
		{0x81, 0x05},       // single byte, not in the canonical encoding
		{0x82, 0x00, 0x01}, // leading zero
		append([]byte{0x89}, bytes.Repeat([]byte{0xff}, 9)...),  // too large for a uint64
		append([]byte{0xa1}, bytes.Repeat([]byte{0xff}, 33)...), // too large for a hash or a uint256
		{0xc1, 0x01}, // list
	} {
		fn(replacement)
	}
	kind, content, _, err := rlp.Split(enc)
	if err != nil || kind != rlp.List {
		return
	}
	var elems []rlp.RawValue
	for len(content) > 0 {
		_, _, rest, err := rlp.Split(content)
		if err != nil {
			panic(err)
		}
		elems = append(elems, content[:len(content)-len(rest)])
		content = rest
	}
	list := func(elems []rlp.RawValue) []byte {
		enc, err := rlp.EncodeToBytes(elems)
		if err != nil {
			panic(err)
		}
		return enc
	}
	if len(elems) > 0 {
		fn(list(elems[:len(elems)-1]))
	}
	fn(list(append(slices.Clone(elems), rlp.RawValue{0x01})))
	for i, elem := range elems {
		mutateRLP(elem, func(mutated []byte) {
			elems := slices.Clone(elems)
			elems[i] = mutated
			fn(list(elems))
		})
	}
}
