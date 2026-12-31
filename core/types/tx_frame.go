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
	"encoding/json"
	"errors"
	"fmt"
	gomath "math"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
)

var ErrFrameTxInvalidFormat = errors.New("invalid frame tx format")

// FrameTx represents an EIP-8141 frame transaction.
type FrameTx struct {
	ChainID             *uint256.Int
	NonceKeys           FrameNonceKeys // Reserved for EIP-8250, must be empty.
	Nonce               uint64
	Sender              common.Address
	Frames              []Frame
	Fees                Fees
	BlobVersionedHashes []common.Hash

	// Sidecar holds the EIP-7594 blob sidecar when the transaction is in its
	// network wrapper (see frameTxWithBlobsV1). It is nil for the canonical
	// payload carried in blocks.
	Sidecar *BlobTxSidecar `rlp:"-"`
}

// frameTxWithBlobsV1 is the EIP-7594 network wrapper of a blob-carrying frame
// transaction:
//
//	[tx_payload_body, wrapper_version, blobs, commitments, cell_proofs]
//
// It mirrors blobTxWithBlobsV1, which wraps blob transactions the same way.
type frameTxWithBlobsV1 struct {
	FrameTx     *FrameTx
	Version     byte
	Blobs       []kzg4844.Blob
	Commitments []kzg4844.Commitment
	Proofs      []kzg4844.Proof
}

// FrameNonceKeys is the reserved nonce key list of a frame transaction.
type FrameNonceKeys []*uint256.Int

// DecodeRLP rejects a non-empty list before decoding any keys to avoid
// an unbounded allocation.
func (keys *FrameNonceKeys) DecodeRLP(s *rlp.Stream) error {
	if _, err := s.List(); err != nil {
		return err
	}
	if _, _, err := s.Kind(); err != rlp.EOL {
		if err != nil {
			return err
		}
		return errNonceKeysNotEmpty
	}
	*keys = nil
	return s.ListEnd()
}

var errNonceKeysNotEmpty = errors.New("nonce keys must be empty")

// FrameTxValidateStatic runs the EIP-8141 static-constraint checks if tx is
// a frame transaction, and reports nil for every other transaction type.
func (tx *Transaction) FrameTxValidateStatic() error {
	if ftx, ok := tx.inner.(*FrameTx); ok {
		return ftx.ValidateStatic()
	}
	return nil
}

// ValidateStatic checks the EIP-8141 constraints at transaction validation time.
func (tx *FrameTx) ValidateStatic() error {
	if tx.ChainID == nil || tx.Fees.MaxFee == nil || tx.Fees.MaxPriorityFeePerGas == nil {
		return ErrFrameTxInvalidFormat
	}
	// Blob versioned hashes follow EIP-4844, under the per-transaction blob
	// limit of EIP-7594.
	if len(tx.BlobVersionedHashes) > params.BlobTxMaxBlobs {
		return fmt.Errorf("%w: blob transaction has too many blobs (%d > %d)", ErrFrameTxInvalidFormat, len(tx.BlobVersionedHashes), params.BlobTxMaxBlobs)
	}
	for i, hash := range tx.BlobVersionedHashes {
		if !kzg4844.IsValidVersionedHash(hash[:]) {
			return fmt.Errorf("%w: blob %d has invalid hash version", ErrFrameTxInvalidFormat, i)
		}
	}
	if len(tx.NonceKeys) != 0 {
		return fmt.Errorf("%w: %v", ErrFrameTxInvalidFormat, errNonceKeysNotEmpty)
	}
	if len(tx.Frames) == 0 || len(tx.Frames) > params.FrameTxMaxFrames {
		return fmt.Errorf("%w: frame count must be greater than 0 and at most %d", ErrFrameTxInvalidFormat, params.FrameTxMaxFrames)
	}
	var (
		totalFrameGas        uint64
		expiryVerifierFrames int
	)
	for i := range tx.Frames {
		frame := &tx.Frames[i]
		if frame.Mode > ModeProof {
			return fmt.Errorf("%w: unknown frame mode", ErrFrameTxInvalidFormat)
		}
		if frame.Flags >= FlagsLimit {
			return fmt.Errorf("%w: reserved frame flags set", ErrFrameTxInvalidFormat)
		}
		if frame.Value == nil {
			return ErrFrameTxInvalidFormat
		}
		if frame.Mode != ModeSender && !frame.Value.IsZero() {
			return fmt.Errorf("%w: non-zero value outside SENDER mode", ErrFrameTxInvalidFormat)
		}
		// All claims must be verified before the first non-proof frame runs.
		if frame.Mode == ModeProof {
			if i > 0 && tx.Frames[i-1].Mode != ModeProof {
				return fmt.Errorf("%w: proof frames must lead the frame list", ErrFrameTxInvalidFormat)
			}
			if frame.Flags != 0 {
				return fmt.Errorf("%w: proof frame flags must be zero", ErrFrameTxInvalidFormat)
			}
			if frame.GasLimits.State != 0 {
				return fmt.Errorf("%w: proof frame with state gas", ErrFrameTxInvalidFormat)
			}
			if len(frame.Data) < params.FrameTxClaimLength {
				return fmt.Errorf("%w: proof frame data must hold a claim", ErrFrameTxInvalidFormat)
			}
			if common.Hash(frame.Data[:common.HashLength]) == (common.Hash{}) {
				return fmt.Errorf("%w: proof frame key cannot be zero", ErrFrameTxInvalidFormat)
			}
		}
		// The two budgets together must fit the encoding limit.
		remaining := gomath.MaxUint64 - totalFrameGas
		if frame.GasLimits.Execution > remaining || frame.GasLimits.State > remaining-frame.GasLimits.Execution {
			return fmt.Errorf("%w: total frame gas too high", ErrFrameTxInvalidFormat)
		}
		totalFrameGas += frame.GasLimits.Execution + frame.GasLimits.State

		// Execution approval is only allowed for frames that resolve to
		// the transaction sender.
		if frame.Flags&ApproveExecution != 0 && frame.ResolvedTarget(tx.Sender) != tx.Sender {
			return fmt.Errorf("%w: execution approval flag outside sender target", ErrFrameTxInvalidFormat)
		}

		// Atomic batches cannot contain VERIFY frames.
		if frame.Flags&AtomicBatchFlag != 0 {
			if frame.Mode == ModeVerify || (i+1 < len(tx.Frames) && tx.Frames[i+1].Mode == ModeVerify) {
				return fmt.Errorf("%w: atomic batches cannot contain verify frames", ErrFrameTxInvalidFormat)
			}
			if i+1 == len(tx.Frames) {
				return fmt.Errorf("%w: atomic batch flag set on last frame", ErrFrameTxInvalidFormat)
			}
		}

		// The terminating frame belongs to the batch too.
		inBatch := frame.Flags&AtomicBatchFlag != 0 ||
			(i > 0 && tx.Frames[i-1].Flags&AtomicBatchFlag != 0)
		if inBatch && frame.Flags&ApproveScopeMask != 0 {
			return fmt.Errorf("%w: atomic batch frames cannot carry approval scope", ErrFrameTxInvalidFormat)
		}

		if frame.IsExpiryVerifier() {
			expiryVerifierFrames++
			if frame.Flags != 0 {
				return fmt.Errorf("%w: expiry verifier frame flags must be zero", ErrFrameTxInvalidFormat)
			}
			if frame.GasLimits.State != 0 {
				return fmt.Errorf("%w: expiry verifier frame with state gas", ErrFrameTxInvalidFormat)
			}
			if len(frame.Data) != params.FrameTxExpiryDataLen {
				return fmt.Errorf("%w: expiry verifier frame data must be 8 bytes", ErrFrameTxInvalidFormat)
			}
		}
	}
	if expiryVerifierFrames > 1 {
		return fmt.Errorf("%w: multiple expiry verifier frames", ErrFrameTxInvalidFormat)
	}
	// The texts below match core.ErrNonceMax and core.ErrGasLimitTooHigh,
	// the failures EIP-8141 classifies these as.
	if tx.Nonce == gomath.MaxUint64 {
		return fmt.Errorf("%w: nonce has max value", ErrFrameTxInvalidFormat)
	}
	// EIP-7825 caps execution gas, including the calldata floor. Only
	// the encoding and block limits bound the state budget.
	intrinsicGas, err := FrameTxIntrinsicGas(tx.Frames, tx.Sender)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrFrameTxInvalidFormat, err)
	}
	floorGas, err := FrameTxFloorGas(tx.Frames)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrFrameTxInvalidFormat, err)
	}
	executionGas, _ := FrameTxBudgetTotals(tx.Frames)
	if gomath.MaxUint64-intrinsicGas < executionGas {
		return fmt.Errorf("%w: total frame gas too high", ErrFrameTxInvalidFormat)
	}
	if derived := max(intrinsicGas+executionGas, floorGas); derived > params.MaxTxGas {
		return fmt.Errorf("%w: transaction gas limit too high (cap: %d, derived execution gas: %d)", ErrFrameTxInvalidFormat, params.MaxTxGas, derived)
	}
	return nil
}

// elidedFrame encodes proof data as [claim, proof length] for signing.
type elidedFrame struct {
	Mode      uint64
	Flags     uint64
	Target    *common.Address `rlp:"nil"`
	GasLimits Limits
	Value     *uint256.Int
	Data      any
}

type elidedProofData struct {
	Claim  []byte
	Length uint64
}

// sigHash returns the canonical signature hash of the frame transaction.
// The proof of every PROOF frame is elided and replaced by its byte length,
// so a proof over the hash can commit to its own size without containing
// itself.
func (tx *FrameTx) sigHash(chainID *big.Int) common.Hash {
	if chainID == nil {
		chainID = tx.chainID()
	}
	frames := make([]elidedFrame, len(tx.Frames))
	for i := range tx.Frames {
		frame := &tx.Frames[i]
		frames[i] = elidedFrame{
			Mode:      frame.Mode,
			Flags:     frame.Flags,
			Target:    frame.Target,
			GasLimits: frame.GasLimits,
			Value:     frame.Value,
			Data:      frame.Data,
		}
		if frame.Mode == ModeProof {
			claim, proof := splitProofData(frame.Data)
			frames[i].Data = elidedProofData{Claim: claim, Length: uint64(len(proof))}
		}
	}
	return prefixedRlpHash(
		FrameTxType,
		[]any{
			chainID,
			tx.NonceKeys,
			tx.Nonce,
			tx.Sender,
			frames,
			tx.Fees,
			tx.BlobVersionedHashes,
		},
	)
}

// hash computes the identifying hash. Unlike sigHash, it commits to the
// proofs themselves via the ordered list of their digests.
func (tx *FrameTx) hash() common.Hash {
	var (
		hasher  = crypto.NewKeccakState()
		digests []byte
	)
	for i := range tx.Frames {
		if tx.Frames[i].Mode != ModeProof {
			continue
		}
		_, proof := splitProofData(tx.Frames[i].Data)
		digests = append(digests, crypto.HashData(hasher, proof).Bytes()...)
	}
	witnessHash := crypto.HashData(hasher, digests)
	return prefixedRlpHash(FrameTxType, []common.Hash{tx.sigHash(nil), witnessHash})
}

// copyFrameInt treats missing numeric fields as zero.
func copyFrameInt(value *uint256.Int) *uint256.Int {
	if value == nil {
		return new(uint256.Int)
	}
	return value.Clone()
}

func (tx *FrameTx) copy() TxData {
	cpy := *tx
	cpy.ChainID = copyFrameInt(tx.ChainID)
	cpy.Fees.MaxFee = copyFrameInt(tx.Fees.MaxFee)
	cpy.Fees.MaxPriorityFeePerGas = copyFrameInt(tx.Fees.MaxPriorityFeePerGas)
	cpy.Frames = make([]Frame, len(tx.Frames))
	for i, frame := range tx.Frames {
		frame.Target = copyAddressPtr(frame.Target)
		frame.Data = common.CopyBytes(frame.Data)
		frame.Value = copyFrameInt(frame.Value)
		cpy.Frames[i] = frame
	}
	cpy.NonceKeys = make(FrameNonceKeys, len(tx.NonceKeys))
	for i, key := range tx.NonceKeys {
		if key != nil {
			cpy.NonceKeys[i] = key.Clone()
		}
	}
	cpy.BlobVersionedHashes = append([]common.Hash{}, tx.BlobVersionedHashes...)
	if tx.Sidecar != nil {
		cpy.Sidecar = tx.Sidecar.Copy()
	}
	return &cpy
}

// withoutSidecar returns a copy of the transaction without its blob sidecar.
func (tx *FrameTx) withoutSidecar() *FrameTx {
	cpy := *tx
	cpy.Sidecar = nil
	return &cpy
}

// withSidecar returns a copy of the transaction with the given blob sidecar.
func (tx *FrameTx) withSidecar(sidecar *BlobTxSidecar) *FrameTx {
	cpy := *tx
	cpy.Sidecar = sidecar
	return &cpy
}

func (tx *FrameTx) txType() byte { return FrameTxType }
func (tx *FrameTx) chainID() *big.Int {
	if tx.ChainID == nil {
		return new(big.Int)
	}
	return tx.ChainID.ToBig()
}
func (tx *FrameTx) nonce() uint64          { return tx.Nonce }
func (tx *FrameTx) to() *common.Address    { return nil }
func (tx *FrameTx) value() *big.Int        { return common.Big0 }
func (tx *FrameTx) data() []byte           { return nil }
func (tx *FrameTx) accessList() AccessList { return nil }

// gasFeeCap spreads max_fee over max_gas for per-gas comparisons.
// The budget itself, not this price, caps the fee.
func (tx *FrameTx) gasFeeCap() *big.Int {
	if tx.Fees.MaxFee == nil {
		return new(big.Int)
	}
	feeCap := tx.Fees.MaxFee.ToBig()
	if gas := tx.gas(); gas > 0 {
		feeCap.Div(feeCap, new(big.Int).SetUint64(gas))
	}
	return feeCap
}
func (tx *FrameTx) gasTipCap() *big.Int {
	if tx.Fees.MaxPriorityFeePerGas == nil {
		return new(big.Int)
	}
	return tx.Fees.MaxPriorityFeePerGas.ToBig()
}
func (tx *FrameTx) gasPrice() *big.Int { return tx.gasFeeCap() }

// gas returns the inclusion-facing derived gas limit of the frame
// transaction: its max_gas anchor.
func (tx *FrameTx) gas() uint64 {
	total, err := FrameTxMaxGas(tx.Frames, tx.Sender)
	if err != nil {
		return 0
	}
	return total
}

func (tx *FrameTx) effectiveGasPrice(dst *big.Int, baseFee *big.Int) *big.Int {
	if baseFee == nil {
		return dst.Set(tx.gasFeeCap())
	}
	tip := dst.Sub(tx.gasFeeCap(), baseFee)
	if cap := tx.gasTipCap(); tip.Cmp(cap) > 0 {
		tip.Set(cap)
	}
	return tip.Add(tip, baseFee)
}

func (tx *FrameTx) rawSignatureValues() (v, r, s *big.Int) {
	return nil, nil, nil
}

func (tx *FrameTx) setSignatureValues(chainID, v, r, s *big.Int) {}

func (tx *FrameTx) encode(b *bytes.Buffer) error {
	if tx.Sidecar == nil {
		return rlp.Encode(b, tx)
	}
	if tx.Sidecar.Version != BlobSidecarVersion1 {
		return errors.New("unsupported sidecar version")
	}
	return rlp.Encode(b, &frameTxWithBlobsV1{
		FrameTx:     tx,
		Version:     tx.Sidecar.Version,
		Blobs:       tx.Sidecar.Blobs,
		Commitments: tx.Sidecar.Commitments,
		Proofs:      tx.Sidecar.Proofs,
	})
}

func (tx *FrameTx) decode(input []byte) error {
	// A frame transaction has two outer encodings, like a blob transaction:
	//
	//   canonical:  [chainID, nonceKeys, nonce, sender, frames, fees, blobVersionedHashes]
	//   network:    [tx_payload_body, wrapper_version, blobs, commitments, cell_proofs]
	//
	// The canonical payload starts with the chain ID, a number; the network
	// wrapper starts with the payload body, a list.
	firstElem, _, err := rlp.SplitList(input)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrFrameTxInvalidFormat, err)
	}
	firstElemKind, _, _, err := rlp.Split(firstElem)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrFrameTxInvalidFormat, err)
	}
	if firstElemKind != rlp.List {
		// Canonical payload without blobs.
		if err := rlp.DecodeBytes(input, tx); err != nil {
			return fmt.Errorf("%w: %v", ErrFrameTxInvalidFormat, err)
		}
		return nil
	}
	// EIP-7594 network wrapper. Frame transactions currently only define
	// wrapper version 1, which carries cell proofs.
	var payload frameTxWithBlobsV1
	if err := rlp.DecodeBytes(input, &payload); err != nil {
		return fmt.Errorf("%w: %v", ErrFrameTxInvalidFormat, err)
	}
	if payload.Version != BlobSidecarVersion1 {
		return fmt.Errorf("%w: unsupported wrapper version %d", ErrFrameTxInvalidFormat, payload.Version)
	}
	*tx = *payload.FrameTx
	tx.Sidecar = &BlobTxSidecar{
		Version:     payload.Version,
		Blobs:       payload.Blobs,
		Commitments: payload.Commitments,
		Proofs:      payload.Proofs,
	}
	return nil
}

// Frame execution modes (EIP-8141).
const (
	ModeDefault uint64 = 0
	ModeVerify  uint64 = 1
	ModeSender  uint64 = 2
	ModeProof   uint64 = 3
)

// Frame flags (EIP-8141). Bits 0-1 hold the allowed approval scope, bit 2
// marks the frame as part of an atomic batch. Higher bits are reserved.
const (
	ApproveNone                uint64 = 0x0
	ApprovePayment             uint64 = 0x1
	ApproveExecution           uint64 = 0x2
	ApproveExecutionAndPayment uint64 = 0x3
	ApproveScopeMask           uint64 = 0x3
	AtomicBatchFlag            uint64 = 0x4
	FlagsLimit                 uint64 = 0x8
)

// FrameTxSetDelegateSelector selects the set-delegate operation of the
// protocol default code (EIP-7851): a SENDER frame at a codeless sender whose
// data is the selector followed by the delegate address.
var FrameTxSetDelegateSelector = []byte{0xca, 0x5e, 0xb5, 0xe1}

// FrameTxSetDelegateDataLength is the data length of a set-delegate frame.
const FrameTxSetDelegateDataLength = 4 + common.AddressLength

// Frame is a single frame in a frame transaction.
type Frame struct {
	Mode      uint64
	Flags     uint64
	Target    *common.Address `rlp:"nil"` // nil resolves to the transaction sender
	GasLimits Limits
	Value     *uint256.Int
	Data      []byte
}

// ResolvedTarget returns the frame's target, resolving a nil target to the
// transaction sender.
func (f *Frame) ResolvedTarget(sender common.Address) common.Address {
	if f.Target == nil {
		return sender
	}
	return *f.Target
}

// IsExpiryVerifier reports whether the frame is an expiry verifier frame,
// i.e. a VERIFY frame targeting the expiry verifier contract.
func (f *Frame) IsExpiryVerifier() bool {
	return f.Mode == ModeVerify && f.Target != nil && *f.Target == params.FrameTxExpiryVerifier
}

// The JSON codec accepts hex numbers with leading zero digits, as emitted by
// test fixtures, and marshals them canonically.
type frameJSON struct {
	Mode          math.HexOrDecimal64   `json:"mode"`
	Flags         math.HexOrDecimal64   `json:"flags"`
	Target        *common.Address       `json:"target,omitempty"`
	GasLimit      math.HexOrDecimal64   `json:"gasLimit"`
	StateGasLimit math.HexOrDecimal64   `json:"stateGasLimit"`
	Value         *math.HexOrDecimal256 `json:"value"`
	Data          hexutil.Bytes         `json:"data"`

	// JSON-RPC names for the limits, accepted when decoding.
	ExecutionGas *math.HexOrDecimal64 `json:"executionGas,omitempty"`
	StateGas     *math.HexOrDecimal64 `json:"stateGas,omitempty"`
}

func (f Frame) MarshalJSON() ([]byte, error) {
	enc := frameJSON{
		Mode:          math.HexOrDecimal64(f.Mode),
		Flags:         math.HexOrDecimal64(f.Flags),
		Target:        f.Target,
		GasLimit:      math.HexOrDecimal64(f.GasLimits.Execution),
		StateGasLimit: math.HexOrDecimal64(f.GasLimits.State),
		Value:         (*math.HexOrDecimal256)(f.Value.ToBig()),
		Data:          f.Data,
	}
	return json.Marshal(&enc)
}

func (f *Frame) UnmarshalJSON(input []byte) error {
	var dec frameJSON
	if err := json.Unmarshal(input, &dec); err != nil {
		return err
	}
	f.Mode = uint64(dec.Mode)
	f.Flags = uint64(dec.Flags)
	f.Target = dec.Target
	f.GasLimits = Limits{
		Execution: uint64(dec.GasLimit),
		State:     uint64(dec.StateGasLimit),
	}
	if dec.ExecutionGas != nil {
		f.GasLimits.Execution = uint64(*dec.ExecutionGas)
	}
	if dec.StateGas != nil {
		f.GasLimits.State = uint64(*dec.StateGas)
	}
	f.Value = new(uint256.Int)
	if dec.Value != nil {
		value, overflow := uint256.FromBig((*big.Int)(dec.Value))
		if overflow {
			return errors.New("frame value exceeds 256 bits")
		}
		f.Value = value
	}
	f.Data = dec.Data
	return nil
}

// Limits holds a frame's independent execution and state gas budgets.
type Limits struct {
	Execution uint64
	State     uint64
}

// Claim records a verifier's attestation that key authorizes msg.
// For signatures, key identifies the signer and msg is the signed digest.
type Claim struct {
	Verifier common.Hash
	Key      common.Hash
	Msg      common.Hash
}

// AddressClaimKey returns the 32-byte claim key or verifier naming the
// 20-byte address, left-padded.
func AddressClaimKey(addr common.Address) common.Hash {
	return common.BytesToHash(addr[:])
}

// splitProofData splits a PROOF frame's data into its claim and proof. Data
// too short to hold a claim is statically invalid; the hashes of such a
// transaction are still defined, so the short data is taken as the claim.
func splitProofData(data []byte) (claim, proof []byte) {
	if len(data) < params.FrameTxClaimLength {
		return data, nil
	}
	return data[:params.FrameTxClaimLength], data[params.FrameTxClaimLength:]
}

func (f *Frame) claimMessage() common.Hash {
	return common.Hash(f.Data[common.HashLength:params.FrameTxClaimLength])
}

// VerifierInput returns the read-only input of a statically valid PROOF
// frame, substituting the signature hash for a zero message.
func (f *Frame) VerifierInput(sigHash common.Hash) []byte {
	if f.claimMessage() != (common.Hash{}) || sigHash == (common.Hash{}) {
		return f.Data
	}
	input := bytes.Clone(f.Data)
	copy(input[common.HashLength:], sigHash[:])
	return input
}

// FrameTxClaims returns the set of claims tested by HASCLAIM.
func FrameTxClaims(frames []Frame, sender common.Address, sigHash common.Hash) map[Claim]struct{} {
	var claims map[Claim]struct{}
	for i := range frames {
		if frames[i].Mode != ModeProof {
			break // Proof frames lead the frame list.
		}
		if claims == nil {
			claims = make(map[Claim]struct{})
		}
		frame := &frames[i]
		claim := Claim{
			Verifier: AddressClaimKey(frame.ResolvedTarget(sender)),
			Key:      common.Hash(frame.Data[:common.HashLength]),
			Msg:      frame.claimMessage(),
		}
		if claim.Msg == (common.Hash{}) {
			claim.Msg = sigHash
		}
		claims[claim] = struct{}{}
	}
	return claims
}

// Fees groups the fee parameters of a frame transaction, encoded as
// the nested `fees` list of the transaction payload.
type Fees struct {
	MaxFee               *uint256.Int // total wei budget for execution, state and blob gas
	MaxPriorityFeePerGas *uint256.Int
}

// FrameTxBudgetTotals returns the frames' total declared gas budget in each
// dimension. Overflow is guarded by ValidateStatic, which bounds the sum of
// both dimensions.
func FrameTxBudgetTotals(frames []Frame) (execution, state uint64) {
	for i := range frames {
		execution += frames[i].GasLimits.Execution
		state += frames[i].GasLimits.State
	}
	return execution, state
}

// FrameTxIntrinsicGas computes the intrinsic execution gas (EIP-8141).
// All proof bytes count as non-zero because the signature hash commits
// only to their length. Target access and verification are charged to
// the individual frames at execution time.
func FrameTxIntrinsicGas(frames []Frame, sender common.Address) (uint64, error) {
	var (
		gas        = params.FrameTxIntrinsicGas + uint64(len(frames))*params.FrameTxPerFrameGas
		dataLen, z uint64
	)
	for i := range frames {
		frame := &frames[i]
		if frame.Value != nil && !frame.Value.IsZero() && frame.Target != nil && *frame.Target != sender {
			gas += params.TxValueCost2780
		}
		data := frame.Data
		dataLen += uint64(len(data))
		if frame.Mode == ModeProof {
			data, _ = splitProofData(data)
		}
		z += uint64(bytes.Count(data, []byte{0}))
	}
	nonZero := dataLen - z
	if nonZero > (gomath.MaxUint64-gas)/params.TxDataNonZeroGasEIP2028 {
		return 0, errors.New("gas uint64 overflow")
	}
	gas += nonZero * params.TxDataNonZeroGasEIP2028
	if z > (gomath.MaxUint64-gas)/params.TxDataZeroGas {
		return 0, errors.New("gas uint64 overflow")
	}
	return gas + z*params.TxDataZeroGas, nil
}

// frameTxContentBytes returns the summed length of the frames as encoded in
// the transaction payload, Σ len(rlp(frame)). The frames are encoded into a
// pooled buffer that is never materialized.
func frameTxContentBytes(frames []Frame) uint64 {
	var (
		size uint64
		w    = rlp.NewEncoderBuffer(nil)
	)
	for i := range frames {
		w.Reset(nil)
		// Encoding a frame cannot fail: every field is a plain RLP type.
		rlp.Encode(&w, &frames[i])
		size += uint64(w.Size())
	}
	w.Flush()
	return size
}

// FrameTxFloorGas charges the base cost plus every encoded frame byte,
// including RLP overhead. Per-frame and value transfer charges don't count.
func FrameTxFloorGas(frames []Frame) (uint64, error) {
	contentBytes := frameTxContentBytes(frames)
	if (gomath.MaxUint64-params.FrameTxIntrinsicGas)/params.FrameTxFloorGasPerByte < contentBytes {
		return 0, errors.New("gas uint64 overflow")
	}
	return params.FrameTxIntrinsicGas + contentBytes*params.FrameTxFloorGasPerByte, nil
}

// FrameTxMaxGas sums both block gas reservations for inclusion.
// The fee budget must cover this amount at the base fee.
func FrameTxMaxGas(frames []Frame, sender common.Address) (uint64, error) {
	execution, state, err := FrameTxGasReservation(frames, sender)
	if err != nil {
		return 0, err
	}
	if gomath.MaxUint64-execution < state {
		return 0, errors.New("gas uint64 overflow")
	}
	return execution + state, nil
}

// FrameTxGasReservation computes the block gas a frame transaction reserves
// in each EIP-8037 dimension before it executes: the execution reservation
// is the larger of its intrinsic cost plus the frames' execution budgets and
// its calldata floor, the state reservation is the frames' state budget.
func FrameTxGasReservation(frames []Frame, sender common.Address) (execution, state uint64, err error) {
	intrinsicGas, err := FrameTxIntrinsicGas(frames, sender)
	if err != nil {
		return 0, 0, err
	}
	floorGas, err := FrameTxFloorGas(frames)
	if err != nil {
		return 0, 0, err
	}
	executionGas, stateGas := FrameTxBudgetTotals(frames)
	if gomath.MaxUint64-intrinsicGas < executionGas {
		return 0, 0, errors.New("gas uint64 overflow")
	}
	return max(intrinsicGas+executionGas, floorGas), stateGas, nil
}

// FrameTxFeeBudget checks that maxFee covers maxGas and blobGas at the
// block's base fees. maxCost includes the largest affordable tip up to
// tip * maxGas. GASPRICE spreads the tip over maxGas and adds baseFee.
// blobBaseFee may be nil if blobGas is zero.
func FrameTxFeeBudget(maxFee, tip *uint256.Int, maxGas, blobGas uint64, baseFee, blobBaseFee *uint256.Int) (maxCost, gasPrice *uint256.Int, ok bool) {
	required := new(uint256.Int).SetUint64(maxGas)
	if _, overflow := required.MulOverflow(required, baseFee); overflow {
		return nil, nil, false
	}
	if blobGas > 0 {
		blobFee := new(uint256.Int).SetUint64(blobGas)
		if _, overflow := blobFee.MulOverflow(blobFee, blobBaseFee); overflow {
			return nil, nil, false
		}
		if _, overflow := required.AddOverflow(required, blobFee); overflow {
			return nil, nil, false
		}
	}
	if maxFee.Lt(required) {
		return nil, nil, false
	}
	budgetLeft := new(uint256.Int).Sub(maxFee, required)
	priority := new(uint256.Int).SetUint64(maxGas)
	if _, overflow := priority.MulOverflow(priority, tip); overflow || priority.Gt(budgetLeft) {
		priority = budgetLeft
	}
	gasPrice = new(uint256.Int).Set(baseFee)
	if maxGas > 0 {
		gasPrice.Add(gasPrice, new(uint256.Int).Div(priority, uint256.NewInt(maxGas)))
	}
	return required.Add(required, priority), gasPrice, true
}
