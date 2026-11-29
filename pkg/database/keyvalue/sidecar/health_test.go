// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package sidecar

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/memory"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
)

// A read that fails marks the sidecar down and counts; a read the sidecar
// answers, found or not, ends it. The era client shares its parent's Health.
func TestHealth(t *testing.T) {
	side := memory.New(nil)
	key := record.NewKey("Account", "foo.acme", "Main")
	put(t, side, key, "v")
	srv := httptest.NewServer(Handler(side))

	h := new(Health)
	c := &Client{URL: srv.URL, Health: h}
	require.False(t, h.Down(time.Minute))

	_, err := get(c, key)
	require.NoError(t, err)
	require.False(t, h.Down(time.Minute))

	srv.Close() // the sidecar goes down
	_, err = get(c.AsEra(), key)
	require.ErrorIs(t, err, errors.NotFound, "a failed read is reported as not found")
	require.True(t, h.Down(time.Minute), "the era client did not share the parent's Health")
	require.Equal(t, uint64(1), h.Failures())
	require.False(t, h.Down(0), "down outside the window")

	srv = httptest.NewServer(Handler(side)) // back, at a new address
	defer srv.Close()
	c.URL = srv.URL
	_, err = get(c, record.NewKey("Account", "missing.acme", "Main"))
	require.ErrorIs(t, err, errors.NotFound)
	require.False(t, h.Down(time.Minute), "an answered read did not end the outage")
}
