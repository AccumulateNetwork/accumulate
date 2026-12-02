// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package primary

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/consensus/types"
)

// TestARestoredSoleValidatorHeaderSkippedForAMissingParentIsCertifiedWhenItArrives:
// a committee of one restores its uncertified header at round 1 with its own
// vote, a quorum, while the parent the header names is not in the DAG. Start
// skips it (restoredCertifiableLocked). When the parent then arrives as a
// certificate, the header must be certified: no peer can send a vote, so
// without a retry it would wait for ever (#4647).
func TestARestoredSoleValidatorHeaderSkippedForAMissingParentIsCertifiedWhenItArrives(t *testing.T) {
	v := newTestValidator(t)
	elsewhere := newTestDAG()
	genesis := createGenesisCertificates(t, []*testValidator{v}, newTestCommittee([]*testValidator{v}, 1), elsewhere)
	d := newTestDAG()
	p, digest := restoredSolePrimary(t, v, d, 1, []types.CertificateDigest{genesis[0].Digest()})

	// The first rebroadcast of the restored header comes from the Start loop,
	// so Start's own certification pass has run and left the header waiting.
	var once sync.Once
	rebroadcast := make(chan struct{})
	p.broadcastHeader = func(_ context.Context, h *types.Header) error {
		if h.Digest() == digest {
			once.Do(func() { close(rebroadcast) })
		}
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = p.Start(ctx) }()
	t.Cleanup(func() { cancel(); <-done; p.wg.Wait() })

	select {
	case <-rebroadcast:
	case <-time.After(5 * time.Second):
		t.Fatal("the restored header was never rebroadcast")
	}
	p.pendingMu.Lock()
	_, waiting := p.ourHeaders[digest]
	p.pendingMu.Unlock()
	require.True(t, waiting, "precondition: the restored header waits after start")
	require.Zero(t, d.RoundCount(1), "precondition: skipped at start")

	p.OnCertificateReceived(genesis[0])
	require.Eventually(t, func() bool { return d.RoundCount(0) > 0 }, 5*time.Second, 10*time.Millisecond, "precondition: the parent arrived")
	require.Eventually(t, func() bool { return d.RoundCount(1) > 0 }, 5*time.Second, 10*time.Millisecond,
		"the restored header was not certified after its parent arrived")
}
