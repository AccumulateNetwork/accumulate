// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"log/slog"

	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute/internal"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute/v2/chain"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// MessageContext is the context in which a message is processed.
type MessageContext struct {
	// bundle is the message bundle being processed.
	*bundle

	// parent is the parent message context, or nil.
	parent *MessageContext

	// message is the Message being processed.
	message messaging.Message

	// additional is additional messages that should be processed after this one.
	additional []messaging.Message

	// produced is other messages produced while processing the message.
	produced []*ProducedMessage
}

func (m *MessageContext) Type() messaging.MessageType { return m.message.Type() }

func (m *MessageContext) GetActiveGlobals() *core.GlobalValues {
	return &m.Executor.globals.Active
}

func (*MessageContext) TransactionIsInitiated(batch *database.Batch, transaction *protocol.Transaction) (bool, *messaging.CreditPayment, error) {
	return transactionIsInitiated(batch, transaction.ID())
}

// childWith constructs a child message context for the given message.
func (m *MessageContext) childWith(msg messaging.Message) *MessageContext {
	n := new(MessageContext)
	n.bundle = m.bundle
	n.message = msg
	n.parent = m
	return n
}

// sigWith constructs a signature context from this message context for the
// given signature and transaction.
func (m *TransactionContext) sigWith(sig protocol.Signature) *SignatureContext {
	s := new(SignatureContext)
	s.TransactionContext = m
	s.signature = sig
	return s
}

// txnWith constructs a transaction context from this message context for the
// given transaction.
func (m *MessageContext) txnWith(txn *protocol.Transaction) *TransactionContext {
	t := new(TransactionContext)
	t.MessageContext = m
	t.transaction = txn
	return t
}

// syntheticSource returns the partition that sent the message: the source of
// the nearest enclosing sequenced message, whose signature and proof the
// synthetic message executor verified, or this partition for a message it
// produced for itself. It returns false if there is neither.
func (m *MessageContext) syntheticSource() (*url.URL, bool) {
	for p := m.parent; p != nil; p = p.parent {
		switch msg := p.message.(type) {
		case *messaging.SequencedMessage:
			return msg.Source, msg.Source != nil
		case *internal.PseudoSynthetic:
			return m.Executor.Describe.PartitionUrl().URL, true
		}
	}
	return nil, false
}

// requireFromDirectory refuses a message the directory alone may send, such as
// a network update, unless the directory sent it. Until the network turns on
// KourouPatch1 the sender is not checked.
func (m *MessageContext) requireFromDirectory() error {
	if !m.GetActiveGlobals().KourouPatchEnabled(network.KourouPatch1) {
		return nil
	}
	source, ok := m.syntheticSource()
	if !ok {
		return errors.BadRequest.WithFormat("%v has no authenticated source", m.message.Type())
	}
	if !protocol.IsDnUrl(source) {
		return errors.Unauthorized.WithFormat("%v must come from the directory, not %v", m.message.Type(), source)
	}
	return nil
}

// isWithin returns true if the given message type appears somewhere in the
// message chain.
func (m *MessageContext) isWithin(typ ...messaging.MessageType) bool {
	newSynth := m.GetActiveGlobals().ExecutorVersion.V2BaikonurEnabled()
	for {
		if m.parent == nil {
			return false
		}
		m = m.parent
		for _, typ := range typ {
			switch {
			case typ != messaging.MessageTypeSynthetic && m.message.Type() == typ:
				// Check for the given message type
				return true

			case !newSynth && m.message.Type() == messaging.MessageTypeBadSynthetic:
				// Check for the old synthetic message type
				return true

			case newSynth && m.message.Type() == messaging.MessageTypeBadSynthetic,
				newSynth && m.message.Type() == messaging.MessageTypeSynthetic:
				// Check for either synthetic message type
				return true
			}
		}

		// Break the chain when processing a signature. The signature itself
		// might be synthetic, but that does not make the transaction synthetic.
		//
		// An authority signature necessarily must be executed from within a
		// synthetic context - however the transaction is necessarily a user
		// transaction, and user transactions cannot be executed within a
		// synthetic context. Thus we break the chain so we can execute inline
		// without the transaction executor complaining about a user transaction
		// within a synthetic context.
		switch m.message.Type() {
		case messaging.MessageTypeSignature,
			messaging.MessageTypeCreditPayment:
			return false
		}
	}
}

// shouldExecuteTransaction checks if this context is one that is safe to
// execute a transaction within.
//
// This is some seriously questionable logic but I can't think of anything
// better right now.
func (m *MessageContext) shouldExecuteTransaction() bool {
	for {
		// Do not execute a transaction from within a bare transaction message
		if m.parent == nil {
			return false
		}

		// Do not execute a transaction from within a bare sequenced message
		if m.parent.Type() != messaging.MessageTypeSequenced {
			return true
		}
		m = m.parent
	}
}

// queueAdditional queues an additional message for processing after the current
// bundle.
func (m *MessageContext) queueAdditional(msg messaging.Message) {
	m.additional = append(m.additional, msg)
}

// didProduce queues a produced synthetic message for dispatch.
func (m *MessageContext) didProduce(batch *database.Batch, dest *url.URL, msg messaging.Message) error {
	p := &ProducedMessage{
		Producer:    m.message.ID(),
		Destination: dest,
		Message:     msg,
	}

	// Add an index to synthetic transactions to differentiate otherwise
	// identical messages
	m.syntheticCount++
	switch msg := msg.(type) {
	case *messaging.TransactionMessage:
		if !m.GetActiveGlobals().ExecutorVersion.V2BaikonurEnabled() {
			break
		}

		// SyntheticForwardTransaction is the only synthetic transaction type
		// that does not satisfy this interface, but they are not used in v2
		txn, ok := msg.Transaction.Body.(protocol.SyntheticTransaction)
		if !ok {
			slog.ErrorContext(m.Context, "Synthetic transaction is not synthetic", "id", msg.ID())
			break
		}

		txn.SetIndex(m.syntheticCount)
		p.Message = msg.Copy() // Clear memoized hashes
	}

	if dest == nil {
		panic("nil destination for produced message")
	}
	m.produced = append(m.produced, p)

	err := batch.Message(m.message.Hash()).Produced().Add(msg.ID())
	if err != nil {
		return errors.UnknownError.WithFormat("store message cause: %w", err)
	}

	// Backwards compatibility
	err = batch.Transaction2(m.message.Hash()).Produced().Add(msg.ID())
	if err != nil {
		return errors.UnknownError.WithFormat("store message cause: %w", err)
	}

	return nil
}

// callMessageExecutor creates a child context for the given message and calls
// the corresponding message executor.
func (m *MessageContext) callMessageExecutor(batch *database.Batch, msg messaging.Message) (*protocol.TransactionStatus, error) {
	c := m.childWith(msg)
	st, err := m.bundle.callMessageExecutor(batch, c)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	m.additional = append(m.additional, c.additional...)
	m.produced = append(m.produced, c.produced...)
	return st, nil
}

// callMessageValidator creates a child context for the given message and calls
// the corresponding message executor.
func (m *MessageContext) callMessageValidator(batch *database.Batch, msg messaging.Message) (*protocol.TransactionStatus, error) {
	c := m.childWith(msg)
	st, err := m.bundle.callMessageValidator(batch, c)
	return st, errors.UnknownError.Wrap(err)
}

// bundleTxnIndex indexes the messages of a bundle that carry a transaction.
type bundleTxnIndex struct {
	// baikonur is whether block anchors were unwrapped when the index was
	// built.
	baikonur bool

	// candidates maps a transaction hash to the positions, in bundle order,
	// of the messages that carry a transaction with that hash, remote or not.
	candidates map[[32]byte][]int

	// stop is the position of the first message whose check panicked, or the
	// number of messages. Messages at or after stop are not indexed.
	stop int
}

// bundleTxnView is the message the bundle transaction lookup examines.
func bundleTxnView(msg messaging.Message, baikonur bool) messaging.Message {
	// Look inside block anchors
	if blk, ok := msg.(*messaging.BlockAnchor); ok && baikonur {
		return blk.Anchor
	}
	return msg
}

// bundleTxnMatch is the per-message check of the bundle transaction lookup.
func bundleTxnMatch(msg messaging.Message, hash [32]byte, baikonur bool) (*protocol.Transaction, bool) {
	txn, ok := messaging.UnwrapAs[messaging.MessageWithTransaction](bundleTxnView(msg, baikonur))
	if ok &&
		txn.GetTransaction().Body.Type() != protocol.TransactionTypeRemote &&
		txn.Hash() == hash {
		return txn.GetTransaction(), true
	}
	return nil, false
}

// buildTxnIndex records, for each message that carries a transaction, the
// hash of that transaction. Remote placeholders are included because a
// placeholder may be resolved in place, which keeps its hash and drops the
// remote body; the lookup applies the remote check when it runs. A lookup
// checks its candidates in order with the same per-message check as the
// ordered scan, and falls back to the ordered scan if stop was reached early,
// so a message whose check panics is reached only when the scan would have
// reached it.
func (b *bundle) buildTxnIndex(baikonur bool) *bundleTxnIndex {
	x := &bundleTxnIndex{baikonur: baikonur, candidates: map[[32]byte][]int{}, stop: len(b.messages)}
	for i, msg := range b.messages {
		h, ok, panicked := bundleTxnHash(bundleTxnView(msg, baikonur))
		if panicked {
			x.stop = i
			break
		}
		if ok {
			x.candidates[h] = append(x.candidates[h], i)
		}
	}
	return x
}

func bundleTxnHash(msg messaging.Message) (h [32]byte, ok, panicked bool) {
	defer func() {
		if recover() != nil {
			h, ok, panicked = [32]byte{}, false, true
		}
	}()
	txn, ok := messaging.UnwrapAs[messaging.MessageWithTransaction](msg)
	if !ok {
		return h, false, false
	}
	_ = txn.GetTransaction().Body.Type()
	return txn.Hash(), true, false
}

// getTransaction loads a transaction from the database or from the message bundle.
func (b *bundle) getTransaction(batch *database.Batch, hash [32]byte) (*protocol.Transaction, error) {
	// Look in the bundle. The index gives the same answer as scanning
	// b.messages in order; see buildTxnIndex.
	baikonur := b.Executor.globals.Active.ExecutorVersion.V2BaikonurEnabled()
	if b.txnIndex == nil || b.txnIndex.baikonur != baikonur {
		b.txnIndex = b.buildTxnIndex(baikonur)
	}
	for _, i := range b.txnIndex.candidates[hash] {
		if txn, ok := bundleTxnMatch(b.messages[i], hash, baikonur); ok {
			return txn, nil
		}
	}
	if b.txnIndex.stop < len(b.messages) {
		// The index stops at a message whose check could not be completed.
		// Scan as before so that message is evaluated exactly as it was.
		for _, msg := range b.messages {
			if txn, ok := bundleTxnMatch(msg, hash, baikonur); ok {
				return txn, nil
			}
		}
	}

	// Look in the database
	var txn messaging.MessageWithTransaction
	err := batch.Message(hash).Main().GetAs(&txn)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	return txn.GetTransaction(), nil
}

// bundleSigIndex indexes the messages of a bundle that carry a signature.
type bundleSigIndex struct {
	// first maps a signature message hash to the position of the first
	// message in the bundle with that hash.
	first map[[32]byte]int

	// stop is the position of the first message whose hash panicked, or the
	// number of messages. Messages at or after stop are not indexed.
	stop int
}

// bundleSigMatch is the per-message check of the bundle signature lookup.
func bundleSigMatch(msg messaging.Message, hash [32]byte) (messaging.MessageWithSignature, bool) {
	sig, ok := messaging.UnwrapAs[messaging.MessageWithSignature](msg)
	if ok && sig.Hash() == hash {
		return sig, true
	}
	return nil, false
}

// buildSigIndex hashes each message with a signature once. A lookup that
// finds its hash before stop returns the message the ordered scan would have
// returned. A lookup that does not falls back to the ordered scan if stop was
// reached early, so a message whose hash panics is reached only when the scan
// would have reached it.
func (b *bundle) buildSigIndex() *bundleSigIndex {
	x := &bundleSigIndex{first: map[[32]byte]int{}, stop: len(b.messages)}
	for i, msg := range b.messages {
		h, ok, panicked := bundleSigHash(msg)
		if panicked {
			x.stop = i
			break
		}
		if !ok {
			continue
		}
		if _, dup := x.first[h]; !dup {
			x.first[h] = i
		}
	}
	return x
}

func bundleSigHash(msg messaging.Message) (h [32]byte, ok, panicked bool) {
	defer func() {
		if recover() != nil {
			h, ok, panicked = [32]byte{}, false, true
		}
	}()
	sig, ok := messaging.UnwrapAs[messaging.MessageWithSignature](msg)
	if !ok {
		return h, false, false
	}
	return sig.Hash(), true, false
}

// GetSignatureAs loads a Signature from the database or from the message bundle.
func (b *bundle) GetSignatureAs(batch *database.Batch, hash [32]byte) (protocol.Signature, error) {
	// Look in the bundle. The index gives the same answer as scanning
	// b.messages in order for the first message with a signature whose hash
	// matches; see buildSigIndex.
	if b.sigIndex == nil {
		b.sigIndex = b.buildSigIndex()
	}
	scan := b.sigIndex.stop < len(b.messages)
	if i, ok := b.sigIndex.first[hash]; ok {
		// Lookups name signature message hashes, which cover only the
		// signature, and nothing changes a bundle signature. A block anchor
		// hashes its whole body, which can change when its transaction is
		// resolved in place, so check the hit again and scan on a mismatch.
		sig, _ := messaging.UnwrapAs[messaging.MessageWithSignature](b.messages[i])
		if sig.Hash() == hash {
			return sig.GetSignature(), nil
		}
		scan = true
	}
	if scan {
		// The index stops at a message whose hash could not be computed, or
		// a hit no longer matches. Scan as before so every message is
		// evaluated exactly as it was.
		for _, msg := range b.messages {
			if sig, ok := bundleSigMatch(msg, hash); ok {
				return sig.GetSignature(), nil
			}
		}
	}

	// Look in the database
	var txn messaging.MessageWithSignature
	err := batch.Message(hash).Main().GetAs(&txn)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	return txn.GetSignature(), nil
}

func (ctx *MessageContext) recordPending(batch *database.Batch) (*protocol.TransactionStatus, error) {
	msg := ctx.message
	h := msg.Hash()

	// Once KourouPatch1 is on, a message already delivered stays delivered: it
	// is not recorded as pending again
	if ctx.GetActiveGlobals().KourouPatchEnabled(network.KourouPatch1) {
		status, err := batch.Transaction(h[:]).Status().Get()
		if err != nil {
			return nil, errors.UnknownError.WithFormat("load status: %w", err)
		}
		if status.Delivered() {
			return status, nil
		}
	}

	// Store the message
	err := batch.Message(h).Main().Put(msg)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("store message: %w", err)
	}

	// Add it to the principal's pending list
	if ctx.GetActiveGlobals().ExecutorVersion.V2BaikonurEnabled() {
		err = batch.Account(msg.ID().Account()).Pending().Add(msg.ID())
		if err != nil {
			return nil, errors.UnknownError.WithFormat("update pending list: %w", err)
		}
	}

	// Update the status
	status, err := batch.Transaction(h[:]).Status().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load status: %w", err)
	}
	status.TxID = msg.ID()
	status.Code = errors.Pending
	if status.Received == 0 {
		status.Received = ctx.Block.Index
	}
	err = batch.Transaction(h[:]).Status().Put(status)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("store status: %w", err)
	}

	// Add a transaction state
	_, ok := ctx.state.Get(msg.Hash())
	if !ok {
		ctx.state.Set(msg.Hash(), new(chain.ProcessTransactionState))
	}

	return status, nil
}

func commitOrDiscard(batch *database.Batch, err *error) {
	if *err != nil {
		batch.Discard()
		return
	}

	e := batch.Commit()
	*err = errors.UnknownError.Skip(1).Wrap(e)
}

func (m *MessageContext) checkStatus(batch *database.Batch) (*protocol.TransactionStatus, error) {
	// If the message has already been processed, return its recorded status
	status, err := batch.Transaction2(m.message.Hash()).Status().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load status: %w", err)
	}
	if status.Delivered() {
		return status, nil
	}

	if status.TxID == nil {
		status.TxID = m.message.ID()
	}

	if status.Received == 0 {
		status.Received = m.Block.Index
	}

	return status, nil
}

func (m *MessageContext) recordMessageAndStatus(batch *database.Batch, status *protocol.TransactionStatus, okStatus errors.Status, err error) error {
	switch {
	case err == nil:
		status.Code = okStatus

	case errors.Code(err).IsClientError():
		status.Set(err)

	default:
		return errors.UnknownError.Wrap(err)
	}

	// Record the message
	err = batch.Message(m.message.Hash()).Main().Put(m.message)
	if err != nil {
		return errors.UnknownError.WithFormat("store message: %w", err)
	}

	// If this message was caused by another message, record that
	if msg, ok := m.message.(messaging.MessageWithCauses); ok {
		for _, cause := range msg.GetCauses() {
			if cause == nil {
				continue
			}
			err = batch.Message(msg.Hash()).Cause().Add(cause)
			if err != nil {
				return errors.UnknownError.WithFormat("add cause: %w", err)
			}
		}
	}

	// If this message produced other messages, record that
	if msg, ok := m.message.(messaging.MessageWithProduced); ok {
		for _, produced := range msg.GetProduced() {
			err = batch.Message(msg.Hash()).Produced().Add(produced)
			if err != nil {
				return errors.UnknownError.WithFormat("add produced: %w", err)
			}

			err = batch.Message(produced.Hash()).Cause().Add(msg.ID())
			if err != nil {
				return errors.UnknownError.WithFormat("add cause: %w", err)
			}
		}
	}

	// Record the status
	err = batch.Transaction2(m.message.Hash()).Status().Put(status)
	if err != nil {
		return errors.UnknownError.WithFormat("store status: %w", err)
	}

	return nil
}

func transactionIsInitiated(batch *database.Batch, id *url.TxID) (bool, *messaging.CreditPayment, error) {
	payments, err := batch.Account(id.Account()).
		Transaction(id.Hash()).
		Payments().
		Get()
	if err != nil {
		return false, nil, errors.UnknownError.WithFormat("load payments: %w", err)
	}

	for _, hash := range payments {
		var msg *messaging.CreditPayment
		err = batch.Message(hash).Main().GetAs(&msg)
		if err != nil {
			return false, nil, errors.UnknownError.WithFormat("load payment: %w", err)
		}
		if msg.Initiator {
			return true, msg, nil
		}
	}
	return false, nil, nil
}
