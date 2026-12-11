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
	ChainID *uint256.Int
	// NonceKeys is reserved and must be empty: a later fork may let the
	// transaction take its replay protection from keyed nonce sequences
	// (EIP-8250). Reserving the list keeps the payload encoding and the
	// canonical signature hash unchanged when keys are allowed.
	NonceKeys           FrameNonceKeys
	Nonce               uint64
	Sender              common.Address
	Frames              []Frame
	Fees                Fees
	BlobVersionedHashes []common.Hash
}

// FrameNonceKeys is the reserved nonce key list of a frame transaction.
type FrameNonceKeys []*uint256.Int

// DecodeRLP decodes the nonce key list. The list must be empty under the
// current rules, so a non-empty one is rejected as soon as its first element
// is seen, without decoding it: the list would otherwise be the one unbounded
// allocation of a decoded frame transaction.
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

// ValidateStatic checks the static constraints of the frame transaction
// defined in EIP-8141. The checks run at transaction validation time, not
// at decode time, so a structurally well-formed but statically invalid
// frame transaction decodes successfully and is rejected when applied.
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
	for i, frame := range tx.Frames {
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
		// Proof frames lead the frame list, so every claim is verified
		// before any other frame executes. A proof frame sets no flags,
		// its state gas budget is zero, and its data starts with a claim
		// whose key is not zero.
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
		// The frames' total gas budget, over both dimensions, must fit the
		// encoding limit.
		if gomath.MaxUint64-totalFrameGas < frame.GasLimits.Execution {
			return fmt.Errorf("%w: total frame gas too high", ErrFrameTxInvalidFormat)
		}
		totalFrameGas += frame.GasLimits.Execution
		if gomath.MaxUint64-totalFrameGas < frame.GasLimits.State {
			return fmt.Errorf("%w: total frame gas too high", ErrFrameTxInvalidFormat)
		}
		totalFrameGas += frame.GasLimits.State

		// Execution approval is only allowed for frames that resolve to
		// the transaction sender.
		if frame.Flags&ApproveExecution != 0 && frame.ResolvedTarget(tx.Sender) != tx.Sender {
			return fmt.Errorf("%w: execution approval flag outside sender target", ErrFrameTxInvalidFormat)
		}

		// Atomic batches cannot contain VERIFY frames.
		if frame.Flags&AtomicBatchFlag != 0 {
			if frame.Mode == ModeVerify {
				return fmt.Errorf("%w: atomic batches cannot contain verify frames", ErrFrameTxInvalidFormat)
			}
			if i+1 >= len(tx.Frames) {
				return fmt.Errorf("%w: atomic batch flag set on last frame", ErrFrameTxInvalidFormat)
			}
			if tx.Frames[i+1].Mode == ModeVerify {
				return fmt.Errorf("%w: atomic batches cannot contain verify frames", ErrFrameTxInvalidFormat)
			}
		}

		// Approval scope is disallowed on every frame of an atomic batch,
		// including its terminating frame. A frame belongs to a batch when
		// it or its predecessor carries the flag.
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
			if !frame.Value.IsZero() {
				return fmt.Errorf("%w: expiry verifier frame with value", ErrFrameTxInvalidFormat)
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
	// The per-transaction gas cap of EIP-7825 bounds the execution
	// dimension alone: the intrinsic cost plus the frames' execution
	// budgets, with the calldata floor checked against the same cap. State
	// gas is bounded only by the encoding limit and the block's state gas
	// capacity.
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

// elidedFrame is the signature-hash view of a frame: the frame with the
// proof of a PROOF frame's data elided to the list of its claim and the
// proof's length.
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

// hash returns the identifying hash of the frame transaction, which binds
// its canonical signature hash to the witnesses in its proof frames: each
// proof frame contributes the keccak256 digest of its proof, in frame order,
// and the digests are hashed together into the witness hash. Replacing a
// proof therefore changes this hash even though the signature hash does not
// commit to it.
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

func (tx *FrameTx) copy() TxData {
	cpy := &FrameTx{
		NonceKeys:           make([]*uint256.Int, len(tx.NonceKeys)),
		Nonce:               tx.Nonce,
		Sender:              tx.Sender,
		Frames:              make([]Frame, len(tx.Frames)),
		BlobVersionedHashes: make([]common.Hash, len(tx.BlobVersionedHashes)),

		ChainID: new(uint256.Int),
		Fees: Fees{
			MaxFee:               new(uint256.Int),
			MaxPriorityFeePerGas: new(uint256.Int),
		},
	}
	for i, frame := range tx.Frames {
		var target *common.Address
		if frame.Target != nil {
			t := *frame.Target
			target = &t
		}
		value := new(uint256.Int)
		if frame.Value != nil {
			value.Set(frame.Value)
		}
		cpy.Frames[i] = Frame{
			Mode:      frame.Mode,
			Flags:     frame.Flags,
			Target:    target,
			GasLimits: frame.GasLimits,
			Value:     value,
			Data:      common.CopyBytes(frame.Data),
		}
	}
	for i, key := range tx.NonceKeys {
		if key != nil {
			cpy.NonceKeys[i] = new(uint256.Int).Set(key)
		}
	}
	copy(cpy.BlobVersionedHashes, tx.BlobVersionedHashes)
	if tx.ChainID != nil {
		cpy.ChainID.Set(tx.ChainID)
	}
	if tx.Fees.MaxFee != nil {
		cpy.Fees.MaxFee.Set(tx.Fees.MaxFee)
	}
	if tx.Fees.MaxPriorityFeePerGas != nil {
		cpy.Fees.MaxPriorityFeePerGas.Set(tx.Fees.MaxPriorityFeePerGas)
	}
	return cpy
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

// gasFeeCap returns the frame transaction's max_fee budget spread over its
// max_gas anchor: the highest per-gas price the transaction can pay if it
// uses all of its gas and carries no blobs. The budget itself caps the
// fee; this per-gas view only serves pricing that is expressed per gas.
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
	if tip.Cmp(tx.gasTipCap()) > 0 {
		tip.Set(tx.gasTipCap())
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
	if tx.ChainID == nil || tx.Fees.MaxFee == nil || tx.Fees.MaxPriorityFeePerGas == nil {
		return ErrFrameTxInvalidFormat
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
		Data:          f.Data,
	}
	if f.Value != nil {
		enc.Value = (*math.HexOrDecimal256)(f.Value.ToBig())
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

// Limits is the gas budget pair of a frame, one per gas dimension.
// The two budgets are independent: neither dimension can fund charges of the
// other, and unused gas in one is not available to the other. It encodes as
// the nested `limits = [execution, state]` list of the frame payload.
type Limits struct {
	Execution uint64
	State     uint64
}

// Claim is the claim of a PROOF frame, (verifier, key, msg): the verifier,
// the frame's resolved target left-padded to 32 bytes, attests that key
// authorizes msg. For a signature scheme, key identifies the signer and msg
// is the signed digest.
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

// ResolveClaim splits a statically valid PROOF frame's data into its key,
// msg and proof, substituting the canonical signature hash for a zero msg.
func (f *Frame) ResolveClaim(sigHash common.Hash) (key, msg common.Hash, proof []byte) {
	key = common.Hash(f.Data[:common.HashLength])
	msg = common.Hash(f.Data[common.HashLength:params.FrameTxClaimLength])
	if msg == (common.Hash{}) {
		msg = sigHash
	}
	return key, msg, f.Data[params.FrameTxClaimLength:]
}

// Claim returns the claim of a PROOF frame resolved against the sender and
// the canonical signature hash.
func (f *Frame) Claim(sender common.Address, sigHash common.Hash) Claim {
	key, msg, _ := f.ResolveClaim(sigHash)
	return Claim{Verifier: AddressClaimKey(f.ResolvedTarget(sender)), Key: key, Msg: msg}
}

// FrameTxClaims collects the claims the proof frames of a frame transaction
// prove, as HASCLAIM tests them: the result depends only on the set of
// claims, not on their order, on how many prove the same claim, or on their
// proofs.
func FrameTxClaims(frames []Frame, sender common.Address, sigHash common.Hash) map[Claim]struct{} {
	var claims map[Claim]struct{}
	for i := range frames {
		if frames[i].Mode != ModeProof {
			break // Proof frames lead the frame list.
		}
		if claims == nil {
			claims = make(map[Claim]struct{})
		}
		claims[frames[i].Claim(sender, sigHash)] = struct{}{}
	}
	return claims
}

// Fees groups the fee parameters of a frame transaction, encoded as
// the nested `fees` list of the transaction payload.
type Fees struct {
	MaxFee               *uint256.Int // total wei budget for execution, state and blob gas
	MaxPriorityFeePerGas *uint256.Int
}

// frameTxChargedData measures the byte fields priced as calldata, the data
// of every frame, returning their total length and the number of zero bytes
// among them. The proof of a PROOF frame counts as non-zero whatever its
// value: the canonical signature hash commits only to its length.
func frameTxChargedData(frames []Frame) (length, zeros uint64) {
	for i := range frames {
		data := frames[i].Data
		length += uint64(len(data))
		if frames[i].Mode == ModeProof {
			data, _ = splitProofData(data)
		}
		zeros += uint64(bytes.Count(data, []byte{0}))
	}
	return length, zeros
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

// frameTxMandatoryGas computes the costs a frame transaction always pays
// regardless of execution: the base cost, the per-frame cost, and the value
// transfer cost of each value-bearing frame with an explicit target other
// than the sender.
func frameTxMandatoryGas(frames []Frame, sender common.Address) uint64 {
	gas := params.FrameTxIntrinsicGas + uint64(len(frames))*params.FrameTxPerFrameGas
	for i := range frames {
		frame := &frames[i]
		if frame.Value != nil && !frame.Value.IsZero() && frame.Target != nil && *frame.Target != sender {
			gas += params.TxValueCost2780
		}
	}
	return gas
}

// FrameTxIntrinsicGas computes the intrinsic execution gas of an EIP-8141
// frame transaction: the mandatory costs plus the standard calldata cost of
// the frames' data. Unlike other transaction types there is no recipient
// component: target access is paid during frame execution from each frame's
// own execution gas budget, and verifying a proof from its proof frame's.
func FrameTxIntrinsicGas(frames []Frame, sender common.Address) (uint64, error) {
	gas := frameTxMandatoryGas(frames, sender)
	dataLen, z := frameTxChargedData(frames)
	if dataLen > 0 {
		nz := dataLen - z
		// Frame transactions exist only post-Istanbul.
		nonZeroGas := params.TxDataNonZeroGasEIP2028
		if (gomath.MaxUint64-gas)/nonZeroGas < nz {
			return 0, errors.New("gas uint64 overflow")
		}
		gas += nz * nonZeroGas
		if (gomath.MaxUint64-gas)/params.TxDataZeroGas < z {
			return 0, errors.New("gas uint64 overflow")
		}
		gas += z * params.TxDataZeroGas
	}
	return gas, nil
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

// FrameTxFloorGas computes the calldata floor of a frame transaction per
// EIP-8141: the base cost plus every byte of every frame, as encoded in the
// transaction payload, at the floor cost per byte. The per-frame and value
// transfer costs price work, not bytes, and stay out of it.
func FrameTxFloorGas(frames []Frame) (uint64, error) {
	contentBytes := frameTxContentBytes(frames)
	if gomath.MaxUint64/params.FrameTxFloorGasPerByte < contentBytes {
		return 0, errors.New("gas uint64 overflow")
	}
	dataGas := contentBytes * params.FrameTxFloorGasPerByte
	if gomath.MaxUint64-params.FrameTxIntrinsicGas < dataGas {
		return 0, errors.New("gas uint64 overflow")
	}
	return params.FrameTxIntrinsicGas + dataGas, nil
}

// FrameTxStandardGasLimit computes the settlement anchor of a frame
// transaction: its intrinsic execution gas plus the sum of the frames' gas
// budgets in both dimensions.
func FrameTxStandardGasLimit(frames []Frame, sender common.Address) (uint64, error) {
	intrinsicGas, err := FrameTxIntrinsicGas(frames, sender)
	if err != nil {
		return 0, err
	}
	executionGas, stateGas := FrameTxBudgetTotals(frames)
	total := intrinsicGas
	for _, budget := range []uint64{executionGas, stateGas} {
		if gomath.MaxUint64-total < budget {
			return 0, errors.New("gas uint64 overflow")
		}
		total += budget
	}
	return total, nil
}

// FrameTxMaxGas computes the inclusion anchor of a frame transaction: the
// larger of its standard gas limit and its calldata floor plus the frames'
// total state gas budget. The fee budget must cover this anchor at the base
// fee.
func FrameTxMaxGas(frames []Frame, sender common.Address) (uint64, error) {
	standard, err := FrameTxStandardGasLimit(frames, sender)
	if err != nil {
		return 0, err
	}
	floorGas, err := FrameTxFloorGas(frames)
	if err != nil {
		return 0, err
	}
	_, stateGas := FrameTxBudgetTotals(frames)
	if gomath.MaxUint64-floorGas < stateGas {
		return 0, errors.New("gas uint64 overflow")
	}
	return max(standard, floorGas+stateGas), nil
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

// FrameTxFeeBudget checks a frame transaction's max_fee budget against the
// base fees of the including block (EIP-8141). The budget covers execution,
// state and blob gas together and must cover their worst case at these base
// fees, required_max_fee = maxGas * baseFee + blobGas * blobBaseFee; ok
// reports whether it does. maxCost, escrowed from the payer on payment
// approval, is that worst case plus the largest tip the rest of the budget
// allows, the priority fee per gas on every unit of maxGas at most. gasPrice
// is the price GASPRICE reports: the base fee plus that tip spread over
// maxGas. blobBaseFee may be nil if blobGas is zero.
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
