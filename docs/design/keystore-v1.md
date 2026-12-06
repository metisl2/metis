# Metis Keystore V1

A V1 file contains one encrypted, exportable key. The [JSON schema](../../spec/keystore-v1.schema.json) defines the field shape. The [fixed vectors](../../spec/testvectors/keystore-v1.json) define byte-level examples. The file KeyID is a public fingerprint, separate from an Ethereum address and the network-scoped consensus KeyID.

| Algorithm | File ID | Encrypted plaintext | Canonical public key |
| --- | --- | --- | --- |
| `secp256k1` | 1 | 32-byte big-endian private scalar | 33-byte compressed SEC1 |
| `ml-dsa-44` | 2 | 32-byte FIPS 204 KeyGen seed | 1,312 bytes |
| `ml-dsa-65` | 3 | 32-byte FIPS 204 KeyGen seed | 1,952 bytes |
| `ml-dsa-87` | 4 | 32-byte FIPS 204 KeyGen seed | 2,592 bytes |

The file KeyID is `SHA3-256(ASCII("keystore/keyid/v1") || U16BE(fileAlgorithmID) || canonicalPublicKey)`. This is FIPS 202 SHA3-256. Decryption reconstructs the native key and recomputes this KeyID after authenticating the ciphertext. Use the expected consensus public key or Ethereum sender to authenticate the role or account.

## Encoding and encryption

JSON is UTF-8 without a BOM and limited to 4,096 bytes including whitespace. Reject duplicate, unknown, missing and null members. Member names are case sensitive after JSON decoding. Integers use unsigned decimal tokens with no leading zeros except zero itself. Binary fields use lowercase hex without a prefix. Validate the full shape, file algorithm, binary lengths and cost before deriving a key.

V1 uses Argon2id v1.3 to derive 32 bytes and uses XChaCha20-Poly1305. Passwords are byte sequences. Each encryption uses a fresh random 32-byte salt and 24-byte nonce. The 72-byte ciphertext field contains the nonce, the 32-byte encrypted key material and the 16-byte authentication tag.

The associated data is exactly 87 bytes.

```text
ASCII("keystore") || U32BE(1) || U16BE(fileAlgorithmID) || keyID[32]
  || U32BE(memoryKiB) || U32BE(iterations) || U8(parallelism) || salt[32]
```

| Cost | Memory in KiB | Iterations | Parallelism |
| --- | ---: | ---: | ---: |
| Standard | 2,097,152 | 1 | 4 |
| Light | 65,536 | 3 | 4 |

Valid costs have memory in [65,536, 2,097,152], iterations in [1, 10] and parallelism in [1, 16]. Costs below 2,097,152 KiB require at least three iterations. Memory must be divisible by four times parallelism, and memory multiplied by iterations must be at most 6,291,456 KiB·passes. All-zero caller parameters select Standard for encryption. A file always carries explicit valid parameters. Use the stored cost at decryption.

`Inspect` returns unauthenticated metadata without deriving a key. Wrong passwords, authentication failures and invalid restored keys all produce the same decryption error. The runtime API accepts native Go key types. The encrypted key library does not provide the transaction or consensus signature policy.

## File operations

Use a trusted parent directory. Linux and macOS load regular files with a no-follow, nonblocking open and a bounded read. `Save` creates a new file with atomic no-replace semantics. `Replace` replaces an existing regular file with an atomic rename in an operator-controlled directory. Both use a same-directory temporary file with mode `0600`, sync the file before commit and sync the parent after commit. If an error reports that the target may already have been committed, reopen and verify the target before attempting another operation.

Use `metis-keystore generate` from the [operator guide](../guides/genesis-and-l1.md#initialize-native-signing-roles) to create a new key. V1 accepts files created with the V1 format only. Copy an existing signing journal with the approved same-key recovery procedure, or complete normal in-protocol role rotation before starting with a different key.
