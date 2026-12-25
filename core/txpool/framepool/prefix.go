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

// Package framepool implements public-mempool policy for frame transactions.
package framepool

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// Public-mempool policy limits from EIP-8141 (not consensus parameters).
const (
	MaxVerifyGas      uint64 = 100_000
	MaxVerifyStateGas uint64 = 500_000
)

var (
	ErrInvalidPrefix  = errors.New("unrecognized frame validation prefix")
	ErrPrefixGasLimit = errors.New("frame validation prefix exceeds gas limit")
)

// Prefix ends at the sender's combined approval (inclusive). ExpiryFrame is
// -1 if absent. The gas limits include the proofs and optional expiry.
type Prefix struct {
	ProofFrames    int
	ExpiryFrame    int
	ExpiryDeadline uint64
	End            int
	ExecutionGas   uint64
	StateGas       uint64
}

func (p Prefix) expired(timestamp uint64) bool {
	return p.ExpiryFrame >= 0 && p.ExpiryDeadline < timestamp
}

// ClassifyPrefix recognizes protocol proofs, optional expiry and exactly one
// self-paying VERIFY. It does not read state or verify the proofs.
func ClassifyPrefix(frames []types.Frame, sender common.Address) (Prefix, error) {
	prefix := Prefix{ExpiryFrame: -1}
	invalid := func(reason string) (Prefix, error) {
		return Prefix{}, fmt.Errorf("%w: %s", ErrInvalidPrefix, reason)
	}
	i := 0
	for i < len(frames) && frames[i].Mode == types.ModeProof {
		target := frames[i].ResolvedTarget(sender)
		if frames[i].Flags != 0 || (target != params.Secp256k1VerifierAddress && target != params.LeanSphincsVerifierAddress) {
			return invalid("expected a protocol proof")
		}
		i++
	}
	prefix.ProofFrames = i
	if i < len(frames) && frames[i].IsExpiryVerifier() {
		if frames[i].Flags != 0 || len(frames[i].Data) != params.FrameTxExpiryDataLen {
			return invalid("expiry requires zero flags and an 8-byte deadline")
		}
		prefix.ExpiryFrame = i
		prefix.ExpiryDeadline = binary.BigEndian.Uint64(frames[i].Data)
		i++
	}
	if i == len(frames) {
		return invalid("missing sender verification")
	}
	verify := &frames[i]
	if verify.Mode != types.ModeVerify || verify.Flags != types.ApproveExecutionAndPayment || verify.ResolvedTarget(sender) != sender {
		return invalid("sender must approve execution and payment together")
	}
	prefix.End = i
	for _, frame := range frames[:i+1] {
		// Check before adding so even uint64 limits cannot wrap the sums.
		if frame.GasLimits.Execution > MaxVerifyGas-prefix.ExecutionGas || frame.GasLimits.State > MaxVerifyStateGas-prefix.StateGas {
			return Prefix{}, ErrPrefixGasLimit
		}
		prefix.ExecutionGas += frame.GasLimits.Execution
		prefix.StateGas += frame.GasLimits.State
	}
	for _, frame := range frames[i+1:] {
		if frame.Mode == types.ModeVerify || frame.Mode == types.ModeProof {
			return invalid("validation frame after sender approval")
		}
	}
	return prefix, nil
}
