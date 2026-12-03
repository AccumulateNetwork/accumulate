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

	"github.com/spf13/cobra"

	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/merkle"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
)

// MarkRepair reports the mark points the conversion wrote.
//
// v1.4.6 left a chain whose count reached a mark boundary with the whole set
// in its head's hash list and no mark point for it; the mark point was
// written by the next append. A chain that was never appended to again keeps
// that shape. The DAG-BFT line writes a set's mark point when the set closes
// and keeps the open set in Tail records, so its first append to such a head
// fails (migrateTail finds 256 hashes where it expects none), and the set's
// entries cannot be read or proven.
//
// The missing mark point is the head's own state: its count and pending list,
// with the set's hashes. It is written only when the previous mark point (the
// empty state for the first set) with those hashes replays to the head, and
// the head's hash list is then cleared, as the DAG-BFT line writes a head.
// The chain's anchor does not change, so neither does the account's hash.
type MarkRepair struct {
	Repaired []string
	Refused  []string // the shape, but the set does not replay to the head: left as it is
	// Heads given the DAG-BFT shape (the repaired ones and those whose mark
	// point was already there)
	Normalized int
	Keys       map[string]bool
}

func (m *MarkRepair) String() string {
	s := fmt.Sprintf("  heads on a mark boundary holding the closed set: %d given the DAG-BFT shape, %d of them with their missing mark point written; %d refused\n", m.Normalized, len(m.Repaired), len(m.Refused))
	for _, l := range []struct {
		name string
		v    []string
	}{{"repaired", m.Repaired}, {"refused", m.Refused}} {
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

// RepairMarks writes the mark points of every chain in db whose head holds a
// closed set without one.
func RepairMarks(db *database.Database) (*MarkRepair, error) {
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

	r := &MarkRepair{Keys: map[string]bool{}}
	for i, u := range urls {
		if i%10_000 == 0 {
			slog.Info("Repairing mark points", "accounts", i, "of", len(urls))
		}
		if err := repairAccountMarks(db, u, r); err != nil {
			return r, err
		}
	}
	return r, nil
}

func repairAccountMarks(db *database.Database, u *url.URL, r *MarkRepair) error {
	b := db.Begin(true)
	defer b.Discard()
	a := b.Account(u)
	chains, err := a.Chains().Get()
	if err != nil {
		return fmt.Errorf("chains of %v: %w", u, err)
	}
	before, err := a.Hash()
	if err != nil {
		return fmt.Errorf("hash of %v: %w", u, err)
	}
	var wrote bool
	for _, cm := range chains {
		c, err := a.ChainByName(cm.Name)
		if err != nil {
			return fmt.Errorf("chain %s of %v: %w", cm.Name, u, err)
		}
		ok, err := repairChainMark(c.Inner(), fmt.Sprintf("%v#%s", u, cm.Name), r)
		if err != nil {
			return err
		}
		wrote = wrote || ok
	}
	if !wrote {
		return nil
	}
	after, err := a.Hash()
	if err != nil {
		return fmt.Errorf("hash of %v: %w", u, err)
	}
	if after != before {
		return fmt.Errorf("repairing the mark points of %v changed its hash", u)
	}
	return b.Commit()
}

func repairChainMark(c *merkle.Chain, name string, r *MarkRepair) (bool, error) {
	head, err := c.Head().Get()
	if err != nil {
		return false, fmt.Errorf("%s: head: %w", name, err)
	}
	freq := c.MarkFreq()
	if head.Count == 0 || head.Count%freq != 0 || int64(len(head.HashList)) != freq {
		return false, nil
	}
	set := copyHashes(head.HashList)
	last := uint64(head.Count - 1)
	mark, err := c.States(last).Get()
	switch {
	case err == nil:
		// The mark point is there: it must be the head's state
		if !replays(mark, nil, head) || !sameHashes(mark.HashList, set) {
			r.Refused = append(r.Refused, fmt.Sprintf("%s mark %d: the mark point is not the head's state", name, last))
			return false, nil
		}
	case errors.Is(err, errors.NotFound):
		prev := new(merkle.State)
		if head.Count > freq {
			prev, err = c.States(uint64(head.Count - freq - 1)).Get()
			if err != nil {
				r.Refused = append(r.Refused, fmt.Sprintf("%s mark %d: the mark point before it: %v", name, last, err))
				return false, nil
			}
		}
		if !replays(prev, set, head) {
			r.Refused = append(r.Refused, fmt.Sprintf("%s mark %d: the set does not replay to the head", name, last))
			return false, nil
		}
		mark = &merkle.State{Count: head.Count, Pending: copyHashes(head.Pending), HashList: set}
		if err := c.States(last).Put(mark); err != nil {
			return false, fmt.Errorf("%s: write mark %d: %w", name, last, err)
		}
		r.Repaired = append(r.Repaired, fmt.Sprintf("%s mark %d", name, last))
		r.Keys[c.States(last).Key().String()] = true
	default:
		return false, fmt.Errorf("%s: mark %d: %w", name, last, err)
	}

	// Give the chain the shape the DAG-BFT line writes when a set closes: the
	// set in its elements, index and Tail records, and a head without it.
	// RestoreHead checks the set against the head again.
	anchor := head.Anchor()
	if err := c.RestoreHead(head, set); err != nil {
		return false, fmt.Errorf("%s: restore the head: %w", name, err)
	}
	nh, err := c.Head().Get()
	if err != nil {
		return false, fmt.Errorf("%s: head: %w", name, err)
	}
	if len(nh.HashList) != 0 || nh.Count != head.Count || !bytes.Equal(nh.Anchor(), anchor) {
		return false, fmt.Errorf("%s: restoring the head changed it", name)
	}
	r.Normalized++
	r.Keys[c.Head().Key().String()] = true
	base := uint64(head.Count - freq)
	for i, h := range set {
		r.Keys[c.Element(base+uint64(i)).Key().String()] = true
		r.Keys[c.ElementIndex(h).Key().String()] = true
	}
	for k := uint64(0); k*8 < uint64(freq); k++ {
		r.Keys[c.Tail(k).Key().String()] = true
	}
	return true, nil
}

func sameHashes(a, b [][]byte) bool {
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

func copyHashes(l [][]byte) [][]byte {
	out := make([][]byte, len(l))
	for i, h := range l {
		if h != nil {
			out[i] = append([]byte(nil), h...)
		}
	}
	return out
}

var repairCmd = &cobra.Command{
	Use:   "repair <store>",
	Short: "Write the mark points v1.4.6 left in a chain's head (see MarkRepair); then run marks",
	Args:  cobra.ExactArgs(1),
	Run: func(_ *cobra.Command, args []string) {
		kv, err := openStore(args[0])
		if err != nil {
			fatalf("%v", err)
		}
		db := database.New(kv, nil)
		defer func() { _ = db.Close() }()
		r, err := RepairMarks(db)
		if r != nil {
			fmt.Print(r)
		}
		if err != nil {
			fatalf("%v", err)
		}
	},
}
