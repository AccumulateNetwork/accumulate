# Post-quantum wallets: ML-DSA-87, SLH-DSA and key book policy

This guide tells a wallet developer, or an AI coding agent working for one,
how to add three protocol features to an Accumulate wallet without reading
Go code:

- `mldsa87` signatures, ML-DSA-87 (FIPS 204), AIP-057;
- signature-type policy on key books (`SetSignaturePolicy`), AIP-058;
- `slhdsaShake256s` signatures, SLH-DSA-SHAKE-256s (FIPS 205), AIP-061.

Every byte-level statement below is checked by a vector in
`protocol/testdata/pq-wallet-vectors.json` or in the existing vector files
next to it. The vectors are regenerated and compared by
`protocol/pq_wallet_vectors_test.go`, so they match the implementation.
Section 13 lists every vector ID.

Bytes are written as lowercase hexadecimal. `||` is concatenation.
`SHA-256(x)` is the 32-byte digest. "Fee unit" is `FeeSignature`: 1 fee unit
= 0.01 credits; 100 fee units = 1 credit.

## 1. For AI coding agents

### 1.1 Reading order

1. This section (1), then section 13 (the vector checklist: your definition of
   done).
2. Section 7 (building and signing) together with
   `protocol/testdata/mldsa87-vectors.json`, case `undelegated`. Implement
   the signing chain until your bytes equal every field of that case.
3. Sections 8 (encodings) and 6 (key text), then sections 3 to 5 (keys and
   derivation).
4. Sections 9 (limits and fees), 10 (key books and policy), 11 (errors).
5. Section 2 (status and runtime detection) before you enable anything in a
   user-facing build.
6. Section 12 (Dart and Flutter) if the wallet is a Flutter app.

### 1.2 Rules

Each rule is binding for the wallet. "Type" means the signature type
(`mldsa87` = 18 or `slhdsaShake256s` = 19).

1. MUST sign with pure ML-DSA-87 (FIPS 204 Algorithm 2, `ML-DSA.Sign`) or pure
   SLH-DSA-SHAKE-256s (FIPS 205 Algorithm 22, `slh_sign`), never with a
   pre-hash variant.
2. MUST pass the 32-byte signing hash `M` (section 7) as the message. MUST NOT
   pass `H_md || H_tx`, a hash of `M`, or a message with the FIPS prefix
   already added.
3. MUST pass the context string of the type: `accumulate/sig/v1` (17 bytes)
   for `mldsa87`, `accumulate/sig/slhdsa/v1` (24 bytes) for
   `slhdsaShake256s`. MUST NOT add the `0x00 || len(ctx) || ctx` prefix
   yourself when the library takes a context parameter.
4. MUST sign hedged: fresh randomness from a cryptographically secure
   generator for every signature (32 bytes `rnd` for ML-DSA-87; 32 bytes
   `addrnd` for SLH-DSA, read in full). If the generator fails, signing fails.
   MUST NOT fall back to deterministic signing.
5. MUST verify every produced signature (`Verify(publicKey, M, signature,
   ctx)`) before it leaves the signing code, and MUST NOT release one that
   fails. (AIP-061 makes this SHOULD for SLH-DSA; this guide and the
   reference client require it for both types.)
6. MUST use the plain initiator for both types: when the signature initiates
   a transaction, set the transaction header field `Initiator` to `H_md` of
   the outer signature BEFORE computing `H_tx`. MUST refuse a request for a
   Merkle initiator.
7. MUST check the exact lengths before submitting: `mldsa87` public key 2,592
   and signature 4,627 bytes; `slhdsaShake256s` public key 64 and signature
   29,792 bytes.
8. MUST check `V = S - F <= 1,024` and the delegation depth `L <= 20` before
   submitting (section 9).
9. MUST NOT start a second signing operation for the same transaction and
   metadata while one is running or after one has succeeded (timeouts,
   retries, double taps). Each signature is charged.
10. MUST NOT use a type before it is active on every partition of the
    network (section 2). MUST NOT submit `SetSignaturePolicy` before
    `v2-wallops`.
11. MUST compute key hashes as `SHA-256(publicKey)` over the complete public
    key (2,592 or 64 bytes).
12. MUST store an ML-DSA-87 private key as its 32-byte seed `xi` and an
    SLH-DSA private key as its 128-byte FIPS 205 encoding. On SLH-DSA import,
    MUST recompute `PK.root` from the three seeds and reject a mismatch.
13. MUST derive ML-DSA-87 keys from a mnemonic only with the AIP-057 rule
    (section 4.3): its own root `ML-DSA-87 seed`, every level hardened.
14. MUST NOT derive SLH-DSA keys from the mnemonic (no rule exists); generate
    them from random seeds and make the user back up the 128-byte key.
15. MUST track, for every key page entry the wallet knows, the signature
    family of the key. The protocol stores only the key hash.
16. MUST put `SetSignaturePolicy` only in an `UpdateKeyPage` whose principal
    is page 1 of the book, at most once per transaction, with each family set
    ascending, without duplicates and without `unknown`.
17. MUST NOT send `UpdateKey` to a page of a book that has a policy; use
    `UpdateKeyPage` with an `update` operation.
18. MUST run the client checks of section 10.5 before submitting any key page
    or policy change on a book with a policy.
19. MUST NOT treat signature bytes as an identity (hedged signatures differ
    each time; votes are counted per key entry).
20. MUST NOT claim more than the protocol gives: a lite identity with a
    post-quantum key has a 160-bit address; the transaction binding is
    SHA-256 (AIP-057 Security considerations).

### 1.3 Never substitute

- CRYSTALS-Dilithium (round 3 submission, any level) is not ML-DSA-87. Keys,
  signatures and the signed message differ. Use a FIPS 204 final
  implementation.
- HashML-DSA (FIPS 204 Algorithm 4) and HashSLH-DSA (FIPS 205 Algorithms 23
  and 25) are not accepted. Vectors `neg-mldsa87-hashmldsa` and
  `neg-slhdsa-hashslhdsa`.
- The empty context is not accepted, nor is the other type's context.
  Vectors `neg-*-empty-context`, `neg-mldsa87-slhdsa-context`,
  `neg-slhdsa-mldsa-context`.
- Deterministic signing is for test vectors only. Every signature in the
  vector files is deterministic so that it can be reproduced; production
  signatures are hedged and differ from them.
- SLH-DSA-SHA2-256s is not SLH-DSA-SHAKE-256s. It has the same lengths, so it
  passes the length check and fails verification.
- SPHINCS+ (round 3 submission) is not SLH-DSA.
- Ed25519 SLIP-10 or BIP-32 derivation is not the ML-DSA-87 derivation (same
  path, unrelated keys; vectors `derive-ed25519-0` and
  `derive-mldsa87-aip057-0`).

### 1.4 Stop and report instead of guessing

Stop and report to the user (do not work around it) if:

- the library has no context-string parameter, or only accepts an empty one;
- the library cannot sign hedged with caller-supplied or internal CSPRNG
  randomness, or only signs deterministically;
- the library only offers pre-hash modes, or you cannot tell which mode it
  uses;
- the library is labelled Dilithium or SPHINCS+ rather than FIPS 204 or
  FIPS 205 final, or it fails any ACVP vector in section 13;
- your `M` for `mldsa87-vectors.json#undelegated` differs from `signingHash`;
- the network status does not report a version for every partition, or
  reports a version label you do not know (section 2);
- a transaction body type for which you do not know the body-hash rule
  (section 7, step 4);
- anything in this guide conflicts with the vectors (the vectors win; report
  the conflict).

### 1.5 Definition of done

Every vector ID in section 13 passes in the wallet's own test suite, in the
direction stated there. Nothing else counts as done.

## 2. Status and runtime detection

| Feature | AIP | Executor version (label) | Value on main |
| ------- | --- | ------------------------ | -------------------------- |
| `mldsa87` signatures, structural check, fee on the full size | AIP-057 | `v2-starbase` | 10 |
| `SetSignaturePolicy`, key book policy, `families` on votes | AIP-058 | `v2-wallops` | 11 |
| `slhdsaShake256s` signatures, family `slhdsa` | AIP-061 | `v2-wallops` | 11 |

Neither version is active on mainnet yet. Executor version numbers differ
between release lines: `v2-starbase` is 10 on main and 12 on the
dagbft-integration line. A wallet MUST compare version labels, in the order
below, and MUST NOT compare numbers.

Before activation, an envelope that contains a gated element anywhere is
rejected as a whole with status `badRequest` (400) and the message
`unsupported signature type mldsa87`, `unsupported signature type
slhdsaShake256s` or `unsupported key page operation setSignaturePolicy`.

Detection. Call the v3 JSON-RPC API (`POST <node>/v3`) method
`network-status` with params `{"partition": "Directory"}`. The node routes the
request to that partition (an empty partition also means the Directory
Network). The result has:

- `executorVersion`: the active version label of the partition that answered
  (the Directory Network for this request), for example `"v2-starbase"`;
- `bvnExecutorVersions`: a list of `{"partition": "<id>", "version":
  "<label>"}`, one per Block Validator Network.

Partitions may reach a version at different blocks. Enable a feature only
when `executorVersion` and every `bvnExecutorVersions[i].version` are at or
after the feature's label in this order:

```
v1, v1-signatureAnchoring, v1-doubleHashEntries, v1-halt, v2, v2Baikonur,
v2-vandenberg, v2-jiuquan, v2-kourou, v2-starbase, v2-wallops
```

If `bvnExecutorVersions` is missing or empty, or a label is not in this list,
treat the feature as not active and stop and report (section 1.4). Re-check
before each submission that uses a gated feature; a cached answer may be
stale. In a multi-signature flow, re-check before each signer signs a gated
type, and again before the final submission: partitions may change version
between signatures.

## 3. Key types, sizes, key hash and families

| | Ed25519 | ML-DSA-87 | SLH-DSA-SHAKE-256s |
| --- | --- | --- | --- |
| Signature type (string, value) | `ed25519`, 2 | `mldsa87`, 18 | `slhdsaShake256s`, 19 |
| Family (string, value) | `ed25519`, 1 | `mldsa`, 5 | `slhdsa`, 6 |
| Public key | 32 B | 2,592 B (FIPS 204 `pkEncode`) | 64 B (`PK.seed \|\| PK.root`) |
| Signature | 64 B | 4,627 B (FIPS 204 `sigEncode`) | 29,792 B (`R \|\| SIG_FORS \|\| SIG_HT`) |
| Stored private key | 32 B seed | 32 B seed `xi` | 128 B `SK.seed \|\| SK.prf \|\| PK.seed \|\| PK.root` |
| Key hash | SHA-256(pk) | SHA-256(pk) | SHA-256(pk) |
| Context string | none | `accumulate/sig/v1` | `accumulate/sig/slhdsa/v1` |
| Fixed size `F` (section 9) | 0 | 7,219 | 29,856 |
| Text formats | AC1 / AS1 | AC4 / AS4 | AC5 / AS5 |
| Sign time (AIP figures) | 22 us | 200 us | 1.1 s |

No key or signature field carries DER, PEM, an algorithm identifier or any
other framing. SLH-DSA parameter set: n = 32, h = 64, d = 8, h' = 8, a = 14,
k = 22, lg_w = 4, m = 47 (FIPS 205 Table 2).

All families (AIP-058), as `name = value` (vector `constants`):
`unknown = 0` (never valid in a policy), `ed25519 = 1` (types legacyED25519,
ed25519, rcd1), `secp256k1 = 2` (btc, btcLegacy, eth, typedData), `rsa = 3`
(rsaSha256), `ecdsa-nist = 4` (ecdsaSha256), `mldsa = 5` (mldsa87),
`slhdsa = 6` (slhdsaShake256s). A delegated signature has the family of its
innermost key signature. In JSON a value that is not a defined family appears
as `family<N>` (for example `family7`); treat it as unknown.

## 4. Key derivation (BIP-39 / BIP-44)

The reference wallet (`gitlab.com/accumulatenetwork/core/wallet`,
`cmd/accumulate/walletd/bip44`) derives every key from one BIP-39 seed. The
vectors `derive-*` reproduce its outputs exactly; the generator test compares
them with values taken from the reference wallet.

### 4.1 Mnemonic to seed

`seed = PBKDF2-HMAC-SHA512(password = NFKD(mnemonic), salt = "mnemonic" ||
NFKD(passphrase), iterations = 2048, length = 64)` (BIP-39). Validate the
mnemonic checksum against the BIP-39 English word list before use (section
4.4).

- The reference wallet creates 24-word mnemonics (256 bits of entropy) by
  default and always uses an empty passphrase. A wallet SHOULD create
  24-word mnemonics and SHOULD warn when it derives an ML-DSA-87 key from a
  shorter one (AIP-057 section 5).
- Vector `derive-mldsa87-passphrase-0` is the standard BIP-39 passphrase
  case (the 24-word reference mnemonic with passphrase `TREZOR`). The
  reference wallet uses an empty passphrase.

### 4.2 Paths and schemes

Coin type 281 (`0x80000119`) is Accumulate.

| Key type | Default path (index `i`) | Scheme | Master HMAC key |
| --- | --- | --- | --- |
| `ed25519` | `m/44'/281'/0'/0'/i'` | SLIP-10 ed25519 | `ed25519 seed` |
| `mldsa87` | `m/44'/281'/0'/0'/i'` | AIP-057 section 5 | `ML-DSA-87 seed` |
| `eth` | `m/44'/60'/0'/0/i` | BIP-32 secp256k1 | `Bitcoin seed` |
| `btc` | `m/44'/0'/0'/0/i` | BIP-32 secp256k1 | `Bitcoin seed` |
| `rcd1` (Factoid) | `m/44'/131'/0'/0/i` | BIP-32 secp256k1 | `Bitcoin seed` |
| `slhdsaShake256s` | none | not derived | - |

`'` marks a hardened index (`i + 2^31`). `ser32(i)` is the 4-byte big-endian
index. `HMAC-SHA512(key, data)` returns 64 bytes `I`; `I[0:32]` is the key
`k`, `I[32:64]` the chain code `c`.

- Master: `I = HMAC-SHA512(key = <master HMAC key> as ASCII, data = seed)`.
- Hardened child (all three schemes): `I = HMAC-SHA512(key = c, data = 0x00 ||
  k || ser32(i))`.
  - SLIP-10 ed25519 and AIP-057: child `k = I[0:32]`, `c = I[32:64]`.
  - BIP-32 secp256k1: child `k = (I[0:32] + k_parent) mod n`, `c = I[32:64]`,
    where `n` is the secp256k1 group order.
- Non-hardened child (BIP-32 secp256k1 only): `data = serP(point(k_parent))
  || ser32(i)` with the 33-byte compressed public key, then as above.

Per key type, the derived 32-byte `k` is used as follows:

- `ed25519`: `k` is the Ed25519 seed (RFC 8032); public key 32 bytes.
- `mldsa87`: `k` is `xi`, the input of FIPS 204 `ML-DSA.KeyGen_internal`.
- `eth`: `k` is the secp256k1 private key; public key 65-byte uncompressed.
- `btc`: `k` is the secp256k1 private key; public key 33-byte compressed.
- `rcd1`: `k` from the secp256k1 tree is used as an Ed25519 seed; public key
  32 bytes. (The reference wallet selects the ed25519 scheme only for coin
  type 281.)

Key hashes and text of the classical types. These are existing formats,
unchanged by the post-quantum AIPs; they are given so that every field of
the `derive-*` vectors can be checked. `B58` is Base58 (Bitcoin alphabet) and
`chk(x) = SHA-256(SHA-256(x))[0:4]`.

| Type | Key hash | Public text (`publicKeyText`) | Private text (`privateKeyText`) |
| --- | --- | --- | --- |
| `ed25519` | SHA-256(pk) | `AC1` + B58(h \|\| chk("AC1" \|\| h)) | `AS1` + B58(seed \|\| chk("AS1" \|\| seed)) |
| `eth` | Keccak-256(pk[1:65])[12:32] (20 bytes, the Ethereum address) | `0x` + lowercase hex(h) | lowercase hex(k) |
| `btc` | RIPEMD-160(SHA-256(pk)) (20 bytes) | `BT` + B58(00 \|\| h \|\| chk(00 \|\| h)) | WIF, compressed, mainnet: B58(80 \|\| k \|\| 01 \|\| chk(80 \|\| k \|\| 01)) |
| `rcd1` | SHA-256(SHA-256(01 \|\| pk)) (RCD-1 hash) | `FA` form: B58(5f b1 \|\| h \|\| chk(5f b1 \|\| h)) | `Fs` form: B58(64 78 \|\| seed \|\| chk(64 78 \|\| seed)) |

The lite identity of every type is built from its key hash as in section
6.2 (first 20 bytes).

Rules:

- One mnemonic and the same path give unrelated Ed25519 and ML-DSA-87 keys,
  because the master HMAC keys differ (`derive-ed25519-0` and
  `derive-mldsa87-aip057-0`). A wallet cannot convert an Ed25519 key into an
  ML-DSA-87 key; it adds a new key hash to the page (section 10).
- The ML-DSA-87 tree requires every level hardened and exactly five levels;
  the reference wallet refuses any other path. It uses HMAC-SHA512 only, no
  elliptic-curve operation.
- The reference ed25519 library promotes a non-hardened index to hardened, so
  `m/44'/281'/0'/0/i` gives the same Ed25519 key as `m/44'/281'/0'/0'/i'`.
  Write hardened paths.
- Index counters: the reference wallet keeps one counter per key type and
  uses `i'` (hardened) for `ed25519` and `mldsa87`, plain `i` for the others.
- SLH-DSA keys are not derived. FIPS 205 has no seed-to-key rule; generate
  them from random seeds (section 5.2). They are not recoverable from the
  mnemonic: the user must back up the 128-byte key (its `AS5` text).

### 4.3 The AIP-057 derivation vector

Mnemonic `abandon` (eleven times) `about`, empty passphrase, path
`m/44'/281'/0'/0'/0'` (vector `derive-mldsa87-aip057-0`):

```
BIP-39 seed  5eb00bbddcf069084889a8ab9155568165f5c453ccb85e70811aaed6f6da5fc1
             9a5ac40b389cd370d086206dec8aa6c43daea6690f20ad3d8d48b2d2ce9e38e4
master k     fcf79cbc0c201036bb7f11f21545d04dd5d3693bf77aa7972245dea6c29973a5
master c     4a173b001e47c6733040f2960194795a986aab7d1339736d9a1d601e0ff188f3
xi           c91baec4182e6cec3dd3874550b1e05d3327e7f5cca1b850e3c2a1ec1ea7fd07
key hash     42318ae5f906f3b54e12263685f6481ccf99a5e3b06b615c62af6976c0bc6d92
AC4          AC4W9pqXwdqu2cjNKjiVbZRv8GZP9gu2gzEqfAqAGxmqVW2VcYpL
lite         acc://42318ae5f906f3b54e12263685f6481ccf99a5e33eb5856f
```

### 4.4 Libraries

No specific package is recommended. What each part needs:

- BIP-39: PBKDF2-HMAC-SHA512 and NFKD normalization, and the English word
  list of the BIP-39 specification (`bip-0039/english.txt` in the
  bitcoin/bips repository) to validate checksums and create mnemonics.
- HMAC-SHA512 and SHA-256 for every derivation and key hash; Ed25519
  (RFC 8032, key from a 32-byte seed) for `ed25519` and `rcd1`.
- secp256k1 point multiplication (compressed and uncompressed public keys,
  arithmetic modulo the group order) for BIP-32: needed for `eth` and `btc`
  (and the `rcd1` tree) only.
- Keccak-256 (the original Keccak padding, not FIPS 202 SHA3-256) for the
  `eth` key hash only; RIPEMD-160 for the `btc` key hash only.
- ML-DSA-87: FIPS 204 final, pure mode with a context parameter, key
  generation from the 32-byte seed `xi`, hedged signing (section 1.2, 12).
- SLH-DSA: FIPS 205 final with the SLH-DSA-SHAKE-256s parameter set, pure
  mode with a context parameter, hedged signing with a 32-byte `addrnd`, and
  key generation from three caller-supplied 32-byte seeds (`SK.seed`,
  `SK.prf`, `PK.seed`), which is also how an import recomputes `PK.root`
  (section 5.2).

## 5. Key generation and storage

### 5.1 ML-DSA-87

- Private key: the 32-byte seed `xi`. Public key: FIPS 204
  `ML-DSA.KeyGen_internal(xi)`, encoded with `pkEncode` (2,592 bytes).
  Vector `keytext-mldsa87-0` (seed `00 01 .. 1f`).
- Generate `xi` from a mnemonic (section 4) or from 32 bytes of a CSPRNG.
- Store `xi`, not the expanded FIPS 204 private key.

### 5.2 SLH-DSA-SHAKE-256s

- Generate with FIPS 205 `slh_keygen` from three 32-byte values from a CSPRNG,
  in the order `SK.seed`, `SK.prf`, `PK.seed`.
- Private key (128 bytes) = `SK.seed || SK.prf || PK.seed || PK.root`.
  Public key (64 bytes) = `PK.seed || PK.root`. Vector `keytext-slhdsa-0`
  (seeds = bytes `00 01 .. 5f`).
- Import: recompute `PK.root` from the three seeds (`slh_keygen` with
  `SK.seed`, `SK.prf`, `PK.seed` = bytes 0..95 of the key; library needs in
  section 4.4) and reject the key if it differs from bytes 96..127. Vector `keytext-slhdsa-bad-root`; the reference error is
  `invalid SLH-DSA-SHAKE-256s private key: PK.root does not match the seeds`.
- The import check costs one full key generation (seconds in pure Dart); run
  it, like signing, off the UI isolate.
- Back up the 128-byte key (or its `AS5` text) separately from the mnemonic.
- A key may produce up to 2^64 signatures and is stateless: restoring it or
  using it on two devices is safe.

## 6. Address and key text formats

### 6.1 AC4, AS4, AC5, AS5

```
text     = prefix || Base58(payload || checksum)
checksum = SHA-256(SHA-256(prefix || payload))[0:4]
```

`prefix` is the 3 ASCII characters (included in the checksum input and
written in clear, not Base58-encoded). Base58 uses the Bitcoin alphabet
`123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz`.

| Prefix | Payload | Payload length |
| --- | --- | --- |
| `AC4` | ML-DSA-87 key hash | 32 |
| `AS4` | ML-DSA-87 seed `xi` | 32 |
| `AC5` | SLH-DSA key hash | 32 |
| `AS5` | SLH-DSA 128-byte private key | 128 |

As in Bitcoin, each leading zero byte of `payload || checksum` is written as
the character `1` and decodes back to a zero byte (`keytext-slhdsa-0`: the
`AS5` payload starts with `00`).

Parsing MUST check the prefix, the exact payload length and the checksum.
For `AS5` it MUST also check `PK.root` (section 5.2). The same construction
gives `AC1`/`AS1` (Ed25519 key hash / 32-byte seed). Vectors
`keytext-mldsa87-0`, `keytext-slhdsa-0` and every `derive-*` vector
(`publicKeyText`, `privateKeyText`).

### 6.2 Lite identity and lite token account

```
h20   = keyHash[0:20]
s     = lowercase hex of h20 (40 ASCII characters)
check = SHA-256(s as ASCII)[28:32]
lite identity      = "acc://" || s || lowercase hex of check
lite token account = lite identity || "/ACME"
```

For `mldsa87` and `slhdsaShake256s` the key hash is `SHA-256(publicKey)`, as
for Ed25519. Describe such an identity to users as a post-quantum signature
with a 160-bit address, and recommend an ADI key book where a stronger binding
is wanted (AIP-057 and AIP-061 Security considerations). A lite identity has
no key book and no policy.

## 7. Building and signing, step by step

Check each step against `protocol/testdata/mldsa87-vectors.json` and
`slhdsa-shake256s-vectors.json`: case `undelegated` (fields `transaction`,
`metadata`, `metadataHash`, `transactionHash`, `signingHash`, `message`,
`signature`, `signatureBinary`, `signatureJSON`) and case
`two delegation layers`.

1. Build the key signature without `Signature` and with `TransactionHash`
   zero: `Type`, `PublicKey` (complete), `Signer` (the key page URL, for
   example `acc://alice.acme/book/1`, or the lite identity URL),
   `SignerVersion` (the page version), `Timestamp`, and optionally `Vote`
   (omit for accept), `Memo`, `Data`. `Timestamp` is required when the
   signature initiates. It is a per-key nonce, as for Ed25519 today: a
   non-zero `Timestamp` MUST be greater than the key entry's `lastUsedOn`
   (shown in the key page's entry when you query the page; a lite identity
   tracks it the same way), or the signature fails with `badTimestamp`
   (`invalid timestamp: have <lastUsedOn>, got <timestamp>`); each accepted
   signature sets `lastUsedOn` to its timestamp. In production, use the
   current time in milliseconds since the epoch (the form of the AIP-057
   7.2 examples) and, if that is not greater than `lastUsedOn`, use
   `lastUsedOn + 1`. The inputs of each vector case are in its
   `signatureJSON`: `signer`, `signerVersion` and `timestamp` of the key
   signature (`acc://alice.acme/book/1`, 1 and 1 in every case), with the
   delegators in the enclosing `delegated` layers; the fee vectors take
   theirs from `feeTemplate`.
2. Delegation: if the key signs through delegate books, wrap the key
   signature in one `DelegatedSignature` per layer, innermost first, each
   with its `Delegator` (the delegating page URL). At most 20 layers. The
   outer signature is the outermost layer, or the key signature itself.
3. Metadata hash: `metadata` = binary encoding (section 8) of the outer
   signature with the innermost `Signature` removed and its
   `TransactionHash` zero (both omitted from the encoding). Every delegation
   layer and delegator is kept. `H_md = SHA-256(metadata)`.
4. Transaction: if this signature initiates, set header `Initiator = H_md`
   now. Then `H_tx = SHA-256(SHA-256(header bytes) || SHA-256(body bytes))`,
   the existing transaction hash, as your wallet computes it for Ed25519.
   This body rule holds for every body the vectors use (`sendTokens`,
   `updateKeyPage`, `updateKey`). The write-data bodies (`writeData`,
   `writeDataTo` and their synthetic and system forms) use a different body
   hash, defined by `hashWriteData` in `protocol/transaction_hash.go` of the
   reference implementation; it is out of scope here and no vector covers
   it. If your wallet does not already implement it, stop and report. A header
   or a body whose encoding is exactly 64 bytes is rejected (`cannot process
   transaction: header is 64 bytes long`, or `body is 64 bytes long`; a
   signature submitted without the transaction gets `invalid transaction:`
   followed by the same text).
5. Signing hash: `M = SHA-256(H_md || H_tx)` (32 bytes).
6. Sign, hedged: `ML-DSA.Sign(sk, M, ctx = "accumulate/sig/v1")` or
   `slh_sign(SK, M, ctx = "accumulate/sig/slhdsa/v1", addrnd = 32 fresh
   bytes)`. Internally the library processes `M' = 0x00 || len(ctx) || ctx ||
   M`: 51 bytes with first bytes `00 11` for ML-DSA-87, 58 bytes with `00 18`
   for SLH-DSA (field `message` of the vectors). Do not build `M'` yourself
   when the library takes `ctx`.
7. Verify before release: `Verify(publicKey, M, signature, ctx)` MUST be true;
   the length MUST be 4,627 or 29,792. Otherwise discard the signature and
   report an internal error. Never fall back to another mode.
8. Complete the signature: set `Signature`, and set the innermost
   `TransactionHash = H_tx`. Run the structural checks (section 9).
9. Submit the transaction and signature as your wallet does today
   (v3 `submit`).

The vector signatures are deterministic so that they can be compared:
ML-DSA-87 signatures use `rnd` = 32 zero bytes (the FIPS 204 deterministic
variant), and SLH-DSA signatures use `addrnd = PK.seed` (the FIPS 205
deterministic variant). This holds for every signature in
`mldsa87-vectors.json`, `slhdsa-shake256s-vectors.json` and
`pq-wallet-vectors.json`, including `neg-mldsa87-hashmldsa`. Use a
deterministic entry point only in tests, to check step 6 against
`signature`. Production signing is hedged (fresh random `rnd` or `addrnd`
for every signature), so its signatures differ from the vectors; production
code checks itself with step 7.

Plain initiator only. The Merkle initiator hash is not defined for these
types; the reference client fails a Merkle request with `mldsa87 signatures
cannot initiate with a Merkle hash` (or `slhdsaShake256s ...`). A secondary
(non-initiating) signature of either type is valid on a transaction initiated
by any type. Vectors `neg-*-merkle-initiator`,
`neg-mldsa87-initiator-unset` (Initiator left zero: status `badRequest`,
`missing initiator`) and `neg-mldsa87-initiator-without-publickey`
(Initiator from metadata without `PublicKey`). In the second case the
signature verifies but does not initiate. It is processed as a secondary
signature: charged its own signature fee only and added to its page's
signature set. Nothing marks the transaction initiated, so it is never ready
and never executes; when the page's threshold is met, the page's vote is
refused at the principal with status `notAllowed` (405), `<transaction ID>
has not been initiated`. The wallet MUST set `Initiator` to `H_md` of the
initiating signature before computing `H_tx`.

Signing a pending transaction: since `M` depends only on `H_md` and `H_tx`, a
secondary signer can sign from the transaction hash alone.

One signing operation per transaction. SLH-DSA signing takes about 1.1 s on a
desktop CPU (AIP-061) and may take much longer on a phone or a hardware
signer. Run it off the interactive thread, show progress, do not set a timeout
shorter than the measured signing time of the device, and keep a per
`(H_md, H_tx)` in-flight guard so that no timeout, retry or user action starts
a second signing. A second signature is harmless to the protocol but costs a
second fee.

## 8. Binary and JSON encodings

### 8.1 Field encoding

Every object is a sequence of fields in ascending field number. Each field is
`uvarint(field number)` followed by the value. Field numbers are 1 to 32, so
the tag is one byte equal to the field number.

- `uint`, `enum`: `uvarint(value)`;
- `bool`: `uvarint(1)` for true (false is the zero value and is omitted);
- `bytes`, `string`, `url`: `uvarint(length) || bytes` (a URL as its text,
  for example `acc://alice.acme/book/1`);
- `hash`: 32 raw bytes, no length. Only fields typed `hash` in the tables
  below use this form; a key hash in a key page entry (`KeyHash`,
  `NewKeyHash`) is `bytes` and carries a length prefix (`01 20 <32>`);
- a nested object, an embedded object or a union member (signature,
  transaction body, key page operation, account):
  `uvarint(length) || its encoding`. An embedded object is a group of
  fields that one type includes from another (for example `KeyBook` includes
  `AccountAuth`). In binary it is one field of the including type, holding
  the embedded type's own encoding, and it is always written, even when
  empty (`04 00`). In JSON its fields appear directly in the including
  object, without a wrapper key;
- a repeatable field: the field repeated, once per element, each with its
  own tag (a repeated nested object is length-prefixed each time).

A union member (signature, transaction body, key page operation, account)
always starts with field 1, its type as an enum.

`uvarint` is unsigned LEB128 (7 bits per byte, low group first, high bit set
on every byte but the last). Zero values (0, empty, all-zero hash) are
omitted. Fields this release does not know are kept, in received order, after
the known fields; they are part of the metadata and are signed (vector case
`unrecognized field`; in JSON they appear as `"$epilogue": "<hex>"`).

Decoding, as the reference decoder does it: an object's known fields are read
in ascending field number. A field number that is lower than the one before
it (other than a repetition of a repeatable field) is an error (fields out of
order), and so is a field number above 32. The first field number after the
last known field of the type starts the epilogue: all remaining bytes of
that object, from that field number on, are kept unparsed and written back
unchanged. A wallet MUST do the same and MUST NOT drop, reorder or
re-encode them.

### 8.2 `mldsa87` and `slhdsaShake256s` signatures

Same fields and numbers as `ed25519`:

| Field | Name | Type | Notes |
| --- | --- | --- | --- |
| 1 | Type | enum | 18 (`mldsa87`) or 19 (`slhdsaShake256s`) |
| 2 | PublicKey | bytes | exactly 2,592 / 64 bytes |
| 3 | Signature | bytes | exactly 4,627 / 29,792 bytes |
| 4 | Signer | url | key page or lite identity |
| 5 | SignerVersion | uint | |
| 6 | Timestamp | uint | required for the initiator |
| 7 | Vote | enum (`VoteType`) | accept = 0 (omitted), reject = 1, abstain = 2, suggest = 3; JSON names `accept`, `reject`, `abstain`, `suggest` |
| 8 | TransactionHash | hash | `H_tx`; omitted in the metadata |
| 9 | Memo | string | optional |
| 10 | Data | bytes | optional |

Prefix bytes of the `undelegated` vectors:

```
mldsa87:          01 12 | 02 a0 14 <2592> | 03 93 24 <4627> | 04 17 <23> | 05 01 | 06 01 | 08 <32>
slhdsaShake256s:  01 13 | 02 40 <64>      | 03 e0 e8 01 <29792> | 04 17 <23> | 05 01 | 06 01 | 08 <32>
```

`DelegatedSignature` (type `delegated` = 11): field 1 Type, field 2 Signature
(the wrapped signature, length-prefixed), field 3 Delegator (url). The
`two delegation layers` vector starts `01 0b 02 95 39 01 0b ...` for
ML-DSA-87.

`Transaction`: field 1 `Header` (nested object), field 2 `Body` (union
member). `TransactionHeader` (JSON `header`):

| Field | Name | Type | JSON |
| --- | --- | --- | --- |
| 1 | Principal | url | `principal` |
| 2 | Initiator | hash | `initiator` |
| 3 | Memo | string | `memo` |
| 4 | Metadata | bytes | `metadata` |
| 5 | Expire | nested `ExpireOptions` (field 1 `AtTime`, a time) | `expire` |
| 6 | HoldUntil | nested `HoldUntilOptions` (field 1 `MinorBlock`, uint) | `holdUntil` |
| 7 | Authorities | url, repeatable | `authorities` |
| 8 | HashLock | nested `HashLockOptions` (field 1 `HashAlgorithm` enum, 2 `Hash` bytes, 3 `Expiration` time) | `hashLock` |

Fields 5 to 8 are optional and not used by the vectors. A `time` is written
as the zigzag (signed) varint of the Unix seconds in UTC. Secondary signers
decode transactions they did not build: a wallet that does not know a field
of a transaction MUST keep its bytes unchanged (they are covered by `H_tx`)
and MUST show the user that the transaction carries fields it cannot
display.

`SendTokens` body (transaction type `sendTokens` = 3; JSON `type`
`sendTokens`): field 1 Type, field 2 `Hash` (hash, optional), field 3
`Meta` (optional, `bytes`; raw JSON, a legacy field), field 4 `To` (repeated nested `TokenRecipient`; JSON
`to`). `TokenRecipient`: field 1 `Url` (url; JSON `url`), field 2 `Amount`
(a non-negative big integer, encoded as `bytes` holding its minimal
big-endian form; JSON `amount`, a decimal string).

The `transaction` of every case in `mldsa87-vectors.json` and
`slhdsa-shake256s-vectors.json` is, with `[ ... ]` the length-prefixed
content of the field before it:

```
01 3a [ 01 17 "acc://alice.acme/tokens" | 02 <Initiator, 32 bytes = H_md> ]
02 1e [ 01 03 | 04 1a [ 01 15 "acc://bob.acme/tokens" | 02 01 01 ] ]
```

that is, principal `acc://alice.acme/tokens`, `Initiator = H_md` of the case,
and a `sendTokens` of amount 1 to `acc://bob.acme/tokens`. `H_tx` hashes the
header and body bytes inside the two outer fields (section 7, step 4).

JSON follows `ed25519`: `{"type": "mldsa87", "publicKey": "<hex>",
"signature": "<hex>", "signer": "acc://...", "signerVersion": 1,
"timestamp": 1, "transactionHash": "<hex>"}`, plus `memo`, `data` (hex) and
`vote` when set; `"type": "slhdsaShake256s"` for SLH-DSA; `{"type":
"delegated", "signature": {...}, "delegator": "acc://..."}` for a layer. An
SLH-DSA signature is about 60 KB in hexadecimal JSON. As in binary, zero and
empty values are omitted from the JSON (`signerVersion` 0, `timestamp` 0,
`vote` accept, empty `memo` or `data`, empty `publicKey` and `signature`,
all-zero `transactionHash`).

### 8.3 Key page transactions and key book policy

Transaction bodies (JSON `type` in brackets):

| Body | Field | Name | Type |
| --- | --- | --- | --- |
| `UpdateKeyPage` [`updateKeyPage`] | 1 | Type | enum, 15 |
| | 2 | Operation | key page operation (union), repeated |
| `UpdateKey` [`updateKey`] | 1 | Type | enum, 22 |
| | 2 | NewKeyHash | bytes |

Key page operations (`KeyPageOperationType`; JSON `type`):

| Operation | Field | Name | Type |
| --- | --- | --- | --- |
| `update` = 1 (`UpdateKeyOperation`) | 2 | OldEntry | KeySpecParams |
| | 3 | NewEntry | KeySpecParams |
| `remove` = 2 (`RemoveKeyOperation`) | 2 | Entry | KeySpecParams |
| `add` = 3 (`AddKeyOperation`) | 2 | Entry | KeySpecParams |
| `setThreshold` = 4 | 2 | Threshold | uint |
| `setRejectThreshold` = 6 | 2 | Threshold | uint |
| `setResponseThreshold` = 7 | 2 | Threshold | uint |
| `setSignaturePolicy` = 9 | 2 | Accepted | SignatureFamily (enum), repeated |
| | 3 | Required | SignatureFamily (enum), repeated |

Field 1 of every operation is its type. (`updateAllowed` = 5 is unchanged and
not needed here.)

`KeySpecParams` (a key page entry as given in an operation): field 1
`KeyHash` (bytes), field 2 `Delegate` (url, optional).

JSON field names: `UpdateKeyPage`: `type`, `operation` (array).
`UpdateKey`: `type`, `newKeyHash` (hex). Operations: `type` (`update`,
`remove`, `add`, `setThreshold`, `setRejectThreshold`,
`setResponseThreshold`, `setSignaturePolicy`); `entry` (add, remove);
`oldEntry` and `newEntry` (update); `threshold` (the three threshold
operations); `accepted` and `required` (setSignaturePolicy, arrays of family
names). `KeySpecParams`: `keyHash` (hex), `delegate` (URL). Zero and empty
values are omitted from JSON as from binary.

Byte layout of the vectors:

```
enc-update-key-page-add-mldsa87:   01 0f | 02 26 [ 01 03 | 02 22 [ 01 20 <key hash 32> ] ]
enc-update-key-page-add-delegate:  01 0f | 02 3b [ 01 03 | 02 37 [ 01 20 <32> | 02 13 "acc://bob.acme/book" ] ]
enc-update-key-page-update:        01 0f | 02 4a [ 01 01 | 02 22 [ 01 20 <old 32> ] | 03 22 [ 01 20 <new 32> ] ]
enc-update-key-page-set-threshold: 01 0f | 02 04 [ 01 04 | 02 02 ]
enc-set-signature-policy-op:       01 08 | 02 05 | 02 06 | 03 05 | 03 06
enc-update-key-page-set-policy:    01 0f | 02 0a [ 01 08 02 05 02 06 03 05 03 06 ]
enc-update-key-page-migrate:       01 0f | 02 04 [ 01 08 02 05 ] | 02 26 [ 01 02 | 02 22 [ 01 20 <32> ] ]
enc-update-key:                    01 16 | 02 20 <key hash 32>
```

`[ ... ]` is the length-prefixed content of the field before it. JSON, for
example: `{"type": "updateKeyPage", "operation": [{"type": "add", "entry":
{"keyHash": "<hex>"}}]}` and `{"type": "setSignaturePolicy", "accepted":
["mldsa", "slhdsa"], "required": ["mldsa", "slhdsa"]}`.

`KeyBook` account (account type `keyBook` = 10; JSON `type` `keyBook`):

| Field | Name | Type | JSON |
| --- | --- | --- | --- |
| 1 | Type | enum, 10 | `type` |
| 2 | Url | url | `url` |
| 3 | BookType | enum (`normal` = 0, omitted) | `bookType` |
| 4 | AccountAuth | embedded object | its fields appear at the top level |
| 5 | PageCount | uint | `pageCount` |
| 6 | AcceptedFamilies | SignatureFamily, repeated | `acceptedFamilies` |
| 7 | RequiredFamilies | SignatureFamily, repeated | `requiredFamilies` |

`AccountAuth` (embedded, section 8.1): field 1 `Authorities`, repeated
nested `AuthorityEntry` (JSON `authorities`). `AuthorityEntry`: field 1
`Url` (url; JSON `url`), field 2 `Disabled` (bool; JSON `disabled`). That is why `enc-keybook-policy` nests twice:

```
01 0a | 02 15 "acc://alice.acme/book" | 04 19 [ 01 17 [ 01 15 "acc://alice.acme/book" ] ] | 05 01 | 06 05 | 06 06 | 07 05 | 07 06
```

`AuthoritySignature` (votes, produced by the network, never by a wallet)
gains field 10 `Families` (JSON `families`), after field 9 `Decision`: show
it to users as the families behind a vote.

Vectors: every `enc-*` ID in section 13.3. `enc-set-signature-policy-unordered`
decodes and re-encodes byte for byte; the transaction fails.

## 9. Limits and fees

### 9.1 Definitions

For the signature as submitted (outer signature):

- `S`: length of its canonical binary encoding, unknown fields included;
- `F`: fixed size of the innermost key signature's type: 7,219 for
  `mldsa87`, 29,856 for `slhdsaShake256s`, 0 for every other type;
- `V = S - F`;
- `L`: number of `DelegatedSignature` layers.

### 9.2 Structural check (from `v2-starbase` for every user signature)

1. The innermost signature is a key signature and `L <= 20`.
2. Exact lengths (section 3).
3. `V <= 1,024`. A complete undelegated signature is therefore at most 8,243
   bytes (`mldsa87`) or 30,880 bytes (`slhdsaShake256s`).

A signature that fails is rejected as malformed with status `badRequest`
(400) before verification and before any fee; it is not charged.

Order in the reference executor (the first failure is the error reported):
the envelope gate of section 2; then, per signature, the delegation walk
(innermost key signature, `L <= 20`); the type gate; the structural check,
which tests the public key length, then the signature length, then `V`;
routing; cryptographic verification; the initiator rules; the signer (page
version and key entry); the key book policy; and the fee. A wallet only
needs to avoid producing any of these failures; the order matters only for
which message is reported when several apply.

### 9.3 Fee

```
chunks = max(1, ceil(S / 256))
fee    = chunks + L            (fee units)
```

Every byte is charged, key and signature included. For classical types this
is the existing fee. Each signer pays the fee of its own signature. The
initiator also pays the transaction fee: initiator charge = signature fee +
transaction fee - 1.

Rows from the AIPs (vectors `fee-*`; template in `feeTemplate`: signer
`acc://alice.acme/book/1`, version 1, 6-byte timestamp, `TransactionHash`
set; delegators `acc://bob.acme/book/1` inner, `acc://carol.acme/book/1`
outer). In `feeTemplate`, `keyAndSignatureFill` and `dataFill` are hex byte
values (`00`, and `64`, the byte of ASCII `d`); `memoFill` is the ASCII
character `a`. Only the lengths affect `S`.

| Case | S | V | Chunks | L | Fee units | Credits |
| --- | --- | --- | --- | --- | --- | --- |
| mldsa87, no memo | 7,294 | 75 | 29 | 0 | 29 | 0.29 |
| mldsa87, 300-byte memo | 7,597 | 378 | 30 | 0 | 30 | 0.30 |
| mldsa87, one delegation | 7,322 | 103 | 29 | 1 | 30 | 0.30 |
| mldsa87, two delegations | 7,352 | 133 | 29 | 2 | 31 | 0.31 |
| mldsa87, 946-byte memo | 8,243 | 1,024 | 33 | 0 | 33 | 0.33 |
| mldsa87, 947-byte memo | 8,244 | 1,025 | 33 | 0 | rejected | - |
| slhdsaShake256s, no memo | 29,931 | 75 | 117 | 0 | 117 | 1.17 |
| slhdsaShake256s, 300-byte memo | 30,234 | 378 | 119 | 0 | 119 | 1.19 |
| slhdsaShake256s, one delegation | 29,960 | 104 | 118 | 1 | 119 | 1.19 |
| slhdsaShake256s, two delegations | 29,991 | 135 | 118 | 2 | 120 | 1.20 |
| slhdsaShake256s, 946-byte memo | 30,880 | 1,024 | 121 | 0 | 121 | 1.21 |
| slhdsaShake256s, 947-byte memo | 30,881 | 1,025 | 121 | 0 | rejected | - |
| ed25519, no memo | 169 | 169 | 1 | 0 | 1 | 0.01 |
| ed25519, 300-byte memo | 472 | 472 | 2 | 0 | 2 | 0.02 |
| ed25519, one delegation | 197 | 197 | 1 | 1 | 2 | 0.02 |
| ed25519, two delegations | 227 | 227 | 1 | 2 | 3 | 0.03 |

Chunk boundaries: `mldsa87` `S` = 7,424 is 29 chunks and 7,425 is 30;
`slhdsaShake256s` 29,952 is 117 and 29,953 is 118; `ed25519` 256 is 1 and
257 is 2; `ed25519` `V` = 1,024 is valid and 1,025 rejected. An undelegated
signature costs 29 to 33 units (`mldsa87`) or 117 to 121 units
(`slhdsaShake256s`).

The transaction fee is the existing schedule (`protocol/fee_schedule.go`,
`ComputeTransactionFee`), unchanged by these AIPs; a wallet computes it as it
does today, and the vectors give it as an input. In units (100 units = 1
credit), where `chunks` = ceil(size / 256) of the transaction's binary
encoding (header and body, no signatures), so each 256 bytes after the first
add the per-chunk amount below:

| Body | Units |
| --- | --- |
| `sendTokens`, `issueTokens` | 300 + 100 per recipient after the first + 10 per chunk after the first |
| `createLiteTokenAccount` | 300 + 10 per chunk after the first |
| `updateKeyPage`, `updateAccountAuth` | 300 + 100 per operation after the first + 10 per chunk after the first |
| `updateKey`, `setLiteAccountDelegate` | 300 + 10 per chunk after the first |
| `createTokenAccount`, `createDataAccount` | 2,500 + 10 per chunk after the first |
| `createKeyBook` | 10,000 + 10 per chunk after the first |
| `createKeyPage` | 10,000 + 100 per key after the first + 10 per chunk after the first |
| `createToken` | 500,000 + 10 per chunk after the first |
| `createIdentity` | 50,000 by default (the network fee schedule may lower it for short `.acme` names, sub-identities and bare identities) + 10 per chunk after the first |
| `burnTokens`, `lockAccount` | 10 + 10 per chunk after the first |
| `transferCredits` | 1 + 1 per chunk after the first |
| `releaseLockedOperation` | 1 + 10 per chunk after the first |
| `writeData` | 10 x chunks (1 x chunks if `Scratch`), doubled if `WriteToState` |
| `writeDataTo` | 10 x chunks |
| `addCredits`, `burnCredits`, `acmeFaucet`, `activateProtocolVersion`, `networkMaintenance` | 0 |

The fee is 0 when the principal is a partition URL or the body is not a user
transaction. A transaction over `TransactionSizeMax` is rejected.

Worked totals (vectors `fee-example-*`; a `sendTokens` to one recipient
encoding in at most 256 bytes, transaction fee 300 units):

| Case | Total units | Credits |
| --- | --- | --- |
| mldsa87 initiator | 29 + 300 - 1 = 328 | 3.28 |
| ed25519 initiator | 1 + 300 - 1 = 300 | 3.00 |
| page of mldsa87 keys, threshold 3 | 328 + 29 + 29 = 386 | 3.86 |
| page of ed25519 keys, threshold 3 | 300 + 1 + 1 = 302 | 3.02 |
| slhdsaShake256s initiator | 117 + 300 - 1 = 416 | 4.16 |
| mldsa87 initiator + slhdsaShake256s second | 328 + 117 = 445 | 4.45 |

Not charged: a signature that fails the structural check, and an envelope
rejected before activation. A signature that fails verification is rejected
(`unauthenticated`) at validation. When the signer has too few credits at
execution, the existing rule applies: it is charged 1 unit, if it can pay
that, and the signature fails with `insufficientCredits`. The transaction fee
and `TransactionSizeMax` (20,480 bytes) are unchanged.

## 10. Key pages, migration and key book policy

### 10.1 Adding a post-quantum key

A key page entry stores only the 32-byte key hash. Add
`SHA-256(publicKey)` with `UpdateKeyPage` operation `add` (vector
`enc-update-key-page-add-mldsa87`), signed under the page's current rules.
`CreateKeyPage` and `CreateIdentity` carry the hash the same way. The key
then signs for the page.

### 10.2 Migration recipe (one-key page)

1. Generate or derive the new key; record its family in the wallet.
2. `UpdateKeyPage(book/1, [add M1])`, signed by the existing Ed25519 key
   `E1`.
3. From `v2-wallops`, in one transaction signed by `M1`:
   `UpdateKeyPage(book/1, [setSignaturePolicy accepted = {mldsa},
   remove E1])` (AIP-058 example 1; vector `enc-update-key-page-migrate`).
   Before `v2-wallops`: `UpdateKeyPage(book/1, [remove E1])` signed by `M1`.

Repeat for every page of the book and check delegate books: an account is
only as strong as the weakest key that can authorize for it. Without a
policy, an Ed25519 key on another page or on a delegate book still
authorizes.

For an AND of two families (Ed25519 and ML-DSA-87 during migration, or
ML-DSA-87 and SLH-DSA), follow AIP-058 example 2: add the second key, raise
the threshold to 2 in a separate transaction first, then set
`accepted = required = {both families}` signed by both keys. At threshold 1
the vote shows only one family and the policy transaction fails.

### 10.3 Policy semantics (AIP-058)

- A book has a policy when `acceptedFamilies` or `requiredFamilies` is not
  empty. It applies to every page of the book, including pages created later.
- `acceptedFamilies` empty means every enabled family. Otherwise a signature
  of another family is refused for any page of the book (status
  `unauthorized`), including the initiator.
- `requiredFamilies`: a page votes accept (or reject) only when its threshold
  is met and the counted signatures include every required family. Thresholds
  keep their meaning.
- Votes are counted per delegation route (from `v2-starbase`): signatures
  that reach a page directly and signatures that reach it through a delegate
  are counted separately, for the threshold and for the families. Two
  signatures on different routes do not add up to a threshold of 2.
- A delegate book's vote carries `families`; a delegating book with a
  non-empty `acceptedFamilies` refuses a vote whose families are empty or not
  a subset (refused as a whole).
- Lite identities have no policy.

### 10.4 Setting the policy

- `UpdateKeyPage` whose principal is page 1 of the book (for example
  `acc://alice.acme/book/1`); page 1 may apply it to its own book.
- At most one `setSignaturePolicy` per `UpdateKeyPage`; it may be combined
  with other operations, applied in order.
- It replaces both sets; both empty removes the policy.
- Each set ascending by value, no duplicates, no `unknown`; `required` a
  subset of `accepted` when `accepted` is not empty; every family enabled
  (`slhdsa` from `v2-wallops`, `mldsa` from `v2-starbase`).
- The book's own accept vote on the transaction must exist, and its families,
  intersected with the new `accepted` (or all of them if the new `accepted`
  is empty), must be non-empty and cover the new `required`.
- Page 1's version increases, which voids signatures pending on page 1.

### 10.5 Client checks (AIP-058 7.2)

Before submitting on a book with a policy (or a policy change):

- Compute, from the families the wallet recorded for each key entry and
  delegate, whether every page that must keep working can still reach its
  accept threshold with signatures of accepted families covering every
  required family, on one delegation route (signatures on different routes
  are not counted together). Refuse a `remove`, `update` or threshold change that
  leaves a page unable to do so with the keys the wallet knows; warn when it
  cannot tell (unknown entries or delegates). Page 1 matters most: it is the
  only page that can change the policy.
- Check the rule of section 10.4 against the signatures you are about to
  collect, before asking anyone to sign.
- Check which authorities the transaction requires; other required
  authorities must also accept.
- `UpdateKey` on a page of a policy book is refused (`notAllowed`). Rotate
  with `UpdateKeyPage` and an `update` operation, signed so that the policy
  is met.
- From `v2-starbase` (and at `v2-kourou` once the network sets
  `KourouPatch` to 1 or more), `UpdateKey` increases the page version, as
  `UpdateKeyPage` does; read the page again for `SignerVersion` before the
  next signature.
- Show users the book's policy, the numeric threshold and the required
  families separately, and the `families` of votes.

## 11. Errors a wallet will see

| Status (code) | Message (reference implementation) | Meaning |
| --- | --- | --- |
| badRequest (400) | `unsupported signature type mldsa87` / `... slhdsaShake256s` | Type not active on that partition yet (section 2). |
| badRequest (400) | `unsupported key page operation setSignaturePolicy` | `v2-wallops` not active. |
| badRequest (400) | `malformed mldsa87 signature: public key is 2591 bytes, want 2592` (and the other length forms) | Exact-length check failed; not charged. |
| badRequest (400) | `signature size exceeds 1024 byte entry limit` | `V > 1,024`; not charged. |
| badRequest (400) | `delegated signature exceeded the depth limit (20)` | `L > 20`. |
| badRequest (400) | `invalid user signature: ...` | Delegation does not end in a key signature. |
| unauthenticated (401) | `invalid signature` | Verification failed: wrong mode, context, message, key or transaction (vectors `neg-*` crypto cases). |
| badRequest (400) | `missing initiator` | Header `Initiator` is zero. |
| notAllowed (405) | `<transaction ID> has not been initiated` | A vote reached a transaction that no signature initiated: `Initiator` did not equal the initiating signature's `H_md` (section 7). |
| badTimestamp (412) | `initial signature does not have a timestamp` | Initiator without `Timestamp`. |
| badTimestamp (412) | `invalid timestamp: have <lastUsedOn>, got <timestamp>` | `Timestamp` not greater than the key entry's `lastUsedOn` (section 7, step 1). |
| insufficientCredits (402) | `... has insufficient credits: have X, want Y` | Signer cannot pay; see section 9.3. |
| unauthorized (403) | `<page> cannot sign with family <f>: <book> does not accept it` | Policy refuses the family. |
| unauthorized (403) | `<page> cannot sign with <type>: the signature type has no family and <book> has a signature policy` | Type without a family on a policy book. |
| unauthorized (403) | `<page> refuses the vote of <delegate>: <book> does not accept family <f>` | Delegated vote refused. |
| unauthorized (403) | `<page> refuses the vote of <delegate>: the vote has no signature families and <book> accepts only <set>` | Delegated vote without families refused. |
| notAllowed (405) | `updateKey is not allowed on <page>: <book> has a signature policy; use updateKeyPage` | Section 10.5. |
| badRequest (400) | `an updateKeyPage cannot contain more than one setSignaturePolicy operation` | Section 10.4. |
| badRequest (400) | `setSignaturePolicy can only be applied by page 1 of a book` | Section 10.4. |
| badRequest (400) | `invalid accepted families: ...` / `invalid required families: ...` | Order, duplicate or `unknown` (`signature families are not in ascending order: slhdsa before mldsa`, `duplicate signature family ...`, `a signature family set cannot contain unknown`). |
| badRequest (400) | `signature family <f> is not enabled` | Family not active. |
| badRequest (400) | `the required families [...] are not a subset of the accepted families [...]` | Section 10.4. |
| unauthorized (403) | `setSignaturePolicy requires the accept vote of <book>` | Book's own vote missing. |
| unauthorized (403) | `the vote of <book> has no family in the new accepted families [...]` | Would lock the book out. |
| unauthorized (403) | `the families [...] of the vote of <book> do not cover the new required families [...]` | Sign with every required family. |

A transaction whose signatures meet a threshold but not the required
families stays pending; no error is returned. A signature that does not
initiate because `Initiator` does not equal its `H_md` is processed as a
secondary signature, and the transaction never executes (section 7).

## 12. Platform notes: Dart and Flutter

No Dart package is named here: none has been verified against these vectors.
Whatever library you use must have all of these properties, demonstrated by
the vectors of section 13:

- FIPS 204 final ML-DSA-87 and FIPS 205 final SLH-DSA-SHAKE-256s (not
  Dilithium round 3, not SPHINCS+ round 3, not SHA2 parameter sets);
- pure (external) signing and verification with a caller-supplied context
  string of up to 255 bytes;
- hedged signing with CSPRNG randomness (internal, or a caller-supplied
  32-byte value); deterministic signing available only for tests;
- ML-DSA-87 key generation from a 32-byte seed `xi`; SLH-DSA key generation
  from three caller-supplied 32-byte seeds and loading of the 128-byte
  private key;
- passes the ACVP files and every `neg-*` vector.

If no Dart library meets them, bind a C implementation that does through
`dart:ffi` and run the same vectors against the binding. The public liboqs
SIG API is not sufficient: it has no key generation from a seed for ML-DSA or
SLH-DSA, so it cannot meet the key generation properties above. Bind
`keypair_internal` and the internal sign of the implementation, for example
mldsa-native and slhdsa-c.

- Unicode: Dart has no built-in Unicode normalizer. Refuse a non-ASCII
  mnemonic or passphrase unless an NFKD implementation is available (a
  package or a platform channel); never skip normalization silently
  (section 4.1).
- Caller randomness: if the library takes `rnd` or `addrnd` from the caller,
  check that it uses it: the same value gives the same signature, different
  values give different signatures, and `rnd` = 0 (or `addrnd` = `PK.seed`)
  reproduces the vector signature.

- Randomness: `Random.secure()` from `dart:math`, or the C library's own
  generator. Read the full 32 bytes; fail if the generator fails.
- SLH-DSA signing takes about 1 s in C or Go on a desktop; a pure Dart
  implementation took 70 to 78 s per signature on a desktop in the kit's
  tests, and phones are slower. Run it in a background isolate
  (`Isolate.run`), never on the UI isolate; show progress; guard against a
  second signing (section 7).
- Isolates share no memory: a guard set inside `Isolate.run` protects
  nothing. Compute `H_md`, `H_tx` and `M` and take the guard on the UI
  isolate, sign the 32-byte `M` in the background isolate, and verify and
  complete the signature on return.
- Seeds: keep `xi`, the 128-byte SLH-DSA key and the mnemonic in the
  platform's secure storage (Android Keystore-backed encryption, iOS
  Keychain), zero buffers after use where the language allows, and never log
  them. Make the SLH-DSA backup (`AS5`) a separate, explicit step.
- Size: ML-DSA-87 signatures are about 7.3 KB and SLH-DSA about 30 KB (60 KB
  as hex JSON); size network timeouts and UI accordingly.

## 13. Vector checklist

Files are in `protocol/testdata/`. `pq` = `pq-wallet-vectors.json`.
"Reproduce" means: compute every field from the inputs and compare byte for
byte. Signing vectors are deterministic; your hedged production path is
checked by verifying (step 7), and your deterministic test path by equality.

### 13.1 Algorithm (ACVP, NIST ACVP-Server at the commit recorded in the file)

The ACVP files are excerpts of the NIST files with their field names
unchanged. Every byte field (`seed`, `skSeed`, `skPrf`, `pkSeed`, `pk`, `sk`,
`message`, `context`, `signature`, `additionalRandomness`) is uppercase hex;
`context` is the context string as bytes. A wallet needs only the groups
below. It does not need the SLH-DSA groups whose `signatureInterface` is
`internal` (they test `slh_sign_internal` directly, which a wallet must not
call), and it does not need to sign pre-hash messages, so the `hashAlg`
field of pre-hash groups needs no OID mapping.

| ID | File and group | Checks |
| --- | --- | --- |
| `acvp-mldsa87.json#keyGen` | `keyGen` | `ML-DSA.KeyGen_internal(seed)` gives `pk` |
| `acvp-mldsa87.json#sigGen` | `sigGen`, `preHash` = `pure` (deterministic) | deterministic pure signing of `message` with `context` and `sk` gives `signature` (needs a library that loads the expanded `sk`; otherwise verify `signature` with `pk`) |
| `acvp-mldsa87.json#sigGen-prehash` | `sigGen`, `preHash` = `preHash` | pure verification of `signature` over `message` with `context` MUST fail |
| `acvp-mldsa87.json#sigVer` | `sigVer` (pure) | pure verification gives `testPassed` |
| `acvp-slhdsa-shake256s.json#keyGen` | `keyGen` | `slh_keygen` from `skSeed`, `skPrf`, `pkSeed` gives `pk` and `sk` |
| `acvp-slhdsa-shake256s.json#sigGen` | `sigGen`, external, `pure`, deterministic and not deterministic | pure signing of `message` with `context` gives `signature`; deterministic groups use `addrnd = PK.seed`, the others use `addrnd = additionalRandomness` (a library that cannot take a caller `addrnd` checks those by verification) |
| `acvp-slhdsa-shake256s.json#sigGen-prehash` | `sigGen`, external, `preHash` | pure verification of `signature` over `message` with `context` MUST fail |
| `acvp-slhdsa-shake256s.json#sigVer` | `sigVer`, external, `pure` | pure verification gives `testPassed` |
| `acvp-slhdsa-shake256s.json#sigGen-internal` | `sigGen`, `signatureInterface` = `internal` | not applicable to a wallet (do not call `slh_sign_internal`) |
| `acvp-slhdsa-shake256s.json#sigVer-internal` | `sigVer`, `signatureInterface` = `internal` | not applicable to a wallet |

### 13.2 Protocol signing chain (existing files)

| ID | File | Checks |
| --- | --- | --- |
| `mldsa87-vectors.json#seed` | mldsa87-vectors.json | seed to public key and key hash |
| `mldsa87-vectors.json#undelegated` | mldsa87-vectors.json | metadata, H_md, H_tx, M, M', signature, binary, JSON |
| `mldsa87-vectors.json#two delegation layers` | mldsa87-vectors.json | same, two delegation layers; M from the outer metadata |
| `mldsa87-vectors.json#unrecognized field` | mldsa87-vectors.json | unknown field 11 kept, signed, `$epilogue` in JSON |
| `slhdsa-shake256s-vectors.json#key` | slhdsa-shake256s-vectors.json | seeds to private key, public key, key hash, lite identity |
| `slhdsa-shake256s-vectors.json#undelegated` | slhdsa-shake256s-vectors.json | as for ML-DSA-87 |
| `slhdsa-shake256s-vectors.json#two delegation layers` | slhdsa-shake256s-vectors.json | as for ML-DSA-87; `innerSigningHash` is the wrong M |
| `slhdsa-shake256s-vectors.json#unrecognized field` | slhdsa-shake256s-vectors.json | as for ML-DSA-87 |

### 13.3 `pq-wallet-vectors.json`

| ID | Checks |
| --- | --- |
| `constants` | type, family, operation and version values; contexts; sizes; limits |
| `derive-mldsa87-aip057-0` | AIP-057 mnemonic, index 0: BIP-39 seed, master k/c, xi, public key, key hash, AC4, AS4, lite identity and token account |
| `derive-mldsa87-aip057-1` | same, index 1 |
| `derive-mldsa87-aip057-2` | same, index 2 |
| `derive-mldsa87-12word-0` | second 12-word mnemonic |
| `derive-mldsa87-passphrase-0` | standard BIP-39 passphrase case: 24-word mnemonic, passphrase `TREZOR` |
| `derive-ed25519-0` | SLIP-10 ed25519, index 0': seed, public key, key hash, AC1, AS1, lite identity |
| `derive-ed25519-1` | same, index 1' |
| `derive-eth-0` | BIP-32 secp256k1 at `m/44'/60'/0'/0/0`: key, 65-byte public key, 20-byte hash, `0x` text, lite identity |
| `derive-btc-0` | BIP-32 secp256k1 at `m/44'/0'/0'/0/0`: key, 33-byte public key, RIPEMD-160 hash, `BT` and WIF text, lite identity |
| `derive-rcd1-0` | secp256k1 tree at `m/44'/131'/0'/0/0`, result used as an Ed25519 seed: RCD-1 hash, `FA` and `Fs` text, lite identity |
| `keytext-mldsa87-0` | seed 00..1f: public key, key hash, AC4, AS4, lite identity and token account |
| `keytext-slhdsa-0` | seeds 00..5f: private key, public key, key hash, AC5, AS5, lite identity and token account |
| `keytext-slhdsa-bad-root` | import with a wrong PK.root MUST fail; the AS5 text MUST NOT parse |
| `fee-mldsa87-no-memo` | S, V, chunks, L, fee (AIP-057 7.2) |
| `fee-mldsa87-memo-300` | same |
| `fee-mldsa87-one-delegation` | same |
| `fee-mldsa87-two-delegations` | same |
| `fee-ed25519-no-memo` | same, classical fee unchanged |
| `fee-ed25519-memo-300` | same |
| `fee-ed25519-one-delegation` | same |
| `fee-ed25519-two-delegations` | same |
| `fee-mldsa87-boundary-s7424` | S = 7,424 is 29 chunks (memo 63 and data 63 bytes) |
| `fee-mldsa87-boundary-s7425` | S = 7,425 is 30 chunks |
| `fee-mldsa87-memo-946` | V = 1,024, S = 8,243, valid, 33 units |
| `fee-mldsa87-memo-947` | V = 1,025, rejected |
| `fee-slhdsa-no-memo` | S, V, chunks, L, fee (AIP-061 8.2) |
| `fee-slhdsa-memo-300` | same |
| `fee-slhdsa-one-delegation` | same |
| `fee-slhdsa-two-delegations` | same |
| `fee-slhdsa-memo-946` | V = 1,024, S = 30,880, valid, 121 units |
| `fee-slhdsa-memo-947` | V = 1,025, rejected |
| `fee-slhdsa-boundary-s29952` | 117 chunks |
| `fee-slhdsa-boundary-s29953` | 118 chunks |
| `fee-ed25519-boundary-s256` | 1 chunk |
| `fee-ed25519-boundary-s257` | 2 chunks |
| `fee-ed25519-boundary-v1024` | valid |
| `fee-ed25519-boundary-v1025` | rejected |
| `fee-example-initiator-mldsa87` | 328 units |
| `fee-example-initiator-ed25519` | 300 units |
| `fee-example-multisig-mldsa87` | 386 units |
| `fee-example-multisig-ed25519` | 302 units |
| `fee-example-initiator-slhdsa` | 416 units |
| `fee-example-mldsa87-and-slhdsa` | 445 units |
| `neg-mldsa87-empty-context` | signature over M with empty context fails protocol verification |
| `neg-mldsa87-wrong-context` | context `accumulate/sig/v2` fails |
| `neg-mldsa87-slhdsa-context` | SLH-DSA context fails |
| `neg-mldsa87-prefix-twice` | M' signed as the message fails |
| `neg-mldsa87-no-outer-sha256` | `H_md \|\| H_tx` signed fails |
| `neg-mldsa87-prehash-representative` | OID \|\| SHA-256(M) signed as pure fails |
| `neg-mldsa87-hashmldsa` | real HashML-DSA (SHA-256) signature fails; internal message starts with 01 |
| `neg-mldsa87-publickey-2591` | structural reject, exact message |
| `neg-mldsa87-publickey-2593` | same |
| `neg-mldsa87-signature-4626` | same |
| `neg-mldsa87-signature-4628` | same |
| `neg-mldsa87-merkle-initiator` | client refuses Merkle initiation |
| `neg-mldsa87-initiator-unset` | zero Initiator: `missing initiator` |
| `neg-mldsa87-initiator-without-publickey` | wrong Initiator: signature verifies, does not initiate, transaction never executes |
| `neg-slhdsa-empty-context` | empty context fails |
| `neg-slhdsa-mldsa-context` | ML-DSA-87 context fails |
| `neg-slhdsa-wrong-context` | context `accumulate/sig/slhdsa/v2` fails |
| `neg-slhdsa-hashslhdsa` | real HashSLH-DSA (SHA-256) signature fails |
| `neg-slhdsa-prefix-twice` | M' signed as the message fails |
| `neg-slhdsa-no-outer-sha256` | `H_md \|\| H_tx` signed fails |
| `neg-slhdsa-publickey-63` | structural reject |
| `neg-slhdsa-publickey-65` | same |
| `neg-slhdsa-signature-29791` | same |
| `neg-slhdsa-signature-29793` | same |
| `neg-slhdsa-merkle-initiator` | client refuses Merkle initiation |
| `enc-update-key-page-add-mldsa87` | UpdateKeyPage add of an ML-DSA-87 key hash, binary and JSON |
| `enc-update-key-page-add-slhdsa` | same for SLH-DSA |
| `enc-set-signature-policy-op` | the operation alone |
| `enc-update-key-page-set-policy` | UpdateKeyPage with accepted = required = {mldsa, slhdsa} |
| `enc-update-key-page-migrate` | setSignaturePolicy {mldsa} then remove of the Ed25519 key |
| `enc-update-key-page-add-delegate` | add with a key hash and a delegate URL |
| `enc-update-key-page-update` | update: old entry Ed25519 key hash, new entry ML-DSA-87 key hash |
| `enc-update-key-page-set-threshold` | setThreshold 2 |
| `enc-update-key` | UpdateKey body (refused on a policy book) |
| `enc-keybook-policy` | KeyBook with both sets |
| `enc-set-signature-policy-unordered` | out-of-order set round-trips; the transaction fails |

How to use each kind:

- `derive-*`, `keytext-*`: reproduce every field from `mnemonic`,
  `passphrase`, `path` (or the seeds), and parse `publicKeyText` and
  `privateKeyText` back to the same bytes.
- `fee-*`: build the signature from `feeTemplate`, `memoLength`, `dataLength`
  and `delegators`; your encoder must give `S`; your fee and structural code
  must give `chunks`, `feeUnits` and `valid`.
- `fee-example-*`: your fee estimate for each signer must give
  `chargedUnits` and `totalUnits`.
- `neg-*` with `signature`: `Verify(publicKey, M, signature, protocol ctx)`
  of the base vector (`baseVector`) MUST be false, and your
  verify-before-release step MUST refuse it. Optionally, check that your
  library reproduces `signature` from `signedMessage`, `signedContext` and
  `preHash` in deterministic mode, which proves you can detect that mistake.
- `neg-*` with `mutation`: apply it to the base vector's signature, encode,
  compare length and SHA-256, and check that your pre-submission structural
  check rejects it.
- `neg-*-initiator-*`: reproduce `transactionHash`, `signedMessage` and
  `signature` from `transaction` and `metadataHash`; check that your
  builder's transaction for the base vector differs from `transaction`; and
  check that your pre-submission check (header `Initiator` equals `H_md` of
  the signature) refuses it.
- `enc-*`: encode from the JSON and compare `binary`; decode `binary` and
  compare the JSON; compare `binarySha256`.

Regenerating (maintainers): `PQ_WALLET_VECTORS_UPDATE=1 go test ./protocol
-run TestPQWalletVectors`. The HashML-DSA signature of
`neg-mldsa87-hashmldsa` comes from `testdata/pq-wallet-hashmldsa87.json`,
which `tools/mldsa-xtest` (Go 1.27 `crypto/mldsa`, external mu) generates
with `MLDSA_XTEST_UPDATE=1 go test -run TestHashMLDSA` and checks against
FIPS 204 `Verify_internal` and the NIST ACVP HashML-DSA vector; CIRCL, which
the protocol uses, has no HashML-DSA signer.

## 14. Sources

- AIP-057 ML-DSA-87 signatures, AIP-058 signature-type policy on key books,
  AIP-061 SLH-DSA signatures (governance/aip drafts).
- FIPS 204 (ML-DSA), FIPS 205 (SLH-DSA), BIP-39, BIP-32, BIP-44, SLIP-10,
  SLIP-44.
- Reference implementation: `protocol/` (signature types, structural check,
  fee), `pkg/types/address/` (text formats), `pkg/client/signing/` (builder),
  and the reference wallet's `cmd/accumulate/walletd/bip44`.
