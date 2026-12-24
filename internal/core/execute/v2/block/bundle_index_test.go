// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// scanSignature is GetSignatureAs as it was before the bundle index (#4670).
func scanSignature(b *bundle, batch *database.Batch, hash [32]byte) (protocol.Signature, error) {
	for _, msg := range b.messages {
		sig, ok := messaging.UnwrapAs[messaging.MessageWithSignature](msg)
		if ok && sig.Hash() == hash {
			return sig.GetSignature(), nil
		}
	}
	var msg messaging.MessageWithSignature
	err := batch.Message(hash).Main().GetAs(&msg)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	return msg.GetSignature(), nil
}

// scanTransaction is getTransaction as it was before the bundle index (#4670).
func scanTransaction(b *bundle, batch *database.Batch, hash [32]byte) (*protocol.Transaction, error) {
	for _, msg := range b.messages {
		if blk, ok := msg.(*messaging.BlockAnchor); ok && b.Executor.globals.Active.ExecutorVersion.V2BaikonurEnabled() {
			msg = blk.Anchor
		}
		txn, ok := messaging.UnwrapAs[messaging.MessageWithTransaction](msg)
		if ok &&
			txn.GetTransaction().Body.Type() != protocol.TransactionTypeRemote &&
			txn.Hash() == hash {
			return txn.GetTransaction(), nil
		}
	}
	var txn messaging.MessageWithTransaction
	err := batch.Message(hash).Main().GetAs(&txn)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	return txn.GetTransaction(), nil
}

type lookupResult struct {
	value    any
	failed   bool
	panicked bool
}

func lookup[T any](fn func() (T, error)) (r lookupResult) {
	defer func() {
		if recover() != nil {
			r = lookupResult{panicked: true}
		}
	}()
	v, err := fn()
	if err != nil {
		return lookupResult{failed: true}
	}
	return lookupResult{value: v}
}

// TestBundleIndexMatchesScan checks that the bundle index returns the same
// object (pointer identity) as the ordered scan it replaced, for every hash in
// the bundle and for missing ones, with duplicates, remote placeholders, block
// anchors, wrapped messages and a message whose hash panics.
func TestBundleIndexMatchesScan(t *testing.T) {
	seed := sha256.Sum256([]byte("key"))
	key := ed25519.NewKeyFromSeed(seed[:])

	newTxn := func(memo string) *protocol.Transaction {
		txn := new(protocol.Transaction)
		txn.Header.Principal = protocol.AccountUrl("alice")
		txn.Header.Memo = memo
		txn.Body = &protocol.BurnCredits{Amount: 1}
		return txn
	}
	remote := func(txn *protocol.Transaction) *protocol.Transaction {
		r := new(protocol.Transaction)
		r.Body = &protocol.RemoteTransaction{Hash: txn.Hash()}
		return r
	}
	newSig := func(txn *protocol.Transaction, ts uint64) *protocol.ED25519Signature {
		sig := &protocol.ED25519Signature{
			PublicKey:       key[32:],
			Signer:          protocol.AccountUrl("alice", "book", "1"),
			SignerVersion:   1,
			Timestamp:       ts,
			TransactionHash: txn.Hash(),
		}
		h := txn.Hash()
		protocol.SignED25519(sig, key, nil, h[:])
		return sig
	}

	t1, t2, t3 := newTxn("1"), newTxn("2"), newTxn("3")
	s1, s2 := newSig(t1, 1), newSig(t2, 2)
	anchorTxn := new(protocol.Transaction)
	anchorTxn.Header.Principal = protocol.PartitionUrl("bvn0").JoinPath(protocol.AnchorPool)
	anchorTxn.Body = &protocol.BlockValidatorAnchor{PartitionAnchor: protocol.PartitionAnchor{Source: protocol.PartitionUrl("bvn1"), MinorBlockIndex: 3}}

	seq := func(m messaging.Message, n uint64) *messaging.SequencedMessage {
		return &messaging.SequencedMessage{Message: m, Source: protocol.PartitionUrl("bvn1"), Destination: protocol.PartitionUrl("bvn0"), Number: n}
	}

	messages := []messaging.Message{
		// A remote placeholder before the full transaction
		&messaging.TransactionMessage{Transaction: remote(t1)},
		&messaging.SignatureMessage{Signature: s1, TxID: t1.ID()},
		&messaging.TransactionMessage{Transaction: t1},
		// The same signature twice, as different objects
		&messaging.SignatureMessage{Signature: s2, TxID: t2.ID()},
		&messaging.SignatureMessage{Signature: newSig(t2, 2), TxID: t2.ID()},
		// The same transaction twice
		&messaging.TransactionMessage{Transaction: t2},
		&messaging.TransactionMessage{Transaction: t2.Copy()},
		// A block anchor carrying a full and a remote anchor transaction
		&messaging.BlockAnchor{Signature: newSig(anchorTxn, 3), Anchor: seq(&messaging.TransactionMessage{Transaction: anchorTxn}, 1)},
		&messaging.BlockAnchor{Signature: newSig(t3, 4), Anchor: seq(&messaging.TransactionMessage{Transaction: remote(t3)}, 2)},
		// Wrapped messages
		&messaging.SyntheticMessage{Message: seq(&messaging.SignatureMessage{Signature: newSig(t3, 5), TxID: t3.ID()}, 3)},
		&messaging.BadSyntheticMessage{Message: seq(&messaging.TransactionMessage{Transaction: t3}, 4)},
	}

	var hashes [][32]byte
	for _, m := range messages {
		hashes = append(hashes, m.Hash())
		if s, ok := messaging.UnwrapAs[messaging.MessageWithSignature](m); ok {
			hashes = append(hashes, s.Hash())
		}
		if x, ok := messaging.UnwrapAs[messaging.MessageWithTransaction](m); ok {
			hashes = append(hashes, x.Hash())
		}
	}
	hashes = append(hashes, t1.Hash(), t2.Hash(), t3.Hash(), anchorTxn.Hash(), sha256.Sum256([]byte("missing")))

	// A signature message with no signature panics when hashed, and so does
	// a transaction message with no body. Put each at several positions.
	panickers := []messaging.Message{
		nil,
		&messaging.SignatureMessage{TxID: t1.ID()},
		&messaging.TransactionMessage{Transaction: new(protocol.Transaction)},
	}

	var hits, panics, misses int
	db := database.OpenInMemory(nil)
	batch := db.Begin(false)
	defer batch.Discard()

	for _, baikonur := range []bool{false, true} {
		globals := new(Globals)
		if baikonur {
			globals.Active.ExecutorVersion = protocol.ExecutorVersionV2Baikonur
		} else {
			globals.Active.ExecutorVersion = protocol.ExecutorVersionV2
		}
		exec := &Executor{globals: globals}

		for pi, p := range panickers {
			for pos := 0; pos <= len(messages); pos++ {
				if p == nil && pos > 0 {
					break
				}
				msgs := append([]messaging.Message{}, messages[:pos]...)
				if p != nil {
					msgs = append(msgs, p)
				}
				msgs = append(msgs, messages[pos:]...)

				t.Run(fmt.Sprintf("baikonur=%v/panicker=%d/pos=%d", baikonur, pi, pos), func(t *testing.T) {
					indexed := &bundle{Block: &Block{Executor: exec}, messages: msgs}
					scanned := &bundle{Block: &Block{Executor: exec}, messages: msgs}
					for _, h := range hashes {
						want := lookup(func() (protocol.Signature, error) { return scanSignature(scanned, batch, h) })
						got := lookup(func() (protocol.Signature, error) { return indexed.GetSignatureAs(batch, h) })
						require.Equal(t, want.failed, got.failed, "signature %x", h)
						require.Equal(t, want.panicked, got.panicked, "signature %x", h)
						require.True(t, want.value == got.value, "signature %x: not the same object", h)

						wantT := lookup(func() (*protocol.Transaction, error) { return scanTransaction(scanned, batch, h) })
						gotT := lookup(func() (*protocol.Transaction, error) { return indexed.getTransaction(batch, h) })
						require.Equal(t, wantT.failed, gotT.failed, "transaction %x", h)
						require.Equal(t, wantT.panicked, gotT.panicked, "transaction %x", h)
						require.True(t, wantT.value == gotT.value, "transaction %x: not the same object", h)

						for _, r := range []lookupResult{want, wantT} {
							switch {
							case r.panicked:
								panics++
							case r.failed:
								misses++
							default:
								hits++
							}
						}
					}
				})
			}
		}
	}

	// Make sure every kind of outcome was exercised
	require.NotZero(t, hits)
	require.NotZero(t, panics)
	require.NotZero(t, misses)
}
