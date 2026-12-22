// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"bytes"
	"sort"

	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute/v2/chain"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// pathTally is the tally of the counted entries of one delegation path of a
// signer's signature set.
type pathTally struct {
	count    map[protocol.VoteType]uint64
	families map[protocol.VoteType][]protocol.SignatureFamily
	counted  uint64
}

// signerVoteWithFamilies computes the vote of a signer and the families of
// that vote (AIP-058 section 5). If route is not nil, only the signatures made
// for that delegation route are counted, as every vote from authorityWillVote
// is (KourouPatch1, included from V2Starbase). Otherwise the paths of the
// signature set are evaluated in ascending order of their path hash and the
// first path that produces a vote gives the signer's vote. For a page whose
// book has a policy, only the entries the policy counts are counted and an
// Accept or Reject vote requires the families of the entries with that vote to
// cover the required families. MUST NOT MODIFY STATE.
func (m *MessageContext) signerVoteWithFamilies(batch *database.Batch, transaction *protocol.Transaction, signer protocol.Signer, route *[32]byte) (*chain.AuthVote, error) {
	signerUrl := signer.GetUrl()

	// Get thresholds
	var tReject, tResponse uint64
	tAccept := signer.GetSignatureThreshold()
	entryCount := 1

	if page, ok := signer.(*protocol.KeyPage); ok {
		tReject = page.RejectThreshold
		tResponse = page.ResponseThreshold
		entryCount = len(page.Keys)
	}

	if tReject == 0 {
		tReject = tAccept
	}

	// Load the book's policy
	book, err := chain.LoadSignerBook(batch, signer)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	if book != nil && !book.HasSignaturePolicy() {
		book = nil
	}
	var required []protocol.SignatureFamily
	if book != nil {
		required = chain.EffectiveRequiredFamilies(book)
	}

	// Load the active signature set
	entries, err := batch.
		Account(signerUrl).
		Transaction(transaction.ID().Hash()).
		Signatures().
		Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load %v signatures: %w", signerUrl, err)
	}

	// Tally the counted entries of each delegation path
	paths := map[[32]byte]*pathTally{}
	for _, entry := range entries {
		sig, err := m.GetSignatureAs(batch, entry.Hash)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("load %v: %w", signerUrl.WithTxID(entry.Hash), err)
		}

		h := entry.PathHash()
		if route != nil && h != *route {
			continue
		}
		p, ok := paths[h]
		if !ok {
			p = &pathTally{
				count:    map[protocol.VoteType]uint64{},
				families: map[protocol.VoteType][]protocol.SignatureFamily{},
			}
			paths[h] = p
		}

		families := chain.SignatureEntryFamilies(sig)
		if book != nil && !chain.SignatureEntryIsCounted(book, families) {
			continue
		}

		vote := sig.GetVote()
		p.counted++
		p.count[vote]++
		p.families[vote] = protocol.SignatureFamilySetUnion(p.families[vote], families)
	}

	// Evaluate the paths in ascending order of their path hash. With a route
	// there is at most one.
	hashes := make([][32]byte, 0, len(paths))
	for h := range paths {
		hashes = append(hashes, h)
	}
	sort.Slice(hashes, func(i, j int) bool { return bytes.Compare(hashes[i][:], hashes[j][:]) < 0 })

	covered := func(p *pathTally, vote protocol.VoteType) bool {
		return protocol.SignatureFamilySetIsSubset(required, p.families[vote])
	}
	result := func(p *pathTally, vote protocol.VoteType) *chain.AuthVote {
		return &chain.AuthVote{Source: signerUrl, Vote: vote, Families: p.families[vote]}
	}

	for _, h := range hashes {
		p := paths[h]

		// Check the response threshold
		if p.counted < tResponse {
			continue
		}

		// Check the accept threshold and coverage
		if p.count[protocol.VoteTypeAccept] >= tAccept && covered(p, protocol.VoteTypeAccept) {
			return result(p, protocol.VoteTypeAccept), nil
		}

		// Check the reject threshold and coverage
		if p.count[protocol.VoteTypeReject] >= tReject && covered(p, protocol.VoteTypeReject) {
			return result(p, protocol.VoteTypeReject), nil
		}

		// If it is not possible to reach consensus, the signer abstains. The
		// test is on counts alone.
		undecided := uint64(entryCount) - p.counted
		couldAccept := p.count[protocol.VoteTypeAccept]+undecided >= tAccept
		couldReject := p.count[protocol.VoteTypeReject]+undecided >= tReject
		if !couldAccept && !couldReject {
			return result(p, protocol.VoteTypeAbstain), nil
		}
	}

	return nil, nil
}
