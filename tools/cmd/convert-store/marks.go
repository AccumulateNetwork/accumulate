// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package main

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/merkle"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
)

// MarkCheck reports the mark-point check: every chain's mark points are
// replayed forward to its head.
//
// A mark point is the chain's state after a whole mark set, and carries that
// set's hashes. Adding them to the previous mark point's state (to the empty
// state for the first set) must give this one, and adding the open set's
// hashes to the last mark point must give the head. The head's anchor is part
// of the account's hash, which restore checks against the account's BPT leaf.
// So a mark point is bound to the state root when every link from it to the
// head holds. Records folded in from the sidecar are mostly mark points, and
// this is what binds them.
//
// A link between two held states that does not hold is a failure. A missing
// mark point breaks the run: the mark points before it are held but bound to
// nothing (Unbound). Mainnet's genesis snapshot carried some chains with their
// head and no early mark points; those are missing, not unbound.
type MarkCheck struct {
	Chains    int // chains checked
	Marks     int // mark points held
	Bound     int // ... and bound to their head
	Missing   int // mark points the chains' heads imply and the store lacks
	MissingAt []string
	Unbound   []string
	Broken    []string // a link that does not hold: a failure
}

func (m *MarkCheck) String() string {
	s := fmt.Sprintf("  mark points: %d chains, %d mark points held, %d bound to their head, %d missing, %d held but unbound, %d broken links\n",
		m.Chains, m.Marks, m.Bound, m.Missing, len(m.Unbound), len(m.Broken))
	for _, l := range []struct {
		name string
		v    []string
	}{{"broken", m.Broken}, {"missing", m.MissingAt}, {"unbound", unboundByChain(m.Unbound)}} {
		for i, v := range l.v {
			if i == 20 {
				s += fmt.Sprintf("    ... %d more %s\n", len(l.v)-20, l.name)
				break
			}
			s += fmt.Sprintf("    %s %s\n", l.name, v)
		}
	}
	return s
}

// CheckMarks runs the mark-point check over every chain of every account
// in db's BPT.
func CheckMarks(db *database.Database) (*MarkCheck, error) {
	var urls []*url.URL
	b := db.Begin(false)
	it := b.IterateAccounts()
	for it.Next() {
		urls = append(urls, it.Value().Url())
	}
	b.Discard()
	if it.Err() != nil {
		return nil, it.Err()
	}

	r := new(MarkCheck)
	for i, u := range urls {
		if i%10_000 == 0 {
			slog.Info("Checking mark points", "accounts", i, "of", len(urls))
		}
		err := checkAccountMarks(db, u, r)
		if err != nil {
			return r, err
		}
	}
	return r, nil
}

func checkAccountMarks(db *database.Database, u *url.URL, r *MarkCheck) error {
	b := db.Begin(false)
	defer b.Discard()
	a := b.Account(u)
	chains, err := a.Chains().Get()
	if err != nil {
		return fmt.Errorf("chains of %v: %w", u, err)
	}
	for _, cm := range chains {
		c, err := a.ChainByName(cm.Name)
		if err != nil {
			return fmt.Errorf("chain %s of %v: %w", cm.Name, u, err)
		}
		r.Chains++
		err = checkChainMarks(c.Inner(), fmt.Sprintf("%v#%s", u, cm.Name), r)
		if err != nil {
			return err
		}
	}
	return nil
}

func checkChainMarks(c *merkle.Chain, name string, r *MarkCheck) error {
	head, err := c.Head().Get()
	if err != nil {
		return fmt.Errorf("%s: head: %w", name, err)
	}
	freq := c.MarkFreq()

	// prev is the state the next set replays onto; nil when unknown (after a
	// missing mark point). run is the held mark points since the last break,
	// bound if the run reaches the head intact.
	prev := new(merkle.State)
	var run []int64
	breakRun := func() {
		for _, i := range run {
			r.Unbound = append(r.Unbound, fmt.Sprintf("%s mark %d", name, i))
		}
		run = run[:0]
	}

	for i := freq - 1; i < head.Count; i += freq {
		mark, err := c.States(uint64(i)).Get()
		switch {
		case err == nil:
		case errors.Is(err, errors.NotFound):
			r.Missing++
			r.MissingAt = append(r.MissingAt, fmt.Sprintf("%s mark %d of %d entries", name, i, head.Count))
			breakRun()
			prev = nil
			continue
		default:
			return fmt.Errorf("%s: mark %d: %w", name, i, err)
		}
		r.Marks++
		if int64(len(mark.HashList)) != freq || mark.Count != i+1 {
			r.Broken = append(r.Broken, fmt.Sprintf("%s mark %d: count %d with %d hashes, want %d with %d", name, i, mark.Count, len(mark.HashList), i+1, freq))
			breakRun()
			prev = nil
			continue
		}
		if prev != nil && !replays(prev, mark.HashList, mark) {
			r.Broken = append(r.Broken, fmt.Sprintf("%s mark %d does not follow from the mark before it", name, i))
			breakRun()
		}
		run = append(run, i)
		prev = &merkle.State{Count: mark.Count, Pending: mark.Pending}
	}

	// The open set onto the last state must give the head
	if prev == nil {
		breakRun()
		return nil
	}
	// On a boundary the last mark point is the head (the loop above reached
	// it); OpenSet answers the set that just closed, already replayed
	var open [][]byte
	if head.Count%freq != 0 {
		open, err = c.OpenSet(head)
		if err != nil {
			return fmt.Errorf("%s: open set: %w", name, err)
		}
	}
	if !replays(prev, open, head) {
		r.Broken = append(r.Broken, fmt.Sprintf("%s: the head does not follow from the last mark point", name))
		breakRun()
		return nil
	}
	r.Bound += len(run)
	return nil
}

// replays reports whether adding hashes to from gives the count and pending
// list of want. from is not modified.
func replays(from *merkle.State, hashes [][]byte, want *merkle.State) bool {
	st := &merkle.State{Count: from.Count, Pending: append([][]byte(nil), from.Pending...)}
	for _, h := range hashes {
		st.AddEntry(h)
	}
	if st.Count != want.Count {
		return false
	}
	a, b := trimNil(st.Pending), trimNil(want.Pending)
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !bytes.Equal(a[i], b[i]) {
			return false
		}
	}
	return true
}

func trimNil(l [][]byte) [][]byte {
	for len(l) > 0 && len(l[len(l)-1]) == 0 {
		l = l[:len(l)-1]
	}
	return l
}

var marksCmd = &cobra.Command{
	Use:   "marks <store>",
	Short: "Replay every chain's mark points to its head (a LevelDB or BlockchainDB store)",
	Args:  cobra.ExactArgs(1),
	Run: func(_ *cobra.Command, args []string) {
		kv, err := openStore(args[0])
		if err != nil {
			fatalf("%v", err)
		}
		db := database.New(kv, nil)
		defer func() { _ = db.Close() }()
		r, err := CheckMarks(db)
		if r != nil {
			fmt.Print(r)
		}
		if err != nil {
			fatalf("%v", err)
		}
		if len(r.Broken) > 0 {
			os.Exit(1)
		}
	},
}

// unboundByChain summarizes unbound mark points as one line per chain.
func unboundByChain(l []string) []string {
	var out []string
	var last string
	var n int
	var first, end string
	flush := func() {
		if n > 0 {
			out = append(out, fmt.Sprintf("%s: %d mark points, %s to %s", last, n, first, end))
		}
	}
	for _, u := range l {
		i := strings.LastIndex(u, " mark ")
		c, m := u[:i], u[i+6:]
		if c != last {
			flush()
			last, n, first = c, 0, m
		}
		n++
		end = m
	}
	flush()
	return out
}
