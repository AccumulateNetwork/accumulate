# Transaction header fields 5 to 8

A transaction header has eight fields (`protocol/transaction.yml`, `TransactionHeader`). Fields 1 to 4
(`Principal`, `Initiator`, `Memo`, `Metadata`) are covered elsewhere. This document says what the executor does
with the other four, as of executor v2-kourou. Each is optional; a header without it encodes as before.

All four are part of the header, so they are part of the transaction hash, and a signature over the transaction
covers them.

## 5. `Expire` (`ExpireOptions`)

`Expire.AtTime` is a time. From v2-baikonur:

- **At execution.** When the transaction is ready to execute and the block time is after `AtTime`, it is not
  executed. It is recorded as failed with status `Expired` ("transaction deadline exceeded").
  `internal/core/execute/v2/block/transaction.go:52-58`.
- **While pending.** A pending transaction, and the active signature sets for it, are scheduled to expire at a
  major block. With `AtTime` set, that is the first major block whose scheduled time is at or after `AtTime`,
  and at least the next major block. Without it, or before v2-baikonur, it is the network default (the
  maximum). `block_end.go`, `recordTransactionExpiration`. When that major block is reached, the transaction is
  recorded as failed with status `Expired`, and refunds are issued as for any failure.

The time compared is always the block time, never a node's clock.

Before v2-baikonur, `Expire` has no effect.

## 6. `HoldUntil` (`HoldUntilOptions`)

`HoldUntil.MinorBlock` is a directory minor block height. When it is set and not zero:

- An authority that decides (its threshold is met) does not send its vote at once if the latest directory block
  this partition knows of, from the directory anchors it has received, is below `MinorBlock`. The vote is
  stored in the partition ledger's events under that height. If an authority has several pages that decide,
  the one with the lowest page number is kept. `sig_common.go`, `maybeSendAuthoritySignature` and
  `recordOnHoldAuthSig`.
- When a directory anchor for a minor block at or above that height is processed, every vote held for heights up
  to it is sent, and the active signature sets are cleared. `msg_transaction.go`, `processDirAnchor`,
  `releaseHeldAuthSigs`.

So the transaction cannot execute before the directory reaches `MinorBlock` as seen by the principal's partition.
It still executes only when its votes and other conditions are met. `HoldUntil` does not stop it from expiring.

## 7. `Authorities` (list of URLs)

From v2-baikonur, the listed authorities must approve the transaction as well as the principal's own authorities:

- Signing sends a signature request to each listed authority, as for the principal's authorities.
  `sig_user.go`, `sendSignatureRequests`.
- The transaction is not ready until each listed authority has voted. This also applies when the transaction's
  executor decides readiness itself. `transaction.go`, `transactionIsReady`, `checkAuth`.
- A vote from a listed authority is accepted as authorized for the principal. `sig_common.go`,
  `signerIsAuthorized`.
- From v2-vandenberg, a transaction initiated by a lite identity cannot list authorities (BadRequest).
  `sig_user.go`, `check`.
- An empty entry names no one and is skipped (#4646).

Before v2-baikonur, `Authorities` has no effect.

## 8. `HashLock` (`HashLockOptions`)

`HashLock` is read only by `SendTokens`. For any other transaction type it has no effect, although it is still
part of the hash.

For `SendTokens`:

- **Checks.** `Hash` is not empty and has the length of `HashAlgorithm`: 32 bytes for SHA256 and SHA256D,
  20 bytes for HASH160. Other algorithms are refused. `Expiration` is required, at least 10 minutes and at most
  30 days ahead. `chain/send_tokens.go`, `check`.
- **Effect.** Each output is sent as a `SyntheticLockedDeposit` carrying the algorithm, hash, expiration,
  token, amount and sender, instead of a `SyntheticDepositTokens`. The sender is debited at once.
- **Release.** The recipient executes `ReleaseLockedOperation` with the preimage. It succeeds if the preimage
  hashes to `Hash` with the algorithm (SHA256; SHA256 twice; RIPEMD-160 of SHA256), the deposit has not been
  released, and the partition ledger's timestamp (the block time) is not after `Expiration`. The tokens are
  credited to the recipient. `chain/release_locked_operation.go`.
- **Expiry.** A locked deposit is scheduled to expire at the first major block at or after `Expiration`. If it
  has not been released by then, it is marked `Expired` and the amount is refunded to the sender (burned back to
  the issuer if the sender issues the token). `chain/synthetic_locked_deposit.go`, `registerForExpiration`;
  `block/msg_transaction.go`, `expireLockedDeposit`.

## What a proof of a transaction can rely on

- `Expire` and `HoldUntil` change only when a transaction may execute, never what it does. A proof that the
  transaction was delivered already implies both were satisfied.
- `Authorities` adds approvals. A proof of authorization must include a vote from each listed authority, as well
  as from the principal's authorities.
- `HashLock` changes what a `SendTokens` produces: locked deposits, not deposits. A proof that tokens reached the
  recipient must show the `ReleaseLockedOperation`, not only the `SendTokens`.
