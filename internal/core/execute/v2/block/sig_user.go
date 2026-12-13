// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"log/slog"
	"math"
	"math/big"
	"strings"

	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute/v2/chain"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

func init() {
	// Delegated signatures
	registerSimpleExec[UserSignature](&signatureExecutors,
		protocol.SignatureTypeDelegated,
	)

	// Regular signatures
	registerSimpleExec[UserSignature](&signatureExecutors,
		protocol.SignatureTypeLegacyED25519,
		protocol.SignatureTypeED25519,
		protocol.SignatureTypeRCD1,
		protocol.SignatureTypeBTC,
		protocol.SignatureTypeBTCLegacy,
		protocol.SignatureTypeETH,
	)

	// Vandenberg: RSA, ECDSA, and EIP-712 signatures
	registerConditionalExec[UserSignature](&signatureExecutors,
		func(ctx *SignatureContext) bool { return ctx.GetActiveGlobals().ExecutorVersion.V2VandenbergEnabled() },
		protocol.SignatureTypeRsaSha256,
		protocol.SignatureTypeEcdsaSha256,
		protocol.SignatureTypeTypedData,
	)

	// Starbase: ML-DSA-87 signatures
	registerConditionalExec[UserSignature](&signatureExecutors,
		func(ctx *SignatureContext) bool { return ctx.GetActiveGlobals().ExecutorVersion.V2StarbaseEnabled() },
		protocol.SignatureTypeMLDSA87,
	)

	// Wallops: SLH-DSA-SHAKE-256s signatures
	registerConditionalExec[UserSignature](&signatureExecutors,
		func(ctx *SignatureContext) bool { return ctx.GetActiveGlobals().ExecutorVersion.V2WallopsEnabled() },
		protocol.SignatureTypeSLHDSAShake256s,
	)
}

// UserSignature processes user signatures.
type UserSignature struct{}

// userSigContext collects all the bits of data needed to validate and execute a
// signature.
type userSigContext struct {
	*SignatureContext

	// keySig is the innermost signature, which must be a key signature. If the
	// submitted signature is a delegated signature, keySig is the key signature
	// within. If the submitted signature is not delegated, keySig _is_ the
	// submitted signature.
	keySig protocol.KeySignature

	// signer is the signer of the key signature.
	signer protocol.Signer

	// delegators is the delegation chain/path.
	delegators []*url.URL

	// keyEntry is the entry of the signer used to create the key signature.
	keyEntry protocol.KeyEntry

	// keyIndex is the index of the key entry.
	keyIndex int

	// isInitiator is true if the submitted signature is the transaction
	// initiator.
	isInitiator bool

	// fee is the full fee that will be charged when the signature is executed.
	fee protocol.Fee
}

// Validate validates a signature.
func (x UserSignature) Validate(batch *database.Batch, ctx *SignatureContext) (*protocol.TransactionStatus, error) {
	err := x.check(batch, &userSigContext{SignatureContext: ctx})
	return nil, errors.UnknownError.Wrap(err)
}

// check validates the signature and collects all the pieces needed for
// execution.
func (x UserSignature) check(batch *database.Batch, ctx *userSigContext) error {
	sig, ok := ctx.signature.(protocol.UserSignature)
	if !ok {
		return errors.BadRequest.WithFormat("invalid user signature: expected delegated or key, got %v", ctx.signature.Type())
	}

	// From v2-canaveral the signer and its delegators are named canonically
	// (executor spec, "Account URLs")
	if ctx.GetActiveGlobals().ExecutorVersion.V2CanaveralEnabled() {
		if err := protocol.CheckAccountUrls(sig); err != nil {
			return errors.UnknownError.Wrap(err)
		}
	}

	// Unwrap delegated signatures
	err := x.unwrapDelegated(ctx)
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	// An MLDSA87 key signature, directly or within a delegated signature, is
	// not supported before Starbase
	if ctx.keySig.Type() == protocol.SignatureTypeMLDSA87 &&
		!ctx.GetActiveGlobals().ExecutorVersion.V2StarbaseEnabled() {
		return errors.BadRequest.WithFormat("unsupported signature type %v", ctx.keySig.Type())
	}

	// An SLHDSAShake256s key signature, directly or within a delegated
	// signature, is not supported before Wallops
	if ctx.keySig.Type() == protocol.SignatureTypeSLHDSAShake256s &&
		!ctx.GetActiveGlobals().ExecutorVersion.V2WallopsEnabled() {
		return errors.BadRequest.WithFormat("unsupported signature type %v", ctx.keySig.Type())
	}

	// From Starbase, check the structure of the signature (delegation, exact
	// key and signature lengths, and size) for every signer, before
	// verification and before any fee is computed
	if ctx.GetActiveGlobals().ExecutorVersion.V2StarbaseEnabled() {
		err = protocol.CheckUserSignatureStructure(ctx.signature)
		if err != nil {
			return errors.UnknownError.Wrap(err)
		}
	}

	// Check routing
	partition, err := ctx.Executor.Router.RouteAccount(ctx.signature.GetSigner())
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}
	if !strings.EqualFold(partition, ctx.Executor.Describe.PartitionId) {
		return errors.BadRequest.WithFormat("signature submitted to %v instead of %v", ctx.Executor.Describe.PartitionId, partition)
	}

	verifySignature := protocol.VerifyUserSignature
	if !ctx.Executor.globals().Active.ExecutorVersion.V2BaikonurEnabled() {
		//if ethereum RSV based verification is not enabled, then revert to old methods
		verifySignature = protocol.VerifyUserSignatureV1
	}

	// Verify the signature signs the transaction
	if !verifySignature(sig, ctx.transaction) {
		return errors.Unauthenticated.WithFormat("invalid signature")
	}

	// Check the chain ID, if this is an EIP-712 signature
	err = x.checkChainID(ctx)
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	// Check if the signature initiates the transaction
	err = x.checkInit(ctx)
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	// Load the signer and verify the signature against it
	err = x.verifySigner(batch, ctx)
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	// Check the signature family against the policy of the signer's book
	if ctx.GetActiveGlobals().ExecutorVersion.V2WallopsEnabled() {
		err = x.checkSignaturePolicy(batch, ctx)
		if err != nil {
			return errors.UnknownError.Wrap(err)
		}
	}

	// Verify the signer can pay
	err = x.verifyCanPay(batch, ctx)
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	// A lite identity may not require additional authorities
	if ctx.GetActiveGlobals().ExecutorVersion.V2VandenbergEnabled() &&
		ctx.signer.Type() == protocol.AccountTypeLiteIdentity &&
		len(ctx.transaction.Header.Authorities) > 0 &&
		ctx.isInitiator {
		return errors.BadRequest.WithFormat("a transaction initiated by a lite identity cannot require additional authorities")
	}

	return nil
}

// unwrapDelegated unwraps a delegated signature, returning the key signature
// within and the list of delegators. unwrapDelegated returns an error if the
// innermost signature is not a key signature, or if the delegation depth
// exceeds the limit.
func (UserSignature) unwrapDelegated(ctx *userSigContext) error {
	// Collect delegators and the inner signature
	for sig := ctx.signature; ctx.keySig == nil; {
		switch s := sig.(type) {
		case *protocol.DelegatedSignature:
			ctx.delegators = append(ctx.delegators, s.Delegator)
			sig = s.Signature
		case protocol.KeySignature:
			ctx.keySig = s
		default:
			return errors.BadRequest.WithFormat("invalid user signature: expected delegated or key, got %v", s.Type())
		}

		// Limit delegation depth
		if len(ctx.delegators) > protocol.DelegationDepthLimit {
			return errors.BadRequest.WithFormat("delegated signature exceeded the depth limit (%d)", protocol.DelegationDepthLimit)
		}
	}

	// Reverse the list since the structure nesting is effectively inverted
	for i, n := 0, len(ctx.delegators); i < n/2; i++ {
		j := n - 1 - i
		ctx.delegators[i], ctx.delegators[j] = ctx.delegators[j], ctx.delegators[i]
	}

	return nil
}

func (UserSignature) checkChainID(ctx *userSigContext) error {
	sig, ok := ctx.keySig.(*protocol.TypedDataSignature)
	if !ok {
		return nil
	}
	if ctx.GetActiveGlobals().ChainID().Cmp(sig.ChainID) != 0 {
		return errors.BadRequest.WithFormat("invalid chain ID: want %d, got %d", ctx.GetActiveGlobals().ChainID(), sig.ChainID)
	}
	return nil
}

func (UserSignature) checkInit(ctx *userSigContext) error {
	var initMerkle bool
	ctx.isInitiator, initMerkle = protocol.SignatureDidInitiate(ctx.signature, ctx.transaction.Header.Initiator[:], nil)

	switch {
	case ctx.isInitiator && ctx.keySig.GetTimestamp() == 0:
		// The initiator must have a timestamp
		return errors.BadTimestamp.WithFormat("initial signature does not have a timestamp")

	case ctx.keySig.GetVote() == protocol.VoteTypeSuggest && ctx.GetActiveGlobals().ExecutorVersion.V2VandenbergEnabled():
		// A suggestion must be the initiator and must use a plain initiator
		// hash
		if !ctx.isInitiator {
			return errors.BadRequest.With("suggestions cannot be secondary signatures")
		}
		if initMerkle {
			return errors.BadRequest.With("suggestions cannot use Merkle initiator hashes")
		}

	case ctx.isInitiator && ctx.keySig.GetVote() != protocol.VoteTypeAccept:
		// The initiator must accept the transaction. The Merkle style of
		// initiator hash does not incorporate the vote type so accepting
		// non-accept votes is potentially problematic. Also, is there any
		// reason to initiate and reject or abstain?
		return errors.BadRequest.WithFormat("initial signature cannot be a %v vote", ctx.keySig.GetVote())
	}

	return nil
}

// verifySigner loads the key signature's signer and checks it against the
// signature and the transaction.
func (UserSignature) verifySigner(batch *database.Batch, ctx *userSigContext) error {
	// If the user specifies a lite token address, convert it to a lite
	// identity
	signerUrl := ctx.signature.GetSigner()
	if key, _, _ := protocol.ParseLiteTokenAddress(signerUrl); key != nil {
		signerUrl = signerUrl.RootIdentity()
	}

	var err error
	ctx.signer, err = loadSigner(batch, signerUrl)
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	// Verify the signer is allowed to sign
	err = ctx.signerCanSignTransaction(batch, ctx.transaction, ctx.signer)
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	// Check the signer version
	if ctx.transaction.Body.Type().IsUser() && ctx.keySig.GetSignerVersion() != ctx.signer.GetVersion() {
		return errors.BadSignerVersion.WithFormat("invalid version: have %d, got %d", ctx.signer.GetVersion(), ctx.keySig.GetSignerVersion())
	}

	// Find the key entry
	var ok bool
	ctx.keyIndex, ctx.keyEntry, ok = ctx.signer.EntryByKeyHash(ctx.keySig.GetPublicKeyHash())
	if !ok {
		return errors.Unauthorized.With("key does not belong to signer")
	}

	// Check the timestamp for replay protection. The rule is a bounded
	// reordering window (protocol.KeyEntry.CanUseTimestamp), not strict
	// monotonicity: DAG-BFT commits batches in DAG order, so a signer's
	// transactions reach the executor shuffled, and the strict rule silently
	// discarded all but an increasing subsequence — 4 of the treasury's
	// 100-transaction burst in run 20260822T062523Z (#4132). A duplicate
	// timestamp, or one below the window floor, is still rejected — that is
	// the replay this protection exists to stop.
	// See docs/timestamp-requirements.md for operator guidance on NTP requirements
	if err := ctx.keyEntry.CanUseTimestamp(ctx.keySig.GetTimestamp()); err != nil {
		// Say so loudly. This rejection is invisible everywhere else: it
		// does not reach the statuses block.Process returns, so the block
		// reports a clean execution and the transaction simply never appears
		// on any chain (#4132).
		slog.Info("Signature rejected: timestamp replay check failed",
			"signer", ctx.signer.GetUrl(),
			"lastUsedOn", ctx.keyEntry.GetLastUsedOn(),
			"got", ctx.keySig.GetTimestamp(),
			"txid", ctx.transaction.ID(),
			"error", err)
		return errors.UnknownError.Wrap(err)
	}

	return nil
}

// checkSignaturePolicy rejects a key signature for a page whose book has a
// signature policy if the signature type has no family or if the book does not
// accept its family (AIP-058 section 4).
func (UserSignature) checkSignaturePolicy(batch *database.Batch, ctx *userSigContext) error {
	book, err := chain.LoadSignerBook(batch, ctx.signer)
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}
	if book == nil || !book.HasSignaturePolicy() {
		return nil
	}

	family, ok := chain.KeySignatureFamily(ctx.keySig)
	if !ok {
		return errors.Unauthorized.WithFormat("%v cannot sign with %v: the signature type has no family and %v has a signature policy",
			ctx.signer.GetUrl(), ctx.keySig.Type(), book.Url)
	}
	if len(book.AcceptedFamilies) > 0 && !protocol.SignatureFamilySetContains(book.AcceptedFamilies, family) {
		return errors.Unauthorized.WithFormat("%v cannot sign with family %v: %v does not accept it",
			ctx.signer.GetUrl(), family, book.Url)
	}
	return nil
}

// verifyCanPay verifies the signer can be charged for recording the signature,
// and verifies the signature and transaction do not exceed certain limits.
func (x UserSignature) verifyCanPay(batch *database.Batch, ctx *userSigContext) error {
	// Operators don't have to pay when signing directly with the operators page
	if protocol.DnUrl().LocalTo(ctx.signer.GetUrl()) {
		return nil
	}

	// Check for errors, such as payload is too big
	var err error
	ctx.fee, err = x.computeSignerFee(ctx)
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	// In the case of a locally signed, non-delegated, non-remote add or burn
	// credits transaction, verify the account has a sufficient balance
	isLocal := ctx.signer.GetUrl().LocalTo(ctx.transaction.Header.Principal)
	isDirect := ctx.signature.Type() != protocol.SignatureTypeDelegated

	// A post-quantum signature is large, so the signer must hold its full fee,
	// on every path. This check runs at validation and again at execution
	// (within the Starbase gate); at execution a failing check fails the
	// signature message without a charge.
	pq := x.isPostQuantumFee(ctx)

	if isLocal && isDirect {
		switch body := ctx.transaction.Body.(type) {
		case *protocol.AddCredits:
			// A post-quantum signer must already hold the full fee, even
			// though the Kourou waiver below means the fee is not charged on
			// this transaction. A page with only post-quantum keys, or a
			// post-quantum lite identity, can only be funded by another
			// party's AddCredits.
			if pq {
				err := x.verifySignerHolds(ctx, ctx.fee.AsUInt64())
				if err != nil {
					return err
				}
			}
			return x.verifyTokenBalance(batch, ctx, &body.Amount)

		case *protocol.BurnCredits:
			// A post-quantum signer must hold the full fee, and the burn
			// amount as well when it burns its own credits
			if pq {
				want := ctx.fee.AsUInt64()
				if x.burnsFromSigner(ctx) {
					if body.Amount > math.MaxUint64-want {
						return errors.InsufficientCredits.WithFormat("insufficient credits: the burn amount plus the signature fee overflows")
					}
					want += body.Amount
				}
				err := x.verifySignerHolds(ctx, want)
				if err != nil {
					return err
				}
			}
			return x.verifyCreditBalance(batch, ctx, body.Amount)
		}
	}

	// In all other cases, verify the signer has at least 0.01 credits
	minFee := protocol.FeeSignature.GetEnumValue()

	// For a post-quantum signature, validation checks the full signature fee
	if pq && ctx.fee.AsUInt64() > minFee {
		minFee = ctx.fee.AsUInt64()
	}
	return x.verifySignerHolds(ctx, minFee)
}

// isPostQuantumFee reports whether validation checks the full fee of the key
// signature: ML-DSA-87 from V2 Starbase, SLH-DSA-SHAKE-256s from V2 Wallops.
func (UserSignature) isPostQuantumFee(ctx *userSigContext) bool {
	switch ctx.keySig.Type() {
	case protocol.SignatureTypeMLDSA87:
		return ctx.GetActiveGlobals().ExecutorVersion.V2StarbaseEnabled()
	case protocol.SignatureTypeSLHDSAShake256s:
		return ctx.GetActiveGlobals().ExecutorVersion.V2WallopsEnabled()
	}
	return false
}

// burnsFromSigner reports whether a burn debits the signer's own credits: the
// signer is the principal, or the principal is a lite token account of the
// signing lite identity.
func (UserSignature) burnsFromSigner(ctx *userSigContext) bool {
	principal := ctx.transaction.Header.Principal
	signer := ctx.signer.GetUrl()

	// Compare account identities, not URLs: a query, fragment or user info
	// does not make the signer's own account another account
	if signer.AccountID32() == principal.AccountID32() {
		return true
	}
	return ctx.signer.Type() == protocol.AccountTypeLiteIdentity &&
		signer.AccountID32() == principal.IdentityAccountID32()
}

// verifySignerHolds verifies the signer holds at least the given credits.
func (UserSignature) verifySignerHolds(ctx *userSigContext, amount uint64) error {
	if !ctx.signer.CanDebitCredits(amount) {
		return errors.InsufficientCredits.WithFormat(
			"insufficient credits: have %s, want %s",
			protocol.FormatAmount(ctx.signer.GetCreditBalance(), protocol.CreditPrecisionPower),
			protocol.FormatAmount(amount, protocol.CreditPrecisionPower))
	}
	return nil
}

func (UserSignature) verifyTokenBalance(batch *database.Batch, ctx *userSigContext, amount *big.Int) error {
	// Load the principal
	account, err := batch.Account(ctx.transaction.Header.Principal).Main().Get()
	if err != nil {
		return errors.UnknownError.WithFormat("load transaction principal: %w", err)
	}

	// Verify it is a token account
	tokens, ok := account.(protocol.AccountWithTokens)
	if !ok {
		return errors.NotAllowed.WithFormat("%v is not a token account", ctx.transaction.Header.Principal)
	}

	// Verify it is an ACME token account
	if !protocol.AcmeUrl().Equal(tokens.GetTokenUrl()) {
		return errors.NotAllowed.WithFormat("invalid token account: have %v, want %v", tokens.GetTokenUrl(), protocol.AcmeUrl())
	}

	// Verify it has a sufficient balance
	if !tokens.CanDebitTokens(amount) {
		return errors.InsufficientBalance.WithFormat(
			"insufficient tokens: have %s, want %s",
			protocol.FormatBigAmount(tokens.TokenBalance(), protocol.AcmePrecisionPower),
			protocol.FormatBigAmount(amount, protocol.AcmePrecisionPower))
	}

	return nil
}
func (UserSignature) verifyCreditBalance(batch *database.Batch, ctx *userSigContext, amount uint64) error {
	// Load the principal
	account, err := batch.Account(ctx.transaction.Header.Principal).Main().Get()
	if err != nil {
		return errors.UnknownError.WithFormat("load transaction principal: %w", err)
	}

	// Verify it is a credit account
	var credits protocol.AccountWithCredits
	switch account := account.(type) {
	case protocol.AccountWithCredits:
		credits = account
	case *protocol.LiteTokenAccount:
		err := batch.Account(account.Url.RootIdentity()).Main().GetAs(&account)
		if err != nil {
			return errors.UnknownError.WithFormat("load lite identity: %w", err)
		}
	default:
		return errors.BadRequest.WithFormat("invalid principal: want a signer, got %v", account.Type())
	}

	// Verify it has a sufficient balance
	if !credits.CanDebitCredits(amount) {
		return errors.InsufficientBalance.WithFormat(
			"insufficient credits: have %s, want %s",
			protocol.FormatAmount(credits.GetCreditBalance(), protocol.CreditPrecisionPower),
			protocol.FormatAmount(amount, protocol.CreditPrecisionPower))
	}

	return nil
}

// Process processes a signature.
func (x UserSignature) Process(batch *database.Batch, ctx *SignatureContext) (_ *protocol.TransactionStatus, err error) {
	batch = batch.Begin(true)
	defer func() { commitOrDiscard(batch, &err) }()

	// Process the signature
	ctx2 := &userSigContext{SignatureContext: ctx}
	err = x.check(batch, ctx2)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	err = x.process(batch, ctx2)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	// Request additional signatures
	err = x.sendSignatureRequests(batch, ctx2)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	// Send the credit payment
	err = x.sendCreditPayment(batch, ctx2)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	// Don't send an authority signature if it's a suggestion
	if ctx2.keySig.GetVote() == protocol.VoteTypeSuggest && ctx.GetActiveGlobals().ExecutorVersion.V2VandenbergEnabled() {
		return nil, nil
	}

	// Send the authority signature if the authority is ready
	err = ctx.maybeSendAuthoritySignature(batch, &protocol.AuthoritySignature{
		Authority: ctx.getAuthority(),
		Delegator: ctx2.delegators,
	})
	return nil, errors.UnknownError.Wrap(err)
}

// process processes the signature.
func (UserSignature) process(batch *database.Batch, ctx *userSigContext) error {
	// Charge the fee. If that fails, attempt to charge 0.01 for recording the
	// failure.
	if !ctx.signer.DebitCredits(ctx.fee.AsUInt64()) {
		// At this point there's nothing we _can_ do if the signer has no
		// credits
		_ = ctx.signer.DebitCredits(protocol.FeeSignature.AsUInt64())

		return errors.InsufficientCredits.WithFormat("%v has insufficient credits: have %s, want %s", ctx.signer.GetUrl(),
			protocol.FormatAmount(ctx.signer.GetCreditBalance(), protocol.CreditPrecisionPower),
			protocol.FormatAmount(ctx.fee.AsUInt64(), protocol.CreditPrecisionPower))
	}

	// Record the timestamp as spent (windowed replay protection, #4132)
	ctx.keyEntry.UseTimestamp(ctx.keySig.GetTimestamp())

	// Store changes to the signer
	err := batch.Account(ctx.signer.GetUrl()).Main().Put(ctx.signer)
	if err != nil {
		return errors.UnknownError.WithFormat("store signer: %w", err)
	}

	if ctx.keySig.GetVote() == protocol.VoteTypeSuggest && ctx.GetActiveGlobals().ExecutorVersion.V2VandenbergEnabled() {
		// If it's a suggestion, add it to the chain only
		err = batch.Account(ctx.getSigner()).
			Transaction(ctx.transaction.ID().Hash()).
			RecordHistory(ctx.message)
	} else {
		// Otherwise, add it to the signature set and chain
		err = addSignature(batch, ctx.SignatureContext, ctx.signer, &database.SignatureSetEntry{
			KeyIndex: uint64(ctx.keyIndex),
			Version:  ctx.keySig.GetSignerVersion(),
			Hash:     ctx.message.Hash(),
			Path:     ctx.delegators,
		})
	}
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	return nil
}

// sendSignatureRequests sends signature requests so that the transaction
// will appear on the appropriate pending lists.
func (UserSignature) sendSignatureRequests(batch *database.Batch, ctx *userSigContext) error {
	// If this is the initiator signature
	if !ctx.isInitiator {
		return nil
	}

	// Send a notice to the principal, unless principal is a lite identity
	_, err := protocol.ParseLiteAddress(ctx.transaction.Header.Principal)
	isLite := err == nil && ctx.GetActiveGlobals().ExecutorVersion.V2VandenbergEnabled()
	if !isLite {
		msg := new(messaging.SignatureRequest)
		msg.Authority = ctx.transaction.Header.Principal
		msg.Cause = ctx.message.ID()
		msg.TxID = ctx.transaction.ID()
		err := ctx.didProduce(batch, msg.Authority, msg)
		if err != nil {
			return errors.UnknownError.Wrap(err)
		}
	}

	// If transaction requests additional authorities, send out signature requests
	authorities := ctx.transaction.GetAdditionalAuthorities()
	if ctx.GetActiveGlobals().ExecutorVersion.V2BaikonurEnabled() {
		authorities = append(authorities, ctx.transaction.Header.Authorities...)
	}
	for _, auth := range authorities {
		msg := new(messaging.SignatureRequest)
		msg.Authority = auth
		msg.Cause = ctx.message.ID()
		msg.TxID = ctx.transaction.ID()
		err := ctx.didProduce(batch, msg.Authority, msg)
		if err != nil {
			return errors.UnknownError.Wrap(err)
		}
	}

	return nil
}

// sendCreditPayment sends the principal a notice that the signer paid and (if
// the signature is the initiator) the transaction was initiated.
func (UserSignature) sendCreditPayment(batch *database.Batch, ctx *userSigContext) error {
	didInit, _ := protocol.SignatureDidInitiate(ctx.signature, ctx.transaction.Header.Initiator[:], nil)

	// Don't send a payment if we didn't pay anything. Since we don't (yet)
	// support anyone besides the initiator paying, this means only the
	// initiator should send a payment.
	if !didInit {
		return nil
	}

	return ctx.didProduce(
		batch,
		ctx.transaction.Header.Principal,
		&messaging.CreditPayment{
			Paid:      ctx.fee,
			Payer:     ctx.getSigner(),
			TxID:      ctx.transaction.ID(),
			Cause:     ctx.message.ID(),
			Initiator: didInit,
		},
	)
}

// computeSignerFee computes the fee that will be charged to the signer.
//
// If the signature is the initial signature, the fee is the base transaction
// fee + signature data surcharge + transaction data surcharge.
//
// Otherwise, the fee is the base signature fee + signature data surcharge.
func (UserSignature) computeSignerFee(ctx *userSigContext) (protocol.Fee, error) {
	// Don't charge fees for internal administrative functions
	signer := ctx.signature.GetSigner()
	_, isBvn := protocol.ParsePartitionUrl(signer)
	if isBvn || protocol.IsDnUrl(signer) {
		return 0, nil
	}

	// Compute the signature fee
	fee, err := ctx.GetActiveGlobals().Globals.FeeSchedule.ComputeSignatureFeeForVersion(ctx.signature, ctx.GetActiveGlobals().ExecutorVersion)
	if err != nil {
		return 0, errors.UnknownError.Wrap(err)
	}

	// Only charge the transaction fee for the initial signature
	if !ctx.isInitiator {
		return fee, nil
	}

	// Add the transaction fee for the initial signature
	txnFee, err := ctx.GetActiveGlobals().Globals.FeeSchedule.ComputeTransactionFee(ctx.transaction)
	if err != nil {
		return 0, errors.UnknownError.Wrap(err)
	}

	// Subtract the base signature fee, but not the oversize surcharge if there is one
	fee += txnFee - protocol.FeeSignature
	return fee, nil
}
