// Copyright 2019 The go-ethereum Authors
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

package apitypes

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBytesPadding(t *testing.T) {
	t.Parallel()
	tests := []struct {
		Type   string
		Input  []byte
		Output []byte // nil => error
	}{
		{
			// Fail on wrong length
			Type:   "bytes20",
			Input:  []byte{},
			Output: nil,
		},
		{
			Type:   "bytes1",
			Input:  []byte{1},
			Output: []byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
		},
		{
			Type:   "bytes1",
			Input:  []byte{1, 2},
			Output: nil,
		},
		{
			Type:   "bytes7",
			Input:  []byte{1, 2, 3, 4, 5, 6, 7},
			Output: []byte{1, 2, 3, 4, 5, 6, 7, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
		},
		{
			Type:   "bytes32",
			Input:  []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32},
			Output: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32},
		},
		{
			Type:   "bytes32",
			Input:  []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32, 33},
			Output: nil,
		},
	}

	d := TypedData{}
	for i, test := range tests {
		val, err := d.EncodePrimitiveValue(test.Type, test.Input, 1)
		if test.Output == nil {
			if err == nil {
				t.Errorf("test %d: expected error, got no error (result %x)", i, val)
			}
		} else {
			if err != nil {
				t.Errorf("test %d: expected no error, got %v", i, err)
			}
			if len(val) != 32 {
				t.Errorf("test %d: expected len 32, got %d", i, len(val))
			}
			if !bytes.Equal(val, test.Output) {
				t.Errorf("test %d: expected %x, got %x", i, test.Output, val)
			}
		}
	}
}

func TestParseAddress(t *testing.T) {
	t.Parallel()
	tests := []struct {
		Input  interface{}
		Output []byte // nil => error
	}{
		{
			Input:  [20]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B, 0x0C, 0x0D, 0x0E, 0x0F, 0x10, 0x11, 0x12, 0x13, 0x14},
			Output: common.FromHex("0x0000000000000000000000000102030405060708090A0B0C0D0E0F1011121314"),
		},
		{
			Input:  "0x0102030405060708090A0B0C0D0E0F1011121314",
			Output: common.FromHex("0x0000000000000000000000000102030405060708090A0B0C0D0E0F1011121314"),
		},
		{
			Input:  []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B, 0x0C, 0x0D, 0x0E, 0x0F, 0x10, 0x11, 0x12, 0x13, 0x14},
			Output: common.FromHex("0x0000000000000000000000000102030405060708090A0B0C0D0E0F1011121314"),
		},
		// Various error-cases:
		{Input: "0x000102030405060708090A0B0C0D0E0F1011121314"}, // too long string
		{Input: "0x01"}, // too short string
		{Input: ""},
		{Input: [32]byte{}},       // too long fixed-size array
		{Input: [21]byte{}},       // too long fixed-size array
		{Input: make([]byte, 19)}, // too short slice
		{Input: make([]byte, 21)}, // too long slice
		{Input: nil},
	}

	d := TypedData{}
	for i, test := range tests {
		val, err := d.EncodePrimitiveValue("address", test.Input, 1)
		if test.Output == nil {
			if err == nil {
				t.Errorf("test %d: expected error, got no error (result %x)", i, val)
			}
			continue
		}
		if err != nil {
			t.Errorf("test %d: expected no error, got %v", i, err)
		}
		if have, want := len(val), 32; have != want {
			t.Errorf("test %d: have len %d, want %d", i, have, want)
		}
		if !bytes.Equal(val, test.Output) {
			t.Errorf("test %d: want %x, have %x", i, test.Output, val)
		}
	}
}

func TestParseBytes(t *testing.T) {
	t.Parallel()
	for i, tt := range []struct {
		v   interface{}
		exp []byte
	}{
		{"0x", []byte{}},
		{"0x1234", []byte{0x12, 0x34}},
		{[]byte{12, 34}, []byte{12, 34}},
		{hexutil.Bytes([]byte{12, 34}), []byte{12, 34}},
		{"1234", nil},    // not a proper hex-string
		{"0x01233", nil}, // nibbles should be rejected
		{"not a hex string", nil},
		{15, nil},
		{nil, nil},
		{[2]byte{12, 34}, []byte{12, 34}},
		{[8]byte{12, 34, 56, 78, 90, 12, 34, 56}, []byte{12, 34, 56, 78, 90, 12, 34, 56}},
		{[16]byte{12, 34, 56, 78, 90, 12, 34, 56, 12, 34, 56, 78, 90, 12, 34, 56}, []byte{12, 34, 56, 78, 90, 12, 34, 56, 12, 34, 56, 78, 90, 12, 34, 56}},
	} {
		out, ok := parseBytes(tt.v)
		if tt.exp == nil {
			if ok || out != nil {
				t.Errorf("test %d: expected !ok, got ok = %v with out = %x", i, ok, out)
			}
			continue
		}
		if !ok {
			t.Errorf("test %d: expected ok got !ok", i)
		}
		if !bytes.Equal(out, tt.exp) {
			t.Errorf("test %d: expected %x got %x", i, tt.exp, out)
		}
	}
}

func TestParseInteger(t *testing.T) {
	t.Parallel()
	for i, tt := range []struct {
		t   string
		v   interface{}
		exp *big.Int
	}{
		{"uint32", "-123", nil},
		{"int32", "-123", big.NewInt(-123)},
		{"int32", big.NewInt(-124), big.NewInt(-124)},
		{"uint32", "0xff", big.NewInt(0xff)},
		{"int8", "0xffff", nil},
	} {
		res, err := parseInteger(tt.t, tt.v)
		if tt.exp == nil && res == nil {
			continue
		}
		if tt.exp == nil && res != nil {
			t.Errorf("test %d, got %v, expected nil", i, res)
			continue
		}
		if tt.exp != nil && res == nil {
			t.Errorf("test %d, got '%v', expected %v", i, err, tt.exp)
			continue
		}
		if tt.exp.Cmp(res) != 0 {
			t.Errorf("test %d, got %v expected %v", i, res, tt.exp)
		}
	}
}

func TestConvertStringDataToSlice(t *testing.T) {
	t.Parallel()
	slice := []string{"a", "b", "c"}
	var it interface{} = slice
	_, err := convertDataToSlice(it)
	if err != nil {
		t.Fatal(err)
	}
}

func TestConvertUint256DataToSlice(t *testing.T) {
	t.Parallel()
	slice := []*math.HexOrDecimal256{
		math.NewHexOrDecimal256(1),
		math.NewHexOrDecimal256(2),
		math.NewHexOrDecimal256(3),
	}
	var it interface{} = slice
	_, err := convertDataToSlice(it)
	if err != nil {
		t.Fatal(err)
	}
}

func TestConvertAddressDataToSlice(t *testing.T) {
	t.Parallel()
	slice := []common.Address{
		common.HexToAddress("0x0000000000000000000000000000000000000001"),
		common.HexToAddress("0x0000000000000000000000000000000000000002"),
		common.HexToAddress("0x0000000000000000000000000000000000000003"),
	}
	var it interface{} = slice
	_, err := convertDataToSlice(it)
	if err != nil {
		t.Fatal(err)
	}
}

func TestTypedDataArrayValidate(t *testing.T) {
	t.Parallel()

	type testDataInput struct {
		Name        string           `json:"name"`
		Domain      TypedDataDomain  `json:"domain"`
		PrimaryType string           `json:"primaryType"`
		Types       Types            `json:"types"`
		Message     TypedDataMessage `json:"data"`
		Digest      string           `json:"digest"`
	}
	fc, err := os.ReadFile("./testdata/typed-data.json")
	require.NoError(t, err, "error reading test data file")

	var tests []testDataInput
	err = json.Unmarshal(fc, &tests)
	require.NoError(t, err, "error unmarshalling test data file contents")

	for _, tc := range tests {
		t.Run(tc.Name, func(t *testing.T) {
			t.Parallel()

			td := TypedData{
				Types:       tc.Types,
				PrimaryType: tc.PrimaryType,
				Domain:      tc.Domain,
				Message:     tc.Message,
			}

			domainSeparator, tErr := td.HashStruct("EIP712Domain", td.Domain.Map())
			assert.NoError(t, tErr, "failed to hash domain separator: %v", tErr)

			messageHash, tErr := td.HashStruct(td.PrimaryType, td.Message)
			assert.NoError(t, tErr, "failed to hash message: %v", tErr)

			digest := crypto.Keccak256Hash(fmt.Appendf(nil, "%s%s%s", "\x19\x01", string(domainSeparator), string(messageHash)))
			assert.Equal(t, tc.Digest, digest.String(), "digest doesn't not match")

			assert.NoError(t, td.validate(), "validation failed", tErr)
		})
	}
}

func TestTypeNameValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		types Types
		ok    bool
	}{
		{"plain identifiers", Types{"Person": {{Name: "wallet", Type: "address"}}}, true},
		{"underscore and digits", Types{"Person_2": {{Name: "wallet_1", Type: "address"}}}, true},
		{"dollar sign", Types{"$Person": {{Name: "$wallet", Type: "address"}}}, true},
		{"array member types", Types{"Person": {{Name: "wallets", Type: "address[]"}, {Name: "ids", Type: "uint256[2]"}}}, true},
		{"empty struct name", Types{"": {{Name: "wallet", Type: "address"}}}, false},
		{"empty member name", Types{"Person": {{Name: "", Type: "address"}}}, false},
		{"empty member type", Types{"Person": {{Name: "wallet", Type: ""}}}, false},
		{"struct name with parens", Types{"Mail(Person from)Person": {{Name: "wallet", Type: "address"}}}, false},
		{"struct name with comma", Types{"Person,uint256 x": {{Name: "wallet", Type: "address"}}}, false},
		{"struct name with space", Types{"Person wallet": {{Name: "wallet", Type: "address"}}}, false},
		{"struct name leading digit", Types{"0Person": {{Name: "wallet", Type: "address"}}}, false},
		{"member name with parens", Types{"Person": {{Name: "wallet)Other(address x", Type: "address"}}}, false},
		{"member name with comma", Types{"Person": {{Name: "wallet,address other", Type: "address"}}}, false},
		{"member name with space", Types{"Person": {{Name: "address wallet", Type: "address"}}}, false},
		{"member type with parens", Types{"Person": {{Name: "wallet", Type: "address x)Other(uint256"}}}, false},
		{"member type with parens behind bracket", Types{"Person": {{Name: "wallet", Type: "address[] a)Other(address[]"}}}, false},
		{"member type with comma behind bracket", Types{"Person": {{Name: "wallet", Type: "address[] a,address[]"}}}, false},
		{"member type with trailing junk", Types{"Person": {{Name: "wallet", Type: "address[)Other(uint256"}}}, false},
	} {
		err := tc.types.validate()
		if tc.ok && err != nil {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("%s: expected error, got none", tc.name)
		}
	}
}

func TestTypeNameInjectionCollision(t *testing.T) {
	t.Parallel()
	var (
		domainTypes = []Type{{Name: "name", Type: "string"}, {Name: "version", Type: "string"}}
		domain      = TypedDataDomain{Name: "Example", Version: "1"}
		wallet      = "0x1111111111111111111111111111111111111111111111111111111111111111"
	)
	// The honest document: Mail holds a Person, Person holds a bytes32.
	honest := TypedData{
		Types: Types{
			"EIP712Domain": domainTypes,
			"Mail":         {{Name: "from", Type: "Person"}},
			"Person":       {{Name: "wallet", Type: "bytes32"}},
		},
		PrimaryType: "Mail",
		Domain:      domain,
		Message:     TypedDataMessage{"from": map[string]interface{}{"wallet": wallet}},
	}
	honestHash, _, err := TypedDataAndHash(honest)
	require.NoError(t, err)

	// The crafted document: one flat struct whose *name* carries the separators,
	// so EncodeType yields the same string as the honest document and the digest
	// collides with it.
	w, err := hexutil.Decode(wallet)
	require.NoError(t, err)
	inner := crypto.Keccak256(append(crypto.Keccak256([]byte("Person(bytes32 wallet)")), w...))
	crafted := TypedData{
		Types: Types{
			"EIP712Domain":            domainTypes,
			"Mail(Person from)Person": {{Name: "wallet", Type: "bytes32"}},
		},
		PrimaryType: "Mail(Person from)Person",
		Domain:      domain,
		Message:     TypedDataMessage{"wallet": hexutil.Encode(inner)},
	}
	craftedHash, _, err := TypedDataAndHash(crafted)
	if err == nil {
		t.Fatalf("crafted type name accepted, digest %#x (honest %#x)", craftedHash, honestHash)
	}
}

func TestMemberTypeInjection(t *testing.T) {
	t.Parallel()
	// "address[] a)Other(address[]" passes isPrimitiveTypeValid, which only looks at
	// the part before the first "[", and ends in "]" so it takes the array encoding
	// path. Before the member type was checked against the grammar it reached
	// EncodeType whole and produced "Mail(address[] a)Other(address[] b)".
	crafted := TypedData{
		Types: Types{
			"EIP712Domain": {{Name: "name", Type: "string"}, {Name: "version", Type: "string"}},
			"Mail":         {{Name: "b", Type: "address[] a)Other(address[]"}},
		},
		PrimaryType: "Mail",
		Domain:      TypedDataDomain{Name: "Example", Version: "1"},
		Message:     TypedDataMessage{"b": []interface{}{"0x1111111111111111111111111111111111111111"}},
	}
	if hash, _, err := TypedDataAndHash(crafted); err == nil {
		t.Fatalf("crafted member type accepted, type encoding %q digest %#x", string(crafted.EncodeType("Mail")), hash)
	}
}
