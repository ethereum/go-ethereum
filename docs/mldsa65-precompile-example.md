# Experimental EIP-8355 ML-DSA verification

This branch implements draft [EIP-8355](https://eips.ethereum.org/EIPS/eip-8355),
pinned to [EIPs commit `542e62e`](https://github.com/ethereum/EIPs/blob/542e62eb129517130b7facc52bbb9a1f333c711e/EIPS/eip-8355.md).
Its addresses and gas costs are proposal parameters; the gas schedule still
requires benchmarking before finalization. This is an opt-in client experiment,
with no public-network activation schedule assigned.

## Interface

The precompiles verify pure ML-DSA per [FIPS 204](https://csrc.nist.gov/pubs/fips/204/final),
using standard compressed public-key and signature encodings:

| Parameter set | Address | Public key bytes | Signature bytes | Base gas |
| --- | --- | ---: | ---: | ---: |
| ML-DSA-44 | `0x12` | 1,312 | 2,420 | 6,500 |
| ML-DSA-65 | `0x13` | 1,952 | 3,309 | 9,000 |
| ML-DSA-87 | `0x14` | 2,592 | 4,627 | 13,500 |

The input has no ABI selector, header, or length fields:

```text
input = publicKey || signature || message
```

The key and signature have fixed sizes; all remaining bytes are the message.
Empty messages are permitted. The context is always empty (`ctx = ""`). The
verifier consumes the raw message and performs FIPS 204's internal hashing; it
does not accept HashML-DSA or an externally computed mu value. Passing an
application digest still invokes pure ML-DSA over those digest bytes, so the
application must define and domain-separate that use.

For input length `L`, execution gas is:

```text
BASE + 6 * ceil(max(0, L - PK_LEN - SIG_LEN) / 32)
```

The full cost is charged before verification. Short input costs `BASE` and
returns invalid. Invalid signatures and malformed encodings return exactly 32
zero bytes; valid signatures return the 32-byte big-endian integer one.
Cryptographic failure does not revert. An out-of-gas call fails under ordinary
EVM call semantics.

## Experimental activation

The custom field `eip8355Time` (`ChainConfig.EIP8355Time`) is a Unix timestamp.
Nil disables the extension. Enabling it requires an Osaka schedule with
`osakaTime <= eip8355Time`; the runtime rule also requires the chain to have
merged. Public-network configurations leave the field unset.

This separate experimental extension does not assign EIP-8355 to a public fork
or change the Engine API's latest-fork enumeration. Private-network nodes must
agree on the activation configuration before testing across that boundary.

## Solidity call example

This ML-DSA-65 adapter checks both fixed-size fields, call success, the exact
returndata length, and the returned word:

```solidity
// SPDX-License-Identifier: MIT
pragma solidity ^0.8.24;

library MLDSA65 {
    address internal constant PRECOMPILE = address(0x13);

    function verifyRawMessage(
        bytes memory publicKey,
        bytes memory signature,
        bytes memory message
    ) internal view returns (bool) {
        if (publicKey.length != 1952 || signature.length != 3309) {
            return false;
        }
        (bool success, bytes memory result) = PRECOMPILE.staticcall(
            bytes.concat(publicKey, signature, message)
        );
        if (!success || result.length != 32) {
            return false;
        }
        return abi.decode(result, (uint256)) == 1;
    }
}
```

Call success alone does not establish validity: invalid input also succeeds.
Before activation, a call to an address with no code can succeed with empty
returndata. This adapter rejects missing output as well as a 32-byte zero.
Applications needing to distinguish an unavailable verifier from an invalid
signature should report those conditions separately. Do not use
`address.code.length` to detect native precompiles.

This helper is not an account or wallet implementation. Applications must
authenticate the key, bind messages to the chain, contract and exact action,
and enforce nonce and expiry rules. Rotation and recovery need their own
authorization policy. The helper does not replace EOA transaction signatures or
secure an independent ECDSA authorization path.

## Fixtures and related work

The [pinned EIP fixture](https://github.com/ethereum/EIPs/blob/542e62eb129517130b7facc52bbb9a1f333c711e/assets/eip-8355/test-vectors.json)
is imported as [`mldsa_eip8355.json`](../core/vm/testdata/precompiles/mldsa_eip8355.json).
It contains 60 Wycheproof-derived cases, with source filenames and test IDs in
their names. It covers all three parameter sets, invalid encodings and short input,
including the ML-DSA-87 NTT regression pair. Preserve that provenance when
updating imported cases. These fixtures complement EVM-specific activation,
gas and message-boundary tests; they do not constitute a completed audit.

This refresh builds on GravityLabLLC's original [Geth draft PR #34091](https://github.com/ethereum/go-ethereum/pull/34091),
closed without merging. Related ETC work continues in [Core-Geth PR #708](https://github.com/etclabscore/core-geth/pull/708).
That ETC draft implements ML-DSA-65 at `0x0101` with a different provisional gas
schedule. This Ethereum experiment follows EIP-8355's three parameter sets,
addresses and gas constants instead; callers must use their target chain's
active interface.

Implementation: [`core/vm/precompile_mldsa.go`](../core/vm/precompile_mldsa.go).
Activation configuration: [`params/config.go`](../params/config.go).
