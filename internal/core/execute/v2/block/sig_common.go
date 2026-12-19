// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute/v2/chain"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// SignatureContext is the context in which a message is executed.
type SignatureContext struct {
	*TransactionContext
	signature protocol.Signature
}

func (s *SignatureContext) Type() protocol.SignatureType { return s.signature.Type() }

// maybeSendAuthoritySignature checks if the authority is ready to send an
// authority signature. Sending an authority signature also clears the active
// signature set.
func (s *SignatureContext) maybeSendAuthoritySignature(batch *database.Batch, authSig *protocol.AuthoritySignature) error {
	// Check if the authority is ready to vote
	vote, err := s.authorityWillVote(batch, authSig.Authority, authSig.Delegator)
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}
	if vote == nil {
		return nil
	}

	authSig.Origin = vote.Source
	authSig.Vote = vote.Vote
	authSig.TxID = s.transaction.ID()
	authSig.Cause = s.message.ID()
	if s.GetActiveGlobals().ExecutorVersion.V2WallopsEnabled() {
		// The vote carries the families that produced it (AIP-058 section 6.1)
		authSig.Families = protocol.SignatureFamilySetUnion(vote.Families)
	}

	// Once the network turns on KourouPatch1, the vote records the state of
	// the signer that decided it, so the decision can be checked after the
	// active signature set is cleared
	if s.GetActiveGlobals().KourouPatchEnabled(network.KourouPatch1) {
		authSig.Decision, err = authorityDecision(batch, vote.Source, s.transaction.ID())
		if err != nil {
			return errors.UnknownError.Wrap(err)
		}
	}

	// Check if the block threshold has been met
	ok, err := s.blockThresholdIsMet(batch, s.transaction)
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}
	if !ok {
		// Record the pending authority signature
		err = s.recordOnHoldAuthSig(batch, authSig)
		return errors.UnknownError.Wrap(err)
	}

	// Reset the pending authority signature if there is one
	if h := s.transaction.Header.HoldUntil; h != nil && h.MinorBlock != 0 {
		err = batch.Account(s.Executor.Describe.Ledger()).
			Events().Minor().
			Votes(h.MinorBlock).
			Remove(authSig)
		if err != nil {
			return errors.UnknownError.WithFormat("reset held authority signature: %w", err)
		}
	}

	// Reset the signing state
	err = clearActiveSignatures(batch, authSig.Authority, s.transaction.ID())
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	// Produce the authority signature
	err = s.didProduce(
		batch,
		authSig.RoutingLocation(),
		&messaging.SignatureMessage{
			Signature: authSig,
			TxID:      s.transaction.ID(),
		},
	)
	return errors.UnknownError.Wrap(err)
}

func (s *SignatureContext) recordOnHoldAuthSig(batch *database.Batch, authSig *protocol.AuthoritySignature) error {
	record := batch.Account(s.Executor.Describe.Ledger()).
		Events().Minor().
		Votes(s.transaction.Header.HoldUntil.MinorBlock)

	other, err := record.Find(authSig)
	switch {
	case err == nil:
		// Found an existing signature. If the origin of the new signature is
		// lower priority (higher page number) than the previous signature,
		// discard it.
		if comparePriority(authSig, other) > 0 {
			return nil
		}

	case errors.Is(err, errors.NotFound):
		// No existing signature so write this one

	default:
		return errors.UnknownError.WithFormat("load previous on-hold auth sig: %w", err)
	}

	err = record.Add(authSig)
	if err != nil {
		return errors.UnknownError.WithFormat("store on-hold auth sig: %w", err)
	}
	return nil
}

// comparePriority compares the priority of the signers of two authority
// signatures. comparePriority returns zero if the authority signatures do not
// match expectations, such as the origin not being a key page.
func comparePriority(a, b *protocol.AuthoritySignature) int {
	if !a.Authority.Equal(b.Authority) {
		return 0
	}

	book, aPage, ok := protocol.ParseKeyPageUrl(a.Origin)
	if !ok || !a.Authority.Equal(book) {
		return 0
	}
	book, bPage, ok := protocol.ParseKeyPageUrl(b.Origin)
	if !ok || !b.Authority.Equal(book) {
		return 0
	}

	return int(aPage) - int(bPage)
}

func (m *MessageContext) releaseHeldAuthSigs(batch *database.Batch, blocks []uint64) error {
	record := batch.Account(m.Executor.Describe.Ledger()).
		Events().Minor()
	for _, block := range blocks {
		// Load the list
		sigs, err := record.Votes(block).Get()
		if err != nil {
			return errors.UnknownError.WithFormat("load on-hold auth sigs for block %d: %w", block, err)
		}

		// And erase it
		err = record.Votes(block).Put(nil)
		if err != nil {
			return errors.UnknownError.WithFormat("reset on-hold auth sigs for block %d: %w", block, err)
		}

		// For each
		for _, sig := range sigs {
			// Reset the signing state
			err = clearActiveSignatures(batch, sig.Authority, sig.TxID)
			if err != nil {
				return errors.UnknownError.Wrap(err)
			}

			// Produce the authority signature
			err = m.didProduce(
				batch,
				sig.RoutingLocation(),
				&messaging.SignatureMessage{
					Signature: sig,
					TxID:      sig.TxID,
				},
			)
			if err != nil {
				return errors.UnknownError.Wrap(err)
			}
		}
	}
	return nil
}

// getSigner gets the signature's signer, resolving a LTA to a LID.
func (s *SignatureContext) getSigner() *url.URL {
	signer := s.signature.GetSigner()
	if key, _ := protocol.ParseLiteIdentity(signer); key != nil {
		return signer
	} else if key, _, _ := protocol.ParseLiteTokenAddress(signer); key != nil {
		return signer.RootIdentity()
	} else {
		return signer
	}
}

// getAuthority gets the signature's signer's authority, resolving a LTA to a
// LID and a page to a book.
func (s *SignatureContext) getAuthority() *url.URL {
	signer := s.signature.GetSigner()
	if key, _ := protocol.ParseLiteIdentity(signer); key != nil {
		return signer
	} else if key, _, _ := protocol.ParseLiteTokenAddress(signer); key != nil {
		return signer.RootIdentity()
	} else {
		return signer.Identity()
	}
}

// authorityWillVote checks if the authority is ready to vote for the given
// delegation route. Once the network turns on KourouPatch1, a page's vote for a
// route is decided by the signatures made for that route only. Until then it
// is decided by the first route that has decided, in no fixed order.
func (s *SignatureContext) authorityWillVote(batch *database.Batch, authority *url.URL, delegators []*url.URL) (*chain.AuthVote, error) {
	// Delegate to the transaction executor?
	val, ok := getValidator[chain.AuthorityValidator](s.Executor, s.transaction.Body.Type())
	if ok {
		fallback, vote, err := val.AuthorityWillVote(s, batch, s.transaction, authority)
		if err != nil {
			return nil, errors.UnknownError.Wrap(err)
		}
		if !fallback {
			return vote, nil
		}
	}

	var route *[32]byte
	if s.GetActiveGlobals().KourouPatchEnabled(network.KourouPatch1) {
		h := (&database.SignatureSetEntry{Path: delegators}).PathHash()
		route = &h
	}
	vote, err := s.authorityWillVoteOn(batch, s.Block.Index, s.transaction, authority, route)
	return vote, errors.UnknownError.Wrap(err)
}

func addSignature(batch *database.Batch, ctx *SignatureContext, signer protocol.Signer, entry *database.SignatureSetEntry) error {
	signerUrl := ctx.getSigner()
	txn := batch.Account(signerUrl).Transaction(ctx.transaction.ID().Hash())

	// Add the signature chain
	err := txn.RecordHistory(ctx.message)
	if err != nil {
		return errors.UnknownError.WithFormat("record history: %w", err)
	}

	// Grab the version from an entry
	all, err := txn.Signatures().Get()
	if err != nil {
		return errors.UnknownError.WithFormat("load signature set version: %w", err)
	}

	wasEmpty := len(all) == 0
	var version uint64
	if !wasEmpty {
		version = all[0].Version
	}

	switch {
	case version == entry.Version:
		// Add to the active set if the signature's signer version is the same
		// (overwrite the previous entry if there is one)
		err = txn.Signatures().Add(entry)

	case version < entry.Version:
		// Replace the active set if the signature's signer version is more recent
		err = txn.Signatures().Put([]*database.SignatureSetEntry{entry})

	default: // version > entry.Version
		// This should be caught elsewhere
		return errors.InternalError.WithFormat("invalid signer version: want %v, got %v", version, entry.Version)
	}
	if err != nil {
		return errors.UnknownError.WithFormat("update active signature set: %w", err)
	}

	// Add the transaction to the authority's pending list if the signer is not
	// yet satisfied
	all, err = txn.Signatures().Get()
	if err != nil {
		return errors.UnknownError.WithFormat("load signature set version: %w", err)
	}
	if len(all) >= int(signer.GetSignatureThreshold()) {
		return nil
	}

	auth := ctx.getAuthority()
	err = batch.Account(auth).Pending().Add(ctx.transaction.ID())
	if err != nil {
		return errors.UnknownError.WithFormat("update the pending list: %w", err)
	}

	// Mark the signature set for expiration if this is the first signature
	if wasEmpty && ctx.GetActiveGlobals().ExecutorVersion.V2BaikonurEnabled() {
		ctx.State.MarkSignaturePending(ctx.transaction, auth)
	}

	return nil
}

func clearActiveSignatures(batch *database.Batch, authUrl *url.URL, txid *url.TxID) error {
	// Remove the transaction from the pending list
	err := batch.Account(authUrl).Pending().Remove(txid)
	if err != nil {
		return errors.UnknownError.WithFormat("update the pending list: %w", err)
	}

	// Load the authority
	var authority protocol.Authority
	err = batch.Account(authUrl).Main().GetAs(&authority)
	if err != nil {
		return errors.UnknownError.WithFormat("load the authority: %w", err)
	}

	// Clear the active signature set of every signer
	for _, signer := range authority.GetSigners() {
		err := batch.
			Account(signer).
			Transaction(txid.Hash()).
			Signatures().
			Put(nil)
		if err != nil {
			return errors.UnknownError.WithFormat("clear active signature set: %w", err)
		}
	}

	return nil
}

func (s *SignatureContext) signerCanSignTransaction(batch *database.Batch, txn *protocol.Transaction, signer protocol.Signer) error {
	if val, ok := getValidator[chain.SignerCanSignValidator](s.Executor, txn.Body.Type()); ok {
		fallback, err := val.SignerCanSign(s, batch, txn, signer)
		if !fallback || err != nil {
			return errors.UnknownError.Wrap(err)
		}
	}

	return s.TransactionContext.signerCanSignTransaction(txn, signer)
}

func (x *TransactionContext) signerCanSignTransaction(txn *protocol.Transaction, signer protocol.Signer) error {
	switch signer := signer.(type) {
	case *protocol.LiteIdentity:
		// A lite identity can only sign for itself, unless a delegate is set
		if !signer.Url.Equal(txn.Header.Principal.RootIdentity()) {
			return errors.Unauthorized.WithFormat("%v is not authorized to sign transactions for %v", signer.Url, txn.Header.Principal)
		}
		// Note: If a delegate is set on the principal, the lite identity is locked out.
		// This is checked via GetAccountAuthoritySet which returns the delegate as the authority.
		// The signature will be rejected at the authority level since the lite identity
		// won't match the delegate authority.
		return nil

	case *protocol.KeyPage:
		// Verify that the key page is allowed to sign the transaction
		bit, ok := txn.Body.Type().AllowedTransactionBit()
		if ok && signer.TransactionBlacklist.IsSet(bit) {
			return errors.Unauthorized.WithFormat("%s is not authorized to sign %v", signer.Url, txn.Body.Type())
		}
		return nil

	default:
		// This should never happen
		return errors.InternalError.WithFormat("unknown signer type %v", signer.Type())
	}
}

// authorityIsAccepted checks that an authority is authorized to sign for an account.
func (m *TransactionContext) authorityIsAccepted(batch *database.Batch, txn *protocol.Transaction, sig *protocol.AuthoritySignature) error {
	// Load the principal
	principal, err := batch.Account(txn.Header.Principal).Main().Get()
	if err != nil {
		return errors.UnknownError.WithFormat("load principal: %w", err)
	}

	// Get the principal's account auth
	auth, err := m.getAccountAuthoritySet(batch, principal)
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	// Page belongs to book => authorized
	_, foundAuthority := auth.GetAuthority(sig.Authority)
	if foundAuthority {
		return nil
	}

	// Authorization is disabled and the transaction type does not force authorization => authorized
	if auth.AllAuthoritiesAreDisabled() && !txn.Body.Type().RequireAuthorization() {
		return nil
	}

	// Authorization is enabled => unauthorized
	// Transaction type forces authorization => unauthorized
	return errors.Unauthorized.WithFormat("%v is not authorized to sign transactions for %v", sig.Origin, principal.GetUrl())
}

// signerIsAuthorized calls the transaction executor's SignerIsAuthorized if it
// is defined. Otherwise it calls the default signerIsAuthorized.
func (s *SignatureContext) signerIsAuthorized(batch *database.Batch, sig *protocol.AuthoritySignature) error {
	// Check additional authorities
	if s.GetActiveGlobals().ExecutorVersion.V2BaikonurEnabled() {
		for _, auth := range s.transaction.Header.Authorities {
			if auth.Equal(sig.Authority) {
				return nil
			}
		}
	}

	// The vote of the book with a signature policy that governs the principal
	// is accepted (AIP-058 section 7.3)
	if s.GetActiveGlobals().ExecutorVersion.V2WallopsEnabled() {
		ok, err := s.isPrincipalPolicyBook(batch, sig.Authority)
		if err != nil {
			return errors.UnknownError.Wrap(err)
		}
		if ok {
			return nil
		}
	}

	// Delegate to the transaction executor?
	val, ok := getValidator[chain.SignerValidator](s.Executor, s.transaction.Body.Type())
	if ok {
		fallback, err := val.AuthorityIsAccepted(s, batch, s.transaction, sig)
		if err != nil {
			return errors.UnknownError.Wrap(err)
		}
		if !fallback {
			return nil
		}
	}

	return s.authorityIsAccepted(batch, s.transaction, sig)
}

// isPrincipalPolicyBook returns true if the authority is the key book with a
// signature policy that governs the transaction's principal.
func (s *SignatureContext) isPrincipalPolicyBook(batch *database.Batch, authority *url.URL) (bool, error) {
	principal, err := batch.Account(s.transaction.Header.Principal).Main().Get()
	switch {
	case err == nil:
		// Ok
	case errors.Is(err, errors.NotFound):
		return false, nil
	default:
		return false, errors.UnknownError.WithFormat("load principal: %w", err)
	}

	book, err := chain.LoadPolicyBookOf(batch, principal)
	if err != nil {
		return false, errors.UnknownError.Wrap(err)
	}
	return book != nil && book.Url.Equal(authority), nil
}

func loadSigner(batch *database.Batch, signerUrl *url.URL) (protocol.Signer, error) {
	// Load signer
	account, err := batch.Account(signerUrl).Main().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load signer: %w", err)
	}

	signer, ok := account.(protocol.Signer)
	if !ok {
		return nil, errors.BadRequest.WithFormat("invalid signer: %v cannot sign transactions", account.Type())
	}

	return signer, nil
}

// authorityDecision returns the state of the signer that decided a vote: its
// version, key count and thresholds, and the hashes of its active signatures.
func authorityDecision(batch *database.Batch, signerUrl *url.URL, txid *url.TxID) (*protocol.AuthorityDecision, error) {
	var signer protocol.Signer
	err := batch.Account(signerUrl).Main().GetAs(&signer)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load signer %v: %w", signerUrl, err)
	}

	d := new(protocol.AuthorityDecision)
	d.SignerVersion = signer.GetVersion()
	d.KeyCount = 1
	d.AcceptThreshold = signer.GetSignatureThreshold()
	if page, ok := signer.(*protocol.KeyPage); ok {
		d.KeyCount = uint64(len(page.Keys))
		d.RejectThreshold = page.RejectThreshold
		d.ResponseThreshold = page.ResponseThreshold
	}

	entries, err := batch.Account(signerUrl).Transaction(txid.Hash()).Signatures().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load %v signatures: %w", signerUrl, err)
	}
	for _, entry := range entries {
		d.Signatures = append(d.Signatures, entry.Hash)
	}
	return d, nil
}
