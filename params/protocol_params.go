// Copyright 2015 The go-ethereum Authors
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

package params

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
)

const (
	GasLimitBoundDivisor uint64 = 1024               // The bound divisor of the gas limit, used in update calculations.
	MinGasLimit          uint64 = 5000               // Minimum the gas limit may ever be.
	MaxGasLimit          uint64 = 0x7fffffffffffffff // Maximum the gas limit (2^63-1).
	GenesisGasLimit      uint64 = 4712388            // Gas limit of the Genesis block.

	MaxTxGas      uint64 = 1 << 24   // Maximum transaction gas limit after eip-7825 (16,777,216).
	MaxTxTotalGas uint64 = 1<<32 - 1 // Maximum total transaction gas limit after eip-8037 (4,294,967,295).

	FrameTxIntrinsicGas    uint64 = 12000 // Base intrinsic cost of an EIP-8141 frame transaction (EIP-2780 TX_BASE_COST).
	FrameTxPerFrameGas     uint64 = 475   // Fixed cost per frame in an EIP-8141 frame transaction.
	FrameTxFloorGasPerByte uint64 = 64    // Calldata floor cost per encoded frame byte of an EIP-8141 frame transaction (FLOOR_GAS_PER_BYTE).
	FrameTxMaxFrames              = 64    // Maximum number of frames in an EIP-8141 frame transaction.
	FrameTxExpiryDataLen          = 8     // Required calldata length of an expiry verifier frame (EIP-8141).
	FrameTxClaimFieldMin          = 32    // Minimum length of the key and of the msg in a PROOF frame's claim (EIP-8141).
	FrameTxClaimFieldMax          = 64    // Maximum length of the key and of the msg in a PROOF frame's claim (EIP-8141).

	ProofFloorGasPerByte uint64 = 48 // Floor cost per proof byte for a protocol verifier.

	FrameTxSetDelegateSelector   byte = 0x00
	FrameTxSetDelegateDataLength      = 1 + common.AddressLength
	FrameTxSetKeySelector        byte = 0x01

	// Gas the protocol verifiers of EIP-8141 charge a PROOF frame on every
	// input, after the frame's entry access charge.
	Secp256k1VerifierGas   uint64 = 3000
	LeanSphincsVerifierGas uint64 = 23500

	// Sizes of the leanSPHINCS public key, PK.seed || PK.root, claimed by a
	// LEANSPHINCS_VERIFIER proof frame, and of the signature proving it (EIP-8141).
	LeanSphincsPublicKeyLength = 40
	LeanSphincsSignatureLength = 6772

	MaximumExtraDataSize  uint64 = 32    // Maximum size extra data may be after Genesis.
	CallValueTransferGas  uint64 = 9000  // Paid for CALL when the value transfer is non-zero.
	CallNewAccountGas     uint64 = 25000 // Paid for CALL when the destination address didn't exist prior.
	TxGas                 uint64 = 21000 // Per transaction not creating a contract. NOTE: Not payable on data of calls between transactions.
	TxGasContractCreation uint64 = 53000 // Per transaction that creates a contract. NOTE: Not payable on data of calls between transactions.
	TxDataZeroGas         uint64 = 4     // Per byte of data attached to a transaction that equals zero. NOTE: Not payable on data of calls between transactions.
	QuadCoeffDiv          uint64 = 512   // Divisor for the quadratic particle of the memory cost equation.
	LogDataGas            uint64 = 8     // Per byte in a LOG* operation's data.
	CallStipend           uint64 = 2300  // Free gas given at beginning of call.

	Keccak256Gas     uint64 = 30 // Once per KECCAK256 operation.
	Keccak256WordGas uint64 = 6  // Once per word of the KECCAK256 operation's data.
	InitCodeWordGas  uint64 = 2  // Once per word of the init code when creating a contract.

	SstoreSetGas    uint64 = 20000 // Once per SSTORE operation.
	SstoreResetGas  uint64 = 5000  // Once per SSTORE operation if the zeroness changes from zero.
	SstoreClearGas  uint64 = 5000  // Once per SSTORE operation if the zeroness doesn't change.
	SstoreRefundGas uint64 = 15000 // Once per SSTORE operation if the zeroness changes to zero.

	NetSstoreNoopGas  uint64 = 200   // Once per SSTORE operation if the value doesn't change.
	NetSstoreInitGas  uint64 = 20000 // Once per SSTORE operation from clean zero.
	NetSstoreCleanGas uint64 = 5000  // Once per SSTORE operation from clean non-zero.
	NetSstoreDirtyGas uint64 = 200   // Once per SSTORE operation from dirty.

	NetSstoreClearRefund      uint64 = 15000 // Once per SSTORE operation for clearing an originally existing storage slot
	NetSstoreResetRefund      uint64 = 4800  // Once per SSTORE operation for resetting to the original non-zero value
	NetSstoreResetClearRefund uint64 = 19800 // Once per SSTORE operation for resetting to the original zero value

	SstoreSentryGasEIP2200            uint64 = 2300  // Minimum gas required to be present for an SSTORE call, not consumed
	SstoreSetGasEIP2200               uint64 = 20000 // Once per SSTORE operation from clean zero to non-zero
	SstoreResetGasEIP2200             uint64 = 5000  // Once per SSTORE operation from clean non-zero to something else
	SstoreClearsScheduleRefundEIP2200 uint64 = 15000 // Once per SSTORE operation for clearing an originally existing storage slot

	ColdAccountAccessCostEIP2929 = uint64(2600) // COLD_ACCOUNT_ACCESS_COST
	ColdSloadCostEIP2929         = uint64(2100) // COLD_SLOAD_COST
	WarmStorageReadCostEIP2929   = uint64(100)  // WARM_STORAGE_READ_COST

	// In EIP-2200: SstoreResetGas was 5000.
	// In EIP-2929: SstoreResetGas was changed to '5000 - COLD_SLOAD_COST'.
	// In EIP-3529: SSTORE_CLEARS_SCHEDULE is defined as SSTORE_RESET_GAS + ACCESS_LIST_STORAGE_KEY_COST
	// Which becomes: 5000 - 2100 + 1900 = 4800
	SstoreClearsScheduleRefundEIP3529 uint64 = SstoreResetGasEIP2200 - ColdSloadCostEIP2929 + TxAccessListStorageKeyGas

	JumpdestGas uint64 = 1 // Once per JUMPDEST operation.

	CreateDataGas         uint64 = 200   //
	CallCreateDepth       uint64 = 1024  // Maximum depth of call/create stack.
	ExpGas                uint64 = 10    // Once per EXP instruction
	LogGas                uint64 = 375   // Per LOG* operation.
	CopyGas               uint64 = 3     //	Multiplied by the number of 32-byte words that are copied (round up) for any *COPY operation and added.
	StackLimit            uint64 = 1024  // Maximum size of VM stack allowed.
	LogTopicGas           uint64 = 375   // Multiplied by the * of the LOG*, per LOG transaction. e.g. LOG0 incurs 0 * c_txLogTopicGas, LOG4 incurs 4 * c_txLogTopicGas.
	CreateGas             uint64 = 32000 // Once per CREATE operation & contract-creation transaction.
	Create2Gas            uint64 = 32000 // Once per CREATE2 operation
	SelfdestructRefundGas uint64 = 24000 // Refunded following a selfdestruct operation.
	MemoryGas             uint64 = 3     // Times the address of the (highest referenced byte in memory + 1). NOTE: referencing happens on read, write and in instructions such as RETURN and CALL.

	TxDataNonZeroGasFrontier  uint64 = 68    // Per byte of data attached to a transaction that is not equal to zero. NOTE: Not payable on data of calls between transactions.
	TxDataNonZeroGasEIP2028   uint64 = 16    // Per byte of non zero data attached to a transaction after EIP 2028 (part in Istanbul)
	TxTokenPerNonZeroByte     uint64 = 4     // Token cost per non-zero byte as specified by EIP-7623.
	TxCostFloorPerToken       uint64 = 10    // Cost floor per byte of data as specified by EIP-7623.
	TxCostFloorPerToken7976   uint64 = 16    // Cost floor per byte of data as specified by EIP-7976.
	TxAccessListAddressGas    uint64 = 2400  // Per address specified in EIP 2930 access list
	TxAccessListStorageKeyGas uint64 = 1900  // Per storage key specified in EIP 2930 access list
	TxAuthTupleGas            uint64 = 12500 // Per auth tuple code specified in EIP-7702

	// ExecutionPerAuthBaseCost is the state-independent per-authorization floor,
	// defined in EIP-8037 as the sum of:
	//
	// - Calldata cost for the authorization tuple
	// - ECDSA recovery of the authority address
	// - Cold authority access (COLD_ACCOUNT_ACCESS)
	// - Warm writes to the authority account
	ExecutionPerAuthBaseCost uint64 = 7816

	// EIP-2780: resource-based intrinsic transaction gas.
	TxBaseCost2780  uint64 = 12000
	TxValueCost2780 uint64 = 6000

	// EIP-8038: state-access gas cost update (Amsterdam).
	ColdAccountAccessAmsterdam         uint64 = 3000  // COLD_ACCOUNT_ACCESS: cold touch of an account
	WarmAccountAccessAmsterdam         uint64 = 100   // WARM_ACCESS: warm touch of an account
	AccountWriteAmsterdam              uint64 = 9000  // ACCOUNT_WRITE: surcharge for first-time write to an account
	CallValueTransferAmsterdam         uint64 = 11300 // CALL_VALUE = ACCOUNT_WRITE + CallStipend (2300)
	ColdStorageAccessAmsterdam         uint64 = 2100  // COLD_STORAGE_ACCESS: cold touch of a storage slot
	WarmStorageAccessAmsterdam         uint64 = 100   // WARM_STORAGE_ACCESS: warm touch of a storage slot
	StorageWriteAmsterdam              uint64 = 10000 // STORAGE_WRITE: surcharge for first-time write to a storage slot
	StorageClearRefundAmsterdam        uint64 = 11616 // STORAGE_CLEAR_REFUND: refund for clearing a storage slot
	CreateAccessAmsterdam              uint64 = 12000 // CREATE_ACCESS = ACCOUNT_WRITE + COLD_ACCOUNT_ACCESS
	TxAccessListAddressGasAmsterdam    uint64 = 2900  // ACCESS_LIST_ADDRESS_COST
	TxAccessListStorageKeyGasAmsterdam uint64 = 2000  // ACCESS_LIST_STORAGE_KEY_COST

	// SetSelfDelegateWriteGas is the EIP-7851 charge for changing the delegation indicator.
	SetSelfDelegateWriteGas uint64 = AccountWriteAmsterdam

	// These have been changed during the course of the chain
	CallGasFrontier              uint64 = 40  // Once per CALL operation & message call transaction.
	CallGasEIP150                uint64 = 700 // Static portion of gas for CALL-derivates after EIP 150 (Tangerine)
	BalanceGasFrontier           uint64 = 20  // The cost of a BALANCE operation
	BalanceGasEIP150             uint64 = 400 // The cost of a BALANCE operation after Tangerine
	BalanceGasEIP1884            uint64 = 700 // The cost of a BALANCE operation after EIP 1884 (part of Istanbul)
	ExtcodeSizeGasFrontier       uint64 = 20  // Cost of EXTCODESIZE before EIP 150 (Tangerine)
	ExtcodeSizeGasEIP150         uint64 = 700 // Cost of EXTCODESIZE after EIP 150 (Tangerine)
	SloadGasFrontier             uint64 = 50
	SloadGasEIP150               uint64 = 200
	SloadGasEIP1884              uint64 = 800  // Cost of SLOAD after EIP 1884 (part of Istanbul)
	SloadGasEIP2200              uint64 = 800  // Cost of SLOAD after EIP 2200 (part of Istanbul)
	ExtcodeHashGasConstantinople uint64 = 400  // Cost of EXTCODEHASH (introduced in Constantinople)
	ExtcodeHashGasEIP1884        uint64 = 700  // Cost of EXTCODEHASH after EIP 1884 (part in Istanbul)
	SelfdestructGasEIP150        uint64 = 5000 // Cost of SELFDESTRUCT post EIP 150 (Tangerine)

	// EXP has a dynamic portion depending on the size of the exponent
	ExpByteFrontier uint64 = 10 // was set to 10 in Frontier
	ExpByteEIP158   uint64 = 50 // was raised to 50 during Eip158 (Spurious Dragon)

	// Extcodecopy has a dynamic AND a static cost. This represents only the
	// static portion of the gas. It was changed during EIP 150 (Tangerine)
	ExtcodeCopyBaseFrontier uint64 = 20
	ExtcodeCopyBaseEIP150   uint64 = 700

	// CreateBySelfdestructGas is used when the refunded account is one that does
	// not exist. This logic is similar to call.
	// Introduced in Tangerine Whistle (Eip 150)
	CreateBySelfdestructGas uint64 = 25000

	DefaultBaseFeeChangeDenominator = 8          // Bounds the amount the base fee can change between blocks.
	DefaultElasticityMultiplier     = 2          // Bounds the maximum gas limit an EIP-1559 block may have.
	InitialBaseFee                  = 1000000000 // Initial base fee for EIP-1559 blocks.

	MaxCodeSize              = 24576                    // Maximum bytecode to permit for a contract
	MaxInitCodeSize          = 2 * MaxCodeSize          // Maximum initcode to permit in a creation transaction and create instructions
	MaxCodeSizeAmsterdam     = 65536                    // Maximum bytecode to permit for a contract post Amsterdam
	MaxInitCodeSizeAmsterdam = 2 * MaxCodeSizeAmsterdam // Maximum initcode to permit in a creation transaction and create instructions post Amsterdam

	// Precompiled contract gas prices

	EcrecoverGas        uint64 = 3000 // Elliptic curve sender recovery gas price
	Sha256BaseGas       uint64 = 60   // Base price for a SHA256 operation
	Sha256PerWordGas    uint64 = 12   // Per-word price for a SHA256 operation
	Ripemd160BaseGas    uint64 = 600  // Base price for a RIPEMD160 operation
	Ripemd160PerWordGas uint64 = 120  // Per-word price for a RIPEMD160 operation
	IdentityBaseGas     uint64 = 15   // Base price for a data copy operation
	IdentityPerWordGas  uint64 = 3    // Per-work price for a data copy operation

	EcrecoverGasEIP8151 uint64 = 2800 // Base price before the recovered account's code check

	Bn256AddGasByzantium             uint64 = 500    // Byzantium gas needed for an elliptic curve addition
	Bn256AddGasIstanbul              uint64 = 150    // Gas needed for an elliptic curve addition
	Bn256ScalarMulGasByzantium       uint64 = 40000  // Byzantium gas needed for an elliptic curve scalar multiplication
	Bn256ScalarMulGasIstanbul        uint64 = 6000   // Gas needed for an elliptic curve scalar multiplication
	Bn256PairingBaseGasByzantium     uint64 = 100000 // Byzantium base price for an elliptic curve pairing check
	Bn256PairingBaseGasIstanbul      uint64 = 45000  // Base price for an elliptic curve pairing check
	Bn256PairingPerPointGasByzantium uint64 = 80000  // Byzantium per-point price for an elliptic curve pairing check
	Bn256PairingPerPointGasIstanbul  uint64 = 34000  // Per-point price for an elliptic curve pairing check

	Bls12381G1AddGas          uint64 = 375   // Price for BLS12-381 elliptic curve G1 point addition
	Bls12381G1MulGas          uint64 = 12000 // Price for BLS12-381 elliptic curve G1 point scalar multiplication
	Bls12381G2AddGas          uint64 = 600   // Price for BLS12-381 elliptic curve G2 point addition
	Bls12381G2MulGas          uint64 = 22500 // Price for BLS12-381 elliptic curve G2 point scalar multiplication
	Bls12381PairingBaseGas    uint64 = 37700 // Base gas price for BLS12-381 elliptic curve pairing check
	Bls12381PairingPerPairGas uint64 = 32600 // Per-point pair gas price for BLS12-381 elliptic curve pairing check
	Bls12381MapG1Gas          uint64 = 5500  // Gas price for BLS12-381 mapping field element to G1 operation
	Bls12381MapG2Gas          uint64 = 23800 // Gas price for BLS12-381 mapping field element to G2 operation

	P256VerifyGas uint64 = 6900 // secp256r1 elliptic curve signature verifier gas price

	// The Refund Quotient is the cap on how much of the used gas can be refunded. Before EIP-3529,
	// up to half the consumed gas could be refunded. Redefined as 1/5th in EIP-3529
	RefundQuotient        uint64 = 2
	RefundQuotientEIP3529 uint64 = 5

	BlobTxBytesPerFieldElement         = 32      // Size in bytes of a field element
	BlobTxFieldElementsPerBlob         = 4096    // Number of field elements stored in a single data blob
	BlobTxBlobGasPerBlob               = 1 << 17 // Gas consumption of a single data blob (== blob byte size)
	BlobTxMinBlobGasprice              = 1       // Minimum gas price for data blobs
	BlobTxPointEvaluationPrecompileGas = 50000   // Gas price for the point evaluation precompile.
	BlobTxMaxBlobs                     = 6
	BlobBaseCost                       = 1 << 13 // Base execution gas cost for a blob.

	HistoryServeWindow = 8191 // Number of blocks to serve historical block hashes for, EIP-2935.

	MaxBlockSize = 8_388_608 // maximum size of an RLP-encoded block

	// BALItemCost is the gas-cost divisor for the EIP-7928 block access list
	// size constraint: bal_items <= block_gas_limit / BALItemCost, where
	// bal_items counts every distinct address in the BAL plus every storage
	// key (writes + reads) carried by those accounts.
	//
	// The value (2000) is set deliberately below COLD_SLOAD_COST (2100) so
	// the bound has a small safety margin for system-contract accesses that
	// don't consume block gas.
	BALItemCost uint64 = 2000

	AccountCreationSize       = 120
	StorageCreationSize       = 64
	AuthorizationCreationSize = 23
	CostPerStateByte          = 1530
	SystemMaxSStoresPerCall   = 16
)

// Bls12381G1MultiExpDiscountTable is the gas discount table for BLS12-381 G1 multi exponentiation operation
var Bls12381G1MultiExpDiscountTable = [128]uint64{1000, 949, 848, 797, 764, 750, 738, 728, 719, 712, 705, 698, 692, 687, 682, 677, 673, 669, 665, 661, 658, 654, 651, 648, 645, 642, 640, 637, 635, 632, 630, 627, 625, 623, 621, 619, 617, 615, 613, 611, 609, 608, 606, 604, 603, 601, 599, 598, 596, 595, 593, 592, 591, 589, 588, 586, 585, 584, 582, 581, 580, 579, 577, 576, 575, 574, 573, 572, 570, 569, 568, 567, 566, 565, 564, 563, 562, 561, 560, 559, 558, 557, 556, 555, 554, 553, 552, 551, 550, 549, 548, 547, 547, 546, 545, 544, 543, 542, 541, 540, 540, 539, 538, 537, 536, 536, 535, 534, 533, 532, 532, 531, 530, 529, 528, 528, 527, 526, 525, 525, 524, 523, 522, 522, 521, 520, 520, 519}

// Bls12381G2MultiExpDiscountTable is the gas discount table for BLS12-381 G2 multi exponentiation operation
var Bls12381G2MultiExpDiscountTable = [128]uint64{1000, 1000, 923, 884, 855, 832, 812, 796, 782, 770, 759, 749, 740, 732, 724, 717, 711, 704, 699, 693, 688, 683, 679, 674, 670, 666, 663, 659, 655, 652, 649, 646, 643, 640, 637, 634, 632, 629, 627, 624, 622, 620, 618, 615, 613, 611, 609, 607, 606, 604, 602, 600, 598, 597, 595, 593, 592, 590, 589, 587, 586, 584, 583, 582, 580, 579, 578, 576, 575, 574, 573, 571, 570, 569, 568, 567, 566, 565, 563, 562, 561, 560, 559, 558, 557, 556, 555, 554, 553, 552, 552, 551, 550, 549, 548, 547, 546, 545, 545, 544, 543, 542, 541, 541, 540, 539, 538, 537, 537, 536, 535, 535, 534, 533, 532, 532, 531, 530, 530, 529, 528, 528, 527, 526, 526, 525, 524, 524}

// Difficulty parameters.
var (
	DifficultyBoundDivisor = big.NewInt(2048)   // The bound divisor of the difficulty, used in the update calculations.
	GenesisDifficulty      = big.NewInt(131072) // Difficulty of the Genesis block.
	MinimumDifficulty      = big.NewInt(131072) // The minimum that the difficulty may ever be.
	DurationLimit          = big.NewInt(13)     // The decision boundary on the blocktime duration used to determine whether difficulty should go up or not.
)

// System contracts.
var (
	// SystemAddress is where the system-transaction is sent from as per EIP-4788
	SystemAddress = common.HexToAddress("0xfffffffffffffffffffffffffffffffffffffffe")

	// FrameTxEntryPoint is the caller of DEFAULT and VERIFY mode frames (EIP-8141).
	FrameTxEntryPoint = common.HexToAddress("0x00000000000000000000000000000000000000aa")

	// Claim-only addresses of the EIP-8141 protocol verifiers, provisional
	// devnet assignments per EIP-8141@2a8d5a46. Only a PROOF frame targeting
	// one directly can invoke the verifier; every message call to it halts.
	Secp256k1VerifierAddress   = common.HexToAddress("0x81a1")
	LeanSphincsVerifierAddress = common.HexToAddress("0x81a3")

	// An ECDSA-disabled delegation to DefaultAccountAddress runs the native
	// frame default code with the account's key stored at DefaultAccountKeySlot.
	DefaultAccountAddress = common.HexToAddress("0x8141")
	DefaultAccountKeySlot = common.HexToHash("0x4cf110af0614b7abfdf5bfd60516d2af6541bc1d8bea938b4179b8d8c495c500")

	// FrameTxExpiryVerifier is the expiry verifier contract address
	// (EIP-8141). The verifier is an ordinary contract deployed by a keyless
	// transaction; the protocol does not install it.
	FrameTxExpiryVerifier = common.HexToAddress("0x81413f0cF12e9b6a49B1D0439E081c577D57FfFf")

	// FrameTxExpiryVerifierCode is the canonical expiry verifier runtime code
	// (EIP-8141).
	FrameTxExpiryVerifierCode = common.FromHex("0x60083614600a575f5ffd5b5f3560c01c4211601657005b5f5ffd")

	// EIP-4788 - Beacon block root in the EVM
	BeaconRootsAddress = common.HexToAddress("0x000F3df6D732807Ef1319fB7B8bB8522d0Beac02")
	BeaconRootsCode    = common.FromHex("3373fffffffffffffffffffffffffffffffffffffffe14604d57602036146024575f5ffd5b5f35801560495762001fff810690815414603c575f5ffd5b62001fff01545f5260205ff35b5f5ffd5b62001fff42064281555f359062001fff015500")

	// EIP-2935 - Serve historical block hashes from state
	HistoryStorageAddress = common.HexToAddress("0x0000F90827F1C53a10cb7A02335B175320002935")
	HistoryStorageCode    = common.FromHex("3373fffffffffffffffffffffffffffffffffffffffe14604657602036036042575f35600143038111604257611fff81430311604257611fff9006545f5260205ff35b5f5ffd5b5f35611fff60014303065500")

	// EIP-7002 - Execution layer triggerable withdrawals
	WithdrawalQueueAddress = common.HexToAddress("0x00000961Ef480Eb55e80D19ad83579A64c007002")
	WithdrawalQueueCode    = common.FromHex("3373fffffffffffffffffffffffffffffffffffffffe1460cb5760115f54807fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff146101f457600182026001905f5b5f82111560685781019083028483029004916001019190604d565b909390049250505036603814608857366101f457346101f4575f5260205ff35b34106101f457600154600101600155600354806003026004013381556001015f35815560010160203590553360601b5f5260385f601437604c5fa0600101600355005b6003546002548082038060101160df575060105b5f5b8181146101835782810160030260040181604c02815460601b8152601401816001015481526020019060020154807fffffffffffffffffffffffffffffffff00000000000000000000000000000000168252906010019060401c908160381c81600701538160301c81600601538160281c81600501538160201c81600401538160181c81600301538160101c81600201538160081c81600101535360010160e1565b910180921461019557906002556101a0565b90505f6002555f6003555b5f54807fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff14156101cd57505f5b6001546002828201116101e25750505f6101e8565b01600290035b5f555f600155604c025ff35b5f5ffd")

	// EIP-7251 - Increase the MAX_EFFECTIVE_BALANCE
	ConsolidationQueueAddress = common.HexToAddress("0x0000BBdDc7CE488642fb579F8B00f3a590007251")
	ConsolidationQueueCode    = common.FromHex("3373fffffffffffffffffffffffffffffffffffffffe1460d35760115f54807fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff1461019a57600182026001905f5b5f82111560685781019083028483029004916001019190604d565b9093900492505050366060146088573661019a573461019a575f5260205ff35b341061019a57600154600101600155600354806004026004013381556001015f358155600101602035815560010160403590553360601b5f5260605f60143760745fa0600101600355005b6003546002548082038060021160e7575060025b5f5b8181146101295782810160040260040181607402815460601b815260140181600101548152602001816002015481526020019060030154905260010160e9565b910180921461013b5790600255610146565b90505f6002555f6003555b5f54807fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff141561017357505f5b6001546001828201116101885750505f61018e565b01600190035b5f555f6001556074025ff35b5f5ffd")

	// EIP-8282 - Builder Execution Requests
	BuilderDepositAddress = common.HexToAddress("0x0000BFF46984E3725691FA540A8C7589300D8282")
	BuilderDepositCode    = common.FromHex("0x3373fffffffffffffffffffffffffffffffffffffffe1461011c575f54807fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff146102705760015460088111605257506058565b60089003015b601190600182026001905f5b5f821115607f57810190830284830290049160010191906064565b90939004925050503660b814609f57366102705734610270575f5260205ff35b8034106102705760383567ffffffffffffffff1680633b9aca001161027057633b9aca00029034031061027057600154600101600155600354806006026004015f358155600101602035815560010160403581556001016060358155600101608035815560010160a035905560b85f5f3760b85fa0600101600355005b60035460025480820380604011610131575060405b5f5b8181146101d7578281016006026004018160b8028154815260200181600101548152602001816002015480825260401c67ffffffffffffffff16816010018160381c81600701538160301c81600601538160281c81600501538160201c81600401538160181c81600301538160101c81600201538160081c816001015353602001816003015481526020018160040154815260200190600501549052600101610133565b91018092146101e957906002556101f4565b90505f6002555f6003555b36610242575f54600154817fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff1461023057600882820111610238575b50505f610264565b0160089003610264565b7fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff5b5f555f60015560b8025ff35b5f5ffd")
	BuilderExitAddress    = common.HexToAddress("0x000064D678505AD48F8CCB093BC65613800E8282")
	BuilderExitCode       = common.FromHex("0x3373fffffffffffffffffffffffffffffffffffffffe1460e1575f54807fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff146101c65760015460028111605157506057565b60029003015b601190600182026001905f5b5f821115607e57810190830284830290049160010191906063565b909390049250505036603014609e57366101c657346101c6575f5260205ff35b34106101c657600154600101600155600354806003026004013381556001015f35815560010160203590553360601b5f5260305f60143760445fa0600101600355005b6003546002548082038060101160f5575060105b5f5b81811461012d5782810160030260040181604402815460601b8152601401816001015481526020019060020154905260010160f7565b910180921461013f579060025561014a565b90505f6002555f6003555b36610198575f54600154817fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff146101865760028282011161018e575b50505f6101ba565b01600290036101ba565b7fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff5b5f555f6001556044025ff35b5f5ffd")

	// EIP-8483 - Post-quantum material registration. See
	// https://github.com/ethereum/sys-asm/commit/e00c527bc34b6b5df09598e450433e635990f55f for the runtimes.
	// The provisional addresses use the EIP-7997 factory and CREATE2 salts
	// 0x2ed53 (validator) and 0x185c2 (builder).
	ValidatorPQRegistrationAddress = common.HexToAddress("0x0000A087e18201ADFAb5f03b33Cb571F7E158344")
	ValidatorPQRegistrationCode    = common.FromHex("0x3373fffffffffffffffffffffffffffffffffffffffe1461040d575f54807fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff1461050d57807ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffe1460b3576001546102008111607957506080565b6102009003015b601190600182026001905f5b5f82111560a75781019083028483029004916001019190608c565b909390049250505060bd565b506601c6bf526340005b366107de1460d6573661050d573461050d575f5260205ff35b341061050d5760783560e01c61050d577f2fe199f0484c92004a7143682fc0a7d76126031eb8591245f6db46fed85894975f524660205260545f60403760945f205f60e01b607252607c355f5260343560701b806012526030356024527a1a6c65616e584d53533a6e31383a6833323a77347637325431343760201b603652906052526078358060031a60181b8160021a60101b178160011a60081b17905f1a178060e01b607652607a5f208060701c713333333333333333333333333333333333338160021c81169116018060041c01710f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f167101010101010101010101010101010101010102600e1a60931861050d57828217805f52600260c01b60205280605052600160c01b6070528060a0525f60c0526401000000001760f0525f610110525f5f5b828160021c1a8060011c81169183608e01358360401661025d578260801661025157826040166102445760c8528060c353603a60a0205b60785280607353603a6050205b60285280602353603a5f205b8461011801526001018360a00135836010166102a9578260201661029d57826010166102905760c8528060c353603a60a0205b60785280607353603a6050205b60285280602353603a5f205b8461012a01526001018360b20135836004166102f557826008166102e957826004166102dc5760c8528060c353603a60a0205b60785280607353603a6050205b60285280602353603a5f205b8461013c01526001018360c4013583600116610341578260021661033557826001166103285760c8528060c353603a60a0205b60785280607353603a6050205b60285280602353603a5f205b8461014e015260010191505090604801908060481861020d5750505061053860f02091640200000000175f5260015b8160011c8060c01b8260e01b176020529160011660120292836028185291603a188260120261058c0160129137604c5f2091600101806021186103705750506030351860701c61050d57600154600101600155600354806005026004013381556001015f3581556001016020358155600101604035815560010160603560401c60401b90553360601b5f5260785f601437608c5fa0600101600355005b600354600254808203806104001161042457506104005b5f5b8181146104715782810160050260040181608c02815460601b815260140181600101548152602001816002015481526020018160030154815260200190600401549052600101610426565b9101809214610483579060025561048e565b90505f6002555f6003555b366104df575f54600154817ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffe11156104cc57610200828201116104d4575b50505f610501565b016102009003610501565b7fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff5b5f555f600155608c025ff35b5f5ffd")
	BuilderPQRegistrationAddress   = common.HexToAddress("0x00001d225e8c1148b8f9C412a514727f9808ee20")
	BuilderPQRegistrationCode      = common.FromHex("0x3373fffffffffffffffffffffffffffffffffffffffe14610403575f54807fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff146104f757807ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffe1460b1576001546002811160785750607e565b60029003015b601190600182026001905f5b5f82111560a55781019083028483029004916001019190608a565b909390049250505060bb565b506601c6bf526340005b366107ba1460d457366104f757346104f7575f5260205ff35b34106104f75760543560e01c6104f7577f2fe199f0484c92004a7143682fc0a7d76126031eb8591245f6db46fed85894975f524660205260545f60403760945f205f60e01b6072526058355f5260343560701b806012526030356024527a1a6c65616e584d53533a6e31383a6833323a77347637325431343760201b603652906052526054358060031a60181b8160021a60101b178160011a60081b17905f1a178060e01b607652607a5f208060701c713333333333333333333333333333333333338160021c81169116018060041c01710f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f167101010101010101010101010101010101010102600e1a6093186104f757828217805f52600260c01b60205280605052600160c01b6070528060a0525f60c0526401000000001760f0525f610110525f5f5b828160021c1a8060011c81169183606a01358360401661025b578260801661024f57826040166102425760c8528060c353603a60a0205b60785280607353603a6050205b60285280602353603a5f205b84610118015260010183607c0135836010166102a7578260201661029b578260101661028e5760c8528060c353603a60a0205b60785280607353603a6050205b60285280602353603a5f205b8461012a015260010183608e0135836004166102f357826008166102e757826004166102da5760c8528060c353603a60a0205b60785280607353603a6050205b60285280602353603a5f205b8461013c01526001018360a001358360011661033f578260021661033357826001166103265760c8528060c353603a60a0205b60785280607353603a6050205b60285280602353603a5f205b8461014e015260010191505090604801908060481861020b5750505061053860f02091640200000000175f5260015b8160011c8060c01b8260e01b176020529160011660120292836028185291603a18826012026105680160129137604c5f20916001018060211861036e5750506030351860701c6104f757600154600101600155600354806004026004013381556001015f358155600101602035815560010160403560601c60601b90553360601b5f5260545f60143760685fa0600101600355005b600354600254808203806104001161041a57506104005b5f5b81811461045d5782810160040260040181606802815460601b815260140181600101548152602001816002015481526020019060030154905260010161041c565b910180921461046f579060025561047a565b90505f6002555f6003555b366104c9575f54600154817ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffe11156104b7576002828201116104bf575b50505f6104eb565b01600290036104eb565b7fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff5b5f555f6001556068025ff35b5f5ffd")

	// EIP-7997 - Deterministic deployment factory (keyless CREATE2 factory)
	DeterministicFactoryAddress = common.HexToAddress("0x4e59b44847b379578588920cA78FbF26c0B4956C")
	DeterministicFactoryCode    = common.FromHex("0x7fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffe03601600081602082378035828234f58015156039578182fd5b8082525050506014600cf3")
)

// System log events.
var (
	// EIP-7708 - System logs emitted for ETH transfer and burn
	EthTransferLogEvent = common.HexToHash("0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef") // keccak256('Transfer(address,address,uint256)')
)
