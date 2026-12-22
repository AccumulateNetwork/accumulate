// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package messaging

import (
	"bytes"
	"fmt"
	"sort"

	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// Normalize converts an envelope into a normalized bundle of messages.
//
//   - Every transaction and signature is converted into a message.
//   - If any transaction is not signed, the envelope is rejected.
//   - If any signature does _not_ specify a transaction hash, the envelope is
//     rejected unless the envelope specifies a default transaction hash or
//     contains exactly one transaction.
//   - If the transaction corresponding to a signature is not present, a
//     placeholder transaction is added.
//   - If any message, or any message another carries, is malformed in a way
//     that naming, routing or recording it would read through, the envelope
//     is rejected.
func (e *Envelope) Normalize() ([]Message, error) {
	return e.normalize(false)
}

// NormalizeV1 normalizes an envelope as the v1 executor did. It leaves out
// the checks added after v1 was retired (1.4.6.12 and later) that refuse a
// message v1 executed, so that blocks executed under v1 replay the same. Use
// it only to execute a block under the v1 executor; validating a submission
// and executing under any later executor use [Envelope.Normalize].
func (e *Envelope) NormalizeV1() ([]Message, error) {
	return e.normalize(true)
}

func (e *Envelope) normalize(v1 bool) ([]Message, error) {
	// Validate the envelope's TxHash
	var defaultTxID *url.TxID
	switch len(e.TxHash) {
	case 32:
		defaultTxID = protocol.UnknownUrl().WithTxID(*(*[32]byte)(e.TxHash))
	case 0:
		// Ok
	default:
		return nil, fmt.Errorf("invalid hash length: want 32, got %d", len(e.TxHash))
	}

	// Convert everything to messages
	messages := make([]Message, 0, len(e.Messages)+len(e.Transaction)+len(e.Signatures))
	messages = append(messages, e.Messages...)
	for _, txn := range e.Transaction {
		messages = append(messages, &TransactionMessage{Transaction: txn})
	}
	for _, sig := range e.Signatures {
		messages = append(messages, &SignatureMessage{Signature: sig})
	}
	for i, msg := range messages {
		if err := wellFormed(msg, v1); err != nil {
			return nil, errors.BadRequest.WithFormat("message %d: %w", i, err)
		}
	}

	// Collect a set of all transaction hashes
	unsigned := map[[32]byte]struct{}{}
	for i, msg := range messages {
		txn, ok := msg.(*TransactionMessage)
		if !ok {
			continue
		}
		hash, err := getTxnHash(txn.Transaction, defaultTxID)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("message %d: %w", i, err)
		}

		unsigned[*(*[32]byte)(hash)] = struct{}{}
	}

	// If envelope.TransactionHash is unset and there's exactly one transaction,
	// use that transaction as the default to sign
	if defaultTxID == nil && len(unsigned) == 1 {
		for hash := range unsigned {
			defaultTxID = protocol.UnknownUrl().WithTxID(hash)
		}
	}

	// Ensure every signature hash a transaction hash and collect a set of all
	// signed transaction hashes
	missing := map[[32]byte]struct{}{}
	for i, msg := range messages {
		sig, ok := msg.(*SignatureMessage)
		if !ok {
			continue
		}

		switch {
		case sig.TxID != nil:
			// Message specifies the transaction ID
			missing[sig.TxID.Hash()] = struct{}{}

		case sig.Signature.GetTransactionHash() != [32]byte{}:
			// Signature specifies the transaction hash
			sig.TxID = protocol.UnknownUrl().WithTxID(sig.Signature.GetTransactionHash())
			missing[sig.Signature.GetTransactionHash()] = struct{}{}

		case defaultTxID != nil:
			// Use the default hash
			sig.TxID = defaultTxID
			missing[defaultTxID.Hash()] = struct{}{}

		default:
			return nil, errors.BadRequest.WithFormat("signature %d: missing hash", i)
		}
	}

	// Add a placeholder for any signed transactions that are not present
	for hash := range unsigned {
		delete(missing, hash)
	}
	for hash := range missing {
		messages = append(messages, &TransactionMessage{
			Transaction: &protocol.Transaction{
				Body: &protocol.RemoteTransaction{
					Hash: hash,
				},
			},
		})
	}

	// Check for unsigned transactions
	for i, msg := range messages {
		if msg, ok := UnwrapAs[MessageForTransaction](msg); ok {
			id := msg.GetTxID()
			if id == nil {
				return nil, errors.BadRequest.WithFormat("message %d: missing transaction ID", i)
			}
			delete(unsigned, id.Hash())
		}
	}
	for hash := range unsigned {
		return nil, errors.BadRequest.WithFormat("transaction %X is not signed", hash[:4]) //nolint:rangevarref
	}

	// A message named without an account cannot have its status recorded,
	// nor can one carried by another (#4667)
	if !v1 {
		for i, msg := range messages {
			if err := named(msg); err != nil {
				return nil, errors.BadRequest.WithFormat("message %d: %w", i, err)
			}
		}
	}

	return messages, nil
}

// named refuses a message, or a message it carries, whose ID names no
// account. Execution records and encodes the ID of every message it reaches,
// including one carried by a sequenced, synthetic or block anchor message,
// and an ID with no account cannot be encoded. The caller has already checked
// the message with [wellFormed].
func named(msg Message) error {
	for msg != nil {
		if id := msg.ID(); id == nil || id.Account() == nil {
			return errors.BadRequest.With("missing account")
		}
		switch m := msg.(type) {
		case *BlockAnchor:
			msg = m.Anchor
		case interface{ Unwrap() Message }:
			msg = m.Unwrap()
		default:
			return nil
		}
	}
	return nil
}

// wellFormed refuses a message missing a field that naming, routing or
// executing it reads (#4572), before anything reads it: Normalize, validation
// filling a refused message's status with its ID, and block execution all
// name a message. A field whose absence is refused further on is left to that
// refusal, so no message that was refused or executed before changes its
// outcome.
//
// The transaction a signature or signature request names is checked by the
// caller once top-level signatures have been given one. A credit payment's is
// checked here, since its ID is read through it, including where a block
// anchor carries it and the caller names it through the anchor (#4667).
//
// For v1, the signature checks added in 1.4.6.12 and later are left out; see
// [Envelope.NormalizeV1].
func wellFormed(msg Message, v1 bool) error {
	switch m := msg.(type) {
	case nil:
		return errors.BadRequest.With("missing message")
	case *TransactionMessage:
		if m.Transaction == nil {
			return errors.BadRequest.With("missing transaction")
		}
		if m.Transaction.Body == nil {
			return errors.BadRequest.With("missing transaction body")
		}
	case *SignatureMessage:
		if m.Signature == nil {
			return errors.BadRequest.With("missing signature")
		}
		if v1 {
			return nil
		}
		return signatureNamed(m.Signature, m.TxID != nil)
	case *CreditPayment:
		if m.TxID == nil {
			return errors.BadRequest.With("missing transaction ID")
		}
	case *BlockAnchor:
		if m.Anchor == nil {
			return errors.BadRequest.With("missing anchor")
		}
		return wellFormed(m.Anchor, v1)
	case interface{ Unwrap() Message }:
		// Sequenced, synthetic and bad synthetic messages
		if m.Unwrap() == nil {
			return errors.BadRequest.With("missing message")
		}
		return wellFormed(m.Unwrap(), v1)
	}
	return nil
}

func getTxnHash(txn *protocol.Transaction, defaultTxID *url.TxID) ([]byte, error) {
	if txn.Body == nil {
		return nil, errors.BadRequest.With("nil body")
	}

	hash := txn.GetHash()
	switch {
	case len(hash) == 32:
		// Normal transaction or a remote transaction that includes a hash
		return hash, nil

	case defaultTxID != nil:
		// Envelope specifies the transaction hash
		h := defaultTxID.Hash()
		hash = h[:]

		// Set the remote transaction's hash
		if remote, ok := txn.Body.(*protocol.RemoteTransaction); ok {
			remote.Hash = defaultTxID.Hash()
		}

		return hash, nil

	default:
		// No hash
		return nil, errors.BadRequest.With("remote transaction: missing hash")
	}
}

// Sort sorts the summary's record and state tree update lists.
func (s *BlockSummary) Sort() {
	sort.Slice(s.RecordUpdates, sortUpdates(s.RecordUpdates))
	sort.Slice(s.StateTreeUpdates, sortUpdates(s.StateTreeUpdates))
}

// Sort sorts the summary's record and state tree update lists.
func (s *BlockSummary) IsSorted() bool {
	return true &&
		sort.SliceIsSorted(s.RecordUpdates, sortUpdates(s.RecordUpdates)) &&
		sort.SliceIsSorted(s.StateTreeUpdates, sortUpdates(s.StateTreeUpdates))
}

func (u *RecordUpdate) keyHash() [32]byte    { return u.Key.Hash() }
func (u *StateTreeUpdate) keyHash() [32]byte { return u.Key.Hash() }

func sortUpdates[T interface{ keyHash() [32]byte }](l []T) func(i, j int) bool {
	return func(i, j int) bool {
		a, b := l[i].keyHash(), l[j].keyHash()
		return bytes.Compare(a[:], b[:]) < 0
	}
}

// signatureNamed refuses a signature whose transaction hash or routing
// location cannot be read without a nil dereference. Every delegated or remote
// wrapper must hold an inner signature (#4660), and every delegated signature
// must name its delegator (#4667).
func signatureNamed(sig protocol.Signature, hasTxID bool) error {
	// A remote signature in a message that names its transaction is routed by
	// the remote; what it wraps need not name the transaction itself
	needTxID := true
	for {
		switch s := sig.(type) {
		case nil:
			return errors.BadRequest.With("missing inner signature")
		case *protocol.DelegatedSignature:
			if s.Delegator == nil {
				return errors.BadRequest.With("missing delegator")
			}
			sig = s.Signature
		case *protocol.RemoteSignature:
			if hasTxID {
				needTxID = false
			}
			sig = s.Signature
		case *protocol.AuthoritySignature:
			if needTxID && s.TxID == nil && (!hasTxID || len(s.Delegator) == 0) {
				return errors.BadRequest.With("missing transaction ID")
			}
			return nil
		default:
			return nil
		}
	}
}
