// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// Before Starbase, Validate and Process reject an envelope that contains an
// MLDSA87 signature as a whole, before reading the database or executing any
// message (this executor has no database, so any further step would panic).
func TestEnvelopeWithMLDSA87RejectedBeforeStarbase(t *testing.T) {
	x := &Executor{globals: &Globals{}}
	x.globals.Active.ExecutorVersion = protocol.ExecutorVersionV2Kourou

	env := &messaging.Envelope{
		Transaction: []*protocol.Transaction{{}},
		Signatures:  []protocol.Signature{&protocol.ED25519Signature{}, &protocol.DelegatedSignature{Signature: &protocol.MLDSA87Signature{}}},
	}

	st, err := x.Validate(env, false)
	require.Nil(t, st)
	require.ErrorIs(t, err, errors.BadRequest)
	require.ErrorContains(t, err, "unsupported signature type mldsa87")

	st, err = (&Block{Executor: x}).Process(env)
	require.Nil(t, st)
	require.ErrorIs(t, err, errors.BadRequest)
	require.ErrorContains(t, err, "unsupported signature type mldsa87")

	// From Starbase the check passes the envelope on
	x.globals.Active.ExecutorVersion = protocol.ExecutorVersionV2Starbase
	require.NoError(t, x.checkEnvelopeSignatureTypes(env))
}
