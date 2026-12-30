// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package run

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

type fakeHaltTarget struct{ pending bool }

func (f *fakeHaltTarget) RequestHaltAll()           { f.pending = true }
func (f *fakeHaltTarget) CancelHaltAll()            { f.pending = false }
func (f *fakeHaltTarget) GetHaltStatus() HaltStatus { return HaltStatus{Pending: f.pending} }

// Only a direct request from the same machine may use the halt endpoint.
func TestHaltAccess(t *testing.T) {
	cases := []struct {
		name, remote, host string
		header             string
		ok                 bool
	}{
		{name: "IPv4 loopback", remote: "127.0.0.1:5000", host: "127.0.0.1:16595", ok: true},
		{name: "IPv6 loopback", remote: "[::1]:5000", host: "[::1]:16595", ok: true},
		{name: "Mapped loopback", remote: "[::ffff:127.0.0.1]:5000", host: "localhost:16595", ok: true},
		{name: "Localhost without a port", remote: "127.0.0.1:5000", host: "localhost", ok: true},
		{name: "Remote", remote: "192.0.2.1:5000", host: "192.0.2.9:16595"},
		{name: "Remote claiming a local host", remote: "192.0.2.1:5000", host: "localhost:16595"},
		{name: "Proxy keeps the host", remote: "127.0.0.1:5000", host: "api.example.com"},
		{name: "Proxy adds X-Forwarded-For", remote: "127.0.0.1:5000", host: "localhost:16595", header: "X-Forwarded-For"},
		{name: "Proxy adds Forwarded", remote: "127.0.0.1:5000", host: "localhost:16595", header: "Forwarded"},
		{name: "Proxy adds Via", remote: "127.0.0.1:5000", host: "localhost:16595", header: "Via"},
		{name: "No remote address", host: "localhost:16595"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			do := func(method string, before bool) (int, bool) {
				inst := &fakeHaltTarget{pending: before}
				r := httptest.NewRequest(method, "/admin/halt", nil)
				r.RemoteAddr, r.Host = c.remote, c.host
				if c.header != "" {
					r.Header.Set(c.header, "192.0.2.1")
				}
				w := httptest.NewRecorder()
				serveHalt(inst, w, r)
				return w.Code, inst.pending
			}

			want := http.StatusNotFound
			if c.ok {
				want = http.StatusOK
			}
			code, pending := do(http.MethodPost, false)
			require.Equal(t, want, code)
			require.Equal(t, c.ok, pending)

			code, pending = do(http.MethodDelete, true)
			require.Equal(t, want, code)
			require.Equal(t, !c.ok, pending)

			code, _ = do(http.MethodGet, false)
			require.Equal(t, want, code)
		})
	}
}
