// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package api

import (
	"context"
	"time"

	"github.com/cometbft/cometbft/libs/log"
	"gitlab.com/accumulatenetwork/accumulate/internal/logging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/client/signing"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// Faucet implements [api.Faucet].
//
// Faucet signs and submits one request at a time, so this faucet hands its
// submissions to the submitter in timestamp order. That orders arrival, not
// execution: a submission the network accepts can still fail when it executes,
// for example behind an outside signature with a later timestamp, and the
// faucet does not see that failure.
//
// The faucet key is not the faucet's alone: on a devnet anyone can derive it
// and sign with it. So the faucet does not trust the signer state it read at
// startup. Each timestamp is at least the current time in milliseconds, which
// keeps it ahead of other signers that use wall-clock timestamps. When the
// network rejects a signature's timestamp or signer version anyway, the faucet
// reads the signer again and retries once (#4653).
//
// The floor is one-way. After the faucet's first request the key's LastUsedOn
// is a millisecond time, so any other user of the key must also use
// millisecond (or later) timestamps.
type Faucet struct {
	logger    logging.OptionalLogger
	account   *url.URL
	token     *url.URL
	precision uint64
	amount    uint64
	issue     bool
	submitter api.Submitter
	querier   api.Querier2

	signingKey build.Signer
	keyHash    []byte
	signerUrl  *url.URL

	// lock serializes signing and submission and guards the signer state. It
	// is a channel so a caller can give up waiting when its context ends.
	lock          chan struct{}
	now           func() uint64
	signerVersion uint64
	lastTimestamp uint64 // the last timestamp the faucet signed with or saw
}

// FaucetParams are the parameters for a [Faucet].
type FaucetParams struct {
	Logger    log.Logger
	Account   *url.URL
	Key       build.Signer
	Submitter api.Submitter
	Querier   api.Querier
	Events    api.EventService // Unused

	Amount uint64
}

var _ api.Faucet = (*Faucet)(nil)

// NewFaucet creates a new Faucet with the given parameters.
func NewFaucet(ctx context.Context, params FaucetParams) (*Faucet, error) {
	f := new(Faucet)
	f.logger.Set(params.Logger)
	f.account = params.Account
	f.signingKey = params.Key
	f.submitter = params.Submitter
	f.querier = api.Querier2{Querier: params.Querier}
	f.lock = make(chan struct{}, 1)
	f.now = func() uint64 { return uint64(time.Now().UnixMilli()) }

	if params.Amount == 0 {
		f.amount = 10
	} else {
		f.amount = params.Amount
	}

	// Load the token type
	q := f.querier
	r, err := q.QueryAccount(ctx, f.account, nil)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load account %v: %w", f.account, err)
	}
	switch account := r.Account.(type) {
	case *protocol.TokenIssuer:
		f.precision = account.Precision
		f.issue = true
		f.token = account.Url
	case protocol.AccountWithTokens:
		var issuer *protocol.TokenIssuer
		_, err = q.QueryAccountAs(ctx, account.GetTokenUrl(), nil, &issuer)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("load issuer %v: %w", account.GetTokenUrl(), err)
		}
		f.precision = issuer.Precision
		f.token = account.GetTokenUrl()
	default:
		return nil, errors.UnknownError.WithFormat("cannot send tokens from %v (%v)", f.account, account.Type())
	}

	// Get the key hash
	pkh, ok := params.Key.Address().GetPublicKeyHash()
	if !ok {
		return nil, errors.BadRequest.With("key does not have a hash")
	}

	// Find the signer
	f.keyHash = pkh
	err = f.loadSigner(ctx)
	if err != nil {
		return nil, err
	}

	return f, nil
}

// loadSigner reads the faucet key's signer and its entry. It sets the signer
// version and moves the timestamp up to the entry's LastUsedOn. It never moves
// the timestamp down: the network's value can lag behind submissions that have
// not executed yet. The caller must hold f.lock, except in NewFaucet.
func (f *Faucet) loadSigner(ctx context.Context) error {
	results, err := f.querier.SearchForPublicKeyHash(ctx, f.account, &api.PublicKeyHashSearchQuery{PublicKeyHash: f.keyHash})
	if err != nil {
		return errors.UnknownError.WithFormat("find %x in %v: %w", f.keyHash[:4], f.account, err)
	}
	if results.Total == 0 || len(results.Records) == 0 {
		return errors.NotFound.WithFormat("could not find %x in %v", f.keyHash[:4], f.account)
	}

	signer := results.Records[0]
	f.signerUrl = signer.Signer
	f.signerVersion = signer.Version
	if signer.Entry != nil && signer.Entry.LastUsedOn > f.lastTimestamp {
		f.lastTimestamp = signer.Entry.LastUsedOn
	}
	return nil
}

// nextTimestamp returns a timestamp greater than every timestamp the faucet
// has signed with or seen, and at least the current time in milliseconds. The
// caller must hold f.lock.
func (f *Faucet) nextTimestamp() uint64 {
	next := f.lastTimestamp + 1
	if now := f.now(); now > next {
		next = now
	}
	f.lastTimestamp = next
	return next
}

// Type returns [api.ServiceTypeFaucet].
func (f *Faucet) Type() api.ServiceType { return api.ServiceTypeFaucet }

// ServiceAddress returns `/acc-svc/facuet:{token}`.
func (f *Faucet) ServiceAddress() *api.ServiceAddress { return f.Type().AddressForUrl(f.token) }

// Stop does nothing.
func (f *Faucet) Stop() {}

// Faucet implements [api.Faucet.Faucet].
//
// It returns an error if the network rejects any part of the submission, so a
// caller does not mistake a refusal for success.
func (f *Faucet) Faucet(ctx context.Context, account *url.URL, opts api.FaucetOptions) (*api.Submission, error) {
	ctx, cancel := context.WithTimeout(ctx, faucetTimeout)
	defer cancel()

	select {
	case f.lock <- struct{}{}:
		defer func() { <-f.lock }()
	case <-ctx.Done():
		return nil, errors.UnknownError.WithFormat("wait for the faucet: %w", ctx.Err())
	}

	subs, err := f.submit(ctx, account)
	if err != nil {
		return nil, err
	}

	// Another signer used the faucet key with a later timestamp, or the key
	// page changed. Read the signer again and retry once.
	if e := firstError(subs); e != nil && (e.Is(errors.BadTimestamp) || e.Is(errors.BadSignerVersion)) {
		f.logger.Info("Reloading the faucet signer after a rejection", "err", e)
		err = f.loadSigner(ctx)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("reload signer: %w", err)
		}
		subs, err = f.submit(ctx, account)
		if err != nil {
			return nil, err
		}
	}

	if e := firstError(subs); e != nil {
		return nil, e
	}
	return subs[0], nil
}

// faucetTimeout bounds one faucet request, including the wait for the faucet,
// so a hung submitter cannot block every later request indefinitely.
const faucetTimeout = time.Minute

// firstError returns the first error among the submissions. The transaction
// and its signature each have a status; a rejected signature leaves the
// transaction's status clean. A submission can also be refused with no status
// at all, when the consensus engine returns no result set; then only Success
// and Message say so.
func firstError(subs []*api.Submission) *errors.Error {
	for _, sub := range subs {
		if sub.Status != nil && sub.Status.Error != nil {
			return sub.Status.Error
		}
	}
	for _, sub := range subs {
		if !sub.Success {
			return errors.UnknownError.WithFormat("submission refused: %s", sub.Message)
		}
		if sub.Status == nil {
			return errors.InternalError.WithFormat("submission has no status: %s", sub.Message)
		}
	}
	return nil
}

// submit signs and submits a single faucet transaction. It returns at least
// one submission or an error. The caller must hold f.lock.
func (f *Faucet) submit(ctx context.Context, account *url.URL) ([]*api.Submission, error) {
	b := build.Transaction().For(f.account)
	if f.issue {
		b = b.IssueTokens(f.amount, f.precision).
			To(account).
			FinishTransaction()
	} else {
		b = b.SendTokens(f.amount, f.precision).
			To(account).
			FinishTransaction()
	}

	env, err := b.SignWith(f.signerUrl).
		Signer(f.signingKey).
		Version(f.signerVersion).
		Timestamp(signing.TimestampFromValue(f.nextTimestamp())).
		Done()
	if err != nil {
		return nil, err
	}

	// Submit the envelope
	subs, err := f.submitter.Submit(ctx, env, api.SubmitOptions{})
	if err != nil {
		f.logger.Error("Failed to submit", "err", err)
	}
	for _, sub := range subs {
		if sub.Status == nil || sub.Status.Error == nil {
			f.logger.Info("Submitted", "submission", sub)
		} else {
			f.logger.Error("Submission failed", "err", sub.Status.Error, "submission", sub)
		}
	}

	if len(subs) == 0 {
		if err != nil {
			return nil, errors.UnknownError.WithFormat("failed to submit: %w", err)
		}
		return nil, errors.InternalError.With("failed to submit")
	}
	return subs, nil
}
