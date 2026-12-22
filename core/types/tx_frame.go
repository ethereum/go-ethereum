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
	"crypto/sha3"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	gomath "math"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/common/math"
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
}

// FrameNonceKeys is the RLP encoding of the reserved nonce key list of a frame
// transaction, or nil if the list is empty.
//
// A list with keys is rejected by ValidateStatic, not while decoding: a synced
// block whose body doesn't decode is never found invalid, the peer serving it is
// dropped instead. Keeping the keys encoded bounds their memory by their size on
// the wire.
type FrameNonceKeys []byte

// EncodeRLP implements rlp.Encoder.
func (keys FrameNonceKeys) EncodeRLP(w io.Writer) error {
	if len(keys) == 0 {
		keys = rlp.EmptyList
	}
	_, err := w.Write(keys)
	return err
}

// DecodeRLP implements rlp.Decoder.
func (keys *FrameNonceKeys) DecodeRLP(s *rlp.Stream) error {
	kind, size, err := s.Kind()
	if err != nil {
		return err
	}
	if kind != rlp.List {
		return rlp.ErrExpectedList
	}
	if size == 0 {
		*keys = nil
		if _, err := s.List(); err != nil {
			return err
		}
		return s.ListEnd()
	}
	*keys, err = s.Raw()
	return err
}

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
	if tx.Fees.MaxFee.BitLen() > 128 || tx.Fees.MaxPriorityFeePerGas.BitLen() > 128 {
		return fmt.Errorf("%w: fees must fit in 128 bits", ErrFrameTxInvalidFormat)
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
		return fmt.Errorf("%w: nonce keys must be empty", ErrFrameTxInvalidFormat)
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
			if _, err := claimLength(frame.Data); err != nil {
				return fmt.Errorf("%w: %v", ErrFrameTxInvalidFormat, err)
			}
		}
		// The frame budgets alone must fit the total gas cap of EIP-8037, which
		// also keeps the sums below from overflowing.
		remaining := params.MaxTxTotalGas - totalFrameGas
		if frame.GasLimits.Execution > remaining || frame.GasLimits.State > remaining-frame.GasLimits.Execution {
			return fmt.Errorf("%w: transaction gas limit too high (cap: %d)", ErrFrameTxInvalidFormat, params.MaxTxTotalGas)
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
	// EIP-7825 caps execution including the floor; EIP-8037 caps both
	// reservations together.
	execution, state, err := FrameTxGasReservation(tx.Frames, tx.Sender)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrFrameTxInvalidFormat, err)
	}
	if execution > params.MaxTxGas {
		return fmt.Errorf("%w: transaction gas limit too high (cap: %d, derived execution gas: %d)", ErrFrameTxInvalidFormat, params.MaxTxGas, execution)
	}
	if state > params.MaxTxTotalGas-execution {
		return fmt.Errorf("%w: transaction gas limit too high (cap: %d, execution: %d, state: %d)", ErrFrameTxInvalidFormat, params.MaxTxTotalGas, execution, state)
	}
	return nil
}

// sigHash returns the canonical signature hash of the frame transaction, the
// first 32 bytes of its 40-byte signature hash.
func (tx *FrameTx) sigHash(chainID *big.Int) common.Hash {
	h := tx.sigHash40(chainID)
	return common.Hash(h[:common.HashLength])
}

// sigHash40 returns the 40-byte signature hash of the frame transaction, the
// SHAKE256 hash of its encoding with the proof of every PROOF frame elided and
// replaced by its byte length, so a proof over the hash can commit to its own
// size without containing itself.
func (tx *FrameTx) sigHash40(chainID *big.Int) (h [40]byte) {
	if chainID == nil {
		chainID = tx.chainID()
	}
	frames := tx.Frames
	copied := false
	for i := range frames {
		if frames[i].Mode != ModeProof || frames[i].Flags&ElidedFlag != 0 {
			continue
		}
		data := frames[i].Data
		n, err := claimLength(data)
		if err != nil {
			continue // Malformed claims are rejected before execution.
		}
		if !copied {
			frames = slices.Clone(frames)
			copied = true
		}
		elided := make([]byte, n+4)
		copy(elided, data[:n])
		binary.BigEndian.PutUint32(elided[n:], uint32(len(data)-n))
		frames[i].Flags |= ElidedFlag
		frames[i].Data = elided
	}
	shake := sha3.NewSHAKE256()
	shake.Write([]byte{FrameTxType})
	rlp.Encode(shake, []any{
		chainID,
		tx.NonceKeys,
		tx.Nonce,
		tx.Sender,
		frames,
		tx.Fees,
		tx.BlobVersionedHashes,
	})
	shake.Read(h[:])
	return h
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
	cpy.NonceKeys = common.CopyBytes(tx.NonceKeys)
	cpy.BlobVersionedHashes = append([]common.Hash{}, tx.BlobVersionedHashes...)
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
// The budget itself, not this price, caps the fee. With blobs it is only an
// upper bound: max_fee pays for them too, at a price that depends on the block.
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

// effectiveGasPrice can't deduct the blob fees from the budget, as it doesn't
// know their price. Transaction.EffectiveGasPrice does, and uses this only for
// a budget that doesn't cover the block's base fees.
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
	return rlp.Encode(b, tx)
}

func (tx *FrameTx) decode(input []byte) error {
	if err := rlp.DecodeBytes(input, tx); err != nil {
		return fmt.Errorf("%w: %v", ErrFrameTxInvalidFormat, err)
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
	ElidedFlag                 uint64 = 0x40 // Only valid in a signing preimage.
)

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
		Value:         (*math.HexOrDecimal256)(copyFrameInt(f.Value).ToBig()),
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

// Claim records a verifier's attestation that key authorizes msg. Claim holds
// the resolved claim, k || m || key || msg, as compared by HASCLAIM.
type Claim struct {
	Verifier common.Address
	Claim    string
}

// Secp256k1Claim returns the claim that signer signed msg, as proven to the
// SECP256K1_VERIFIER: the address left-padded to a 32-byte key.
func Secp256k1Claim(signer common.Address, msg common.Hash) []byte {
	claim := []byte{common.HashLength, common.HashLength}
	claim = append(claim, common.LeftPadBytes(signer[:], common.HashLength)...)
	return append(claim, msg[:]...)
}

// claimLength returns the length of the claim, k || m || key || msg, leading
// a PROOF frame's data, after checking its key and message lengths and that
// its key is not zero.
func claimLength(data []byte) (int, error) {
	if len(data) < 2 {
		return 0, errors.New("proof frame data must hold a claim")
	}
	k, m := int(data[0]), int(data[1])
	if k < params.FrameTxClaimFieldMin || k > params.FrameTxClaimFieldMax || m < params.FrameTxClaimFieldMin || m > params.FrameTxClaimFieldMax {
		return 0, errors.New("claim key or message length out of range")
	}
	if len(data) < 2+k+m {
		return 0, errors.New("proof frame data must hold a claim")
	}
	if isZeroBytes(data[2 : 2+k]) {
		return 0, errors.New("proof frame key cannot be zero")
	}
	return 2 + k + m, nil
}

func isZeroBytes(b []byte) bool {
	return bytes.Count(b, []byte{0}) == len(b)
}

// splitProofData splits a PROOF frame's data into its claim and proof. Data
// without a valid claim is statically invalid and has no proof to elide.
func splitProofData(data []byte) (claim, proof []byte) {
	n, err := claimLength(data)
	if err != nil {
		return data, nil
	}
	return data[:n], data[n:]
}

// ResolveClaim returns the claim leading data, k || m || key || msg, with a
// zero msg of 32 or 40 bytes replaced by the signature hash of that length.
// Every other msg is literal.
func ResolveClaim(data []byte, sigHash [40]byte) ([]byte, error) {
	n, err := claimLength(data)
	if err != nil {
		return nil, err
	}
	start, m := 2+int(data[0]), int(data[1])
	if (m == common.HashLength || m == len(sigHash)) && isZeroBytes(data[start:n]) {
		return append(bytes.Clone(data[:start]), sigHash[:m]...), nil
	}
	return data[:n:n], nil
}

// VerifierInput returns the input of a statically valid PROOF frame's
// verifier: its resolved claim followed by its proof.
func (f *Frame) VerifierInput(sigHash [40]byte) []byte {
	claim, err := ResolveClaim(f.Data, sigHash)
	if err != nil {
		return f.Data
	}
	return append(claim, f.Data[len(claim):]...)
}

// FrameTxClaims returns the set of claims tested by HASCLAIM.
func FrameTxClaims(frames []Frame, sender common.Address, sigHash [40]byte) map[Claim]struct{} {
	var claims map[Claim]struct{}
	for i := range frames {
		if frames[i].Mode != ModeProof {
			break // Proof frames lead the frame list.
		}
		claim, err := ResolveClaim(frames[i].Data, sigHash)
		if err != nil {
			continue // statically invalid, so never executed
		}
		if claims == nil {
			claims = make(map[Claim]struct{})
		}
		claims[Claim{Verifier: frames[i].ResolvedTarget(sender), Claim: string(claim)}] = struct{}{}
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

// FrameTxFloorGas prices the RLP wire size without encoding or copying data.
// Only the proof bytes of an explicitly targeted protocol verifier are discounted.
func FrameTxFloorGas(frames []Frame) (uint64, error) {
	gas := params.FrameTxIntrinsicGas
	for i := range frames {
		f := &frames[i]
		targetSize, valueSize := uint64(1), uint64(1)
		if f.Target != nil {
			targetSize += common.AddressLength
		}
		if f.Value != nil && f.Value.BitLen() > 7 {
			valueSize += uint64(f.Value.ByteLen())
		}
		limits := rlp.ListSize(uint64(rlp.IntSize(f.GasLimits.Execution) + rlp.IntSize(f.GasLimits.State)))
		size := rlp.ListSize(uint64(rlp.IntSize(f.Mode)+rlp.IntSize(f.Flags)) + targetSize + limits + valueSize + rlp.BytesSize(f.Data))
		var proofs uint64
		if f.Mode == ModeProof && f.Target != nil && (*f.Target == params.Secp256k1VerifierAddress || *f.Target == params.LeanSphincsVerifierAddress) {
			n, err := claimLength(f.Data)
			if err != nil {
				return 0, err
			}
			proofs = uint64(len(f.Data) - n)
		}
		if size-proofs > (gomath.MaxUint64-gas)/params.FrameTxFloorGasPerByte {
			return 0, errors.New("gas uint64 overflow")
		}
		gas += (size - proofs) * params.FrameTxFloorGasPerByte
		if proofs > (gomath.MaxUint64-gas)/params.ProofFloorGasPerByte {
			return 0, errors.New("gas uint64 overflow")
		}
		gas += proofs * params.ProofFloorGasPerByte
	}
	return gas, nil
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

// EffectiveGasPrice returns the price per gas a transaction pays in a block with
// the given base fee and blob base fee. For frame transactions it is the
// GASPRICE of EIP-8141, which deducts the blob fees from the max_fee budget
// before spreading the remaining tip over max_gas. For every other transaction
// it is min(gasTipCap + baseFee, gasFeeCap), and blobBaseFee is ignored.
func (tx *Transaction) EffectiveGasPrice(baseFee, blobBaseFee *big.Int) *big.Int {
	frametx, ok := tx.inner.(*FrameTx)
	if !ok || baseFee == nil {
		return tx.inner.effectiveGasPrice(new(big.Int), baseFee)
	}
	base, overflow := uint256.FromBig(baseFee)
	if overflow {
		return tx.inner.effectiveGasPrice(new(big.Int), baseFee)
	}
	blobBase := new(uint256.Int)
	if blobBaseFee != nil {
		if blobBase, overflow = uint256.FromBig(blobBaseFee); overflow {
			return tx.inner.effectiveGasPrice(new(big.Int), baseFee)
		}
	}
	maxFee, tip := frametx.Fees.MaxFee, frametx.Fees.MaxPriorityFeePerGas
	if maxFee == nil {
		maxFee = new(uint256.Int)
	}
	if tip == nil {
		tip = new(uint256.Int)
	}
	_, gasPrice, ok := FrameTxFeeBudget(maxFee, tip, frametx.gas(), tx.BlobGas(), base, blobBase)
	if !ok {
		// The budget doesn't cover the block's base fees, so the transaction
		// can't have been included. Fall back to the budget spread over gas.
		return tx.inner.effectiveGasPrice(new(big.Int), baseFee)
	}
	return gasPrice.ToBig()
}

// FrameTxPriorityFeePaid returns the settled priority fee in wei credited to
// the coinbase for a frame transaction using gasUsed gas, per EIP-8141:
// priority_fee_paid = min(max_priority_fee_per_gas * gas_used, max_cost - base_fee_paid).
func (tx *Transaction) FrameTxPriorityFeePaid(gasUsed uint64, baseFee, blobBaseFee *big.Int) (*big.Int, bool) {
	frametx, ok := tx.inner.(*FrameTx)
	if !ok || baseFee == nil {
		return nil, false
	}
	base, overflow := uint256.FromBig(baseFee)
	if overflow {
		return nil, false
	}
	blobBase := new(uint256.Int)
	if blobBaseFee != nil {
		if blobBase, overflow = uint256.FromBig(blobBaseFee); overflow {
			return nil, false
		}
	}
	maxFee, tip := frametx.Fees.MaxFee, frametx.Fees.MaxPriorityFeePerGas
	if maxFee == nil {
		maxFee = new(uint256.Int)
	}
	if tip == nil {
		tip = new(uint256.Int)
	}
	blobGas := tx.BlobGas()
	maxCost, _, ok := FrameTxFeeBudget(maxFee, tip, frametx.gas(), blobGas, base, blobBase)
	if !ok {
		return nil, false
	}
	baseFeePaid := new(uint256.Int).Mul(new(uint256.Int).SetUint64(gasUsed), base)
	if blobGas > 0 {
		baseFeePaid.Add(baseFeePaid, new(uint256.Int).Mul(new(uint256.Int).SetUint64(blobGas), blobBase))
	}
	if maxCost.Lt(baseFeePaid) {
		return new(big.Int), true
	}
	remaining := new(uint256.Int).Sub(maxCost, baseFeePaid)
	priority := new(uint256.Int).Mul(tip, new(uint256.Int).SetUint64(gasUsed))
	if priority.Gt(remaining) {
		priority = remaining
	}
	return priority.ToBig(), true
}
