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

package framepool

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

func TestClassifyPrefixShapes(t *testing.T) {
	sender := common.HexToAddress("0x1234")
	sponsor := common.HexToAddress("0x5678")
	self := types.Frame{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment}
	explicit := self
	explicit.Target = &sender
	proof := types.Frame{Mode: types.ModeProof, Target: &params.Secp256k1VerifierAddress}
	otherProof := types.Frame{Mode: types.ModeProof, Target: &params.LeanSphincsVerifierAddress}
	expiry := types.Frame{Mode: types.ModeVerify, Target: &params.FrameTxExpiryVerifier, Data: binary.BigEndian.AppendUint64(nil, 123)}
	// Neither the mode nor the gas budget of a body operation is a prefix rule.
	op := types.Frame{Mode: types.ModeSender, Target: &sponsor, GasLimits: types.Limits{Execution: MaxVerifyGas + 1, State: MaxVerifyStateGas + 1}}
	for _, tc := range []struct {
		frames []types.Frame
		want   Prefix
	}{
		{[]types.Frame{self}, Prefix{ExpiryFrame: -1}},
		{[]types.Frame{explicit, op, {Mode: types.ModeDefault}}, Prefix{ExpiryFrame: -1}},
		{[]types.Frame{expiry, self}, Prefix{ExpiryFrame: 0, ExpiryDeadline: 123, End: 1}},
		{[]types.Frame{proof, self}, Prefix{ProofFrames: 1, ExpiryFrame: -1, End: 1}},
		{[]types.Frame{proof, otherProof, expiry, explicit, op}, Prefix{ProofFrames: 2, ExpiryFrame: 2, ExpiryDeadline: 123, End: 3}},
	} {
		if got, err := ClassifyPrefix(tc.frames, sender); err != nil || got != tc.want {
			t.Errorf("prefix = %+v, %v; want %+v", got, err, tc.want)
		}
	}
	exec := types.Frame{Mode: types.ModeVerify, Flags: types.ApproveExecution}
	pay := types.Frame{Mode: types.ModeVerify, Flags: types.ApprovePayment, Target: &sponsor}
	for _, tc := range []struct {
		name   string
		frames []types.Frame
	}{
		{"empty", nil},
		{"proof only", []types.Frame{proof}},
		{"expiry only", []types.Frame{expiry}},
		{"contract proof", []types.Frame{{Mode: types.ModeProof, Target: &sponsor}, self}},
		{"proof after expiry", []types.Frame{expiry, proof, self}},
		{"proof after sender", []types.Frame{self, op, proof}},
		{"duplicate expiry", []types.Frame{expiry, expiry, self}},
		{"expiry after sender", []types.Frame{self, expiry}},
		{"short expiry", []types.Frame{{Mode: types.ModeVerify, Target: &params.FrameTxExpiryVerifier, Data: make([]byte, 7)}, self}},
		{"deploy", []types.Frame{proof, expiry, {Mode: types.ModeDefault}, self}},
		{"sender operation first", []types.Frame{op, self}},
		{"execution only", []types.Frame{exec}},
		{"sponsored", []types.Frame{exec, pay}},
		{"split self", []types.Frame{exec, {Mode: types.ModeVerify, Flags: types.ApprovePayment}}},
		{"foreign approval", []types.Frame{{Mode: types.ModeVerify, Flags: 3, Target: &sponsor}}},
		{"extra flags", []types.Frame{{Mode: types.ModeVerify, Flags: 3 | types.AtomicBatchFlag}}},
		{"later verify", []types.Frame{self, op, pay}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ClassifyPrefix(tc.frames, sender); !errors.Is(err, ErrInvalidPrefix) {
				t.Fatalf("got %v, want invalid prefix", err)
			}
		})
	}
}

func TestClassifyPrefixBudgets(t *testing.T) {
	// A proof frame's budget counts toward the prefix like any other.
	const proofGas = 3100
	cases := []struct {
		name             string
		execution, state uint64
		want             error
	}{
		{"execution cap", MaxVerifyGas - proofGas, 0, nil},
		{"execution cap plus one", MaxVerifyGas - proofGas + 1, 0, ErrPrefixGasLimit},
		{"state cap", 0, MaxVerifyStateGas, nil},
		{"state cap plus one", 0, MaxVerifyStateGas + 1, ErrPrefixGasLimit},
		{"execution overflow", math.MaxUint64, 0, ErrPrefixGasLimit},
		{"state overflow", 0, math.MaxUint64, ErrPrefixGasLimit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The execution budget includes both the proof and expiry.
			expiryGas := min(tc.execution, 100)
			frames := []types.Frame{
				{Mode: types.ModeProof, Target: &params.Secp256k1VerifierAddress, Data: append(types.Secp256k1Claim(common.Address{0x1}, common.Hash{}), make([]byte, 65)...), GasLimits: types.Limits{Execution: proofGas}},
				{Mode: types.ModeVerify, Target: &params.FrameTxExpiryVerifier, Data: make([]byte, 8), GasLimits: types.Limits{Execution: expiryGas}},
				{Mode: types.ModeVerify, Flags: 3, GasLimits: types.Limits{Execution: tc.execution - expiryGas, State: tc.state}},
			}
			got, err := ClassifyPrefix(frames, common.Address{})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if err == nil && (got.ExecutionGas != tc.execution+proofGas || got.StateGas != tc.state) {
				t.Fatalf("wrong budgets: %+v", got)
			}
		})
	}
	// Cross-frame summation cannot wrap.
	frames := []types.Frame{{Mode: types.ModeProof, Target: &params.Secp256k1VerifierAddress, GasLimits: types.Limits{Execution: 1}}, {Mode: types.ModeVerify, Flags: 3, GasLimits: types.Limits{Execution: math.MaxUint64}}}
	if _, err := ClassifyPrefix(frames, common.Address{}); !errors.Is(err, ErrPrefixGasLimit) {
		t.Fatal(err)
	}
}
