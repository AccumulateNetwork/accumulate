// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package main

import (
	"bytes"
	"fmt"

	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
)

// BPTDiff is how the converted store's state tree differs from the source's.
//
// The one difference allowed is a leaf the source holds for an account that
// holds nothing -- no main state, chain, pending transaction or directory
// entry. v1.4.6 gave such an account a leaf, hashing to the same value for
// every one of them, whenever a write touched its bookkeeping; the DAG-BFT
// line keeps none (executor spec invariant 13, #4437), so restore does not
// make one, and the converted root differs from the source's by exactly
// those leaves.
type BPTDiff struct {
	Leaves  int        // in the source
	Dropped []*url.URL // empty-account leaves the conversion drops
	Empty   []byte     // the value every dropped leaf holds
	Other   []string   // any other difference: a failure
}

func (d *BPTDiff) String() string {
	s := fmt.Sprintf("  state tree: %d source leaves; %d empty-account leaves dropped (invariant 13)", d.Leaves, len(d.Dropped))
	if len(d.Dropped) > 0 {
		s += fmt.Sprintf(", all = %x", d.Empty)
	}
	s += fmt.Sprintf("; %d other differences\n", len(d.Other))
	for i, o := range d.Other {
		if i == 20 {
			s += fmt.Sprintf("    ... %d more\n", len(d.Other)-20)
			break
		}
		s += "    " + o + "\n"
	}
	return s
}

func leaves(db *database.Database) (map[[32]byte][]byte, error) {
	b := db.Begin(false)
	defer b.Discard()
	m := map[[32]byte][]byte{}
	it := b.BPT().Iterate(1000)
	for it.Next() {
		for _, e := range it.Value() {
			m[e.Key.Hash()] = e.Value
		}
	}
	return m, it.Err()
}

// CompareBPT compares the state trees of the source and converted stores
// leaf by leaf.
func CompareBPT(src, dst *database.Database) (*BPTDiff, error) {
	a, err := leaves(src)
	if err != nil {
		return nil, fmt.Errorf("source leaves: %w", err)
	}
	b, err := leaves(dst)
	if err != nil {
		return nil, fmt.Errorf("converted leaves: %w", err)
	}
	d := &BPTDiff{Leaves: len(a)}
	missing := map[[32]byte]bool{}
	for h, va := range a {
		vb, ok := b[h]
		switch {
		case !ok:
			missing[h] = true
		case !bytes.Equal(va, vb):
			d.Other = append(d.Other, fmt.Sprintf("leaf %x differs", h))
		}
	}
	for h := range b {
		if _, ok := a[h]; !ok {
			d.Other = append(d.Other, fmt.Sprintf("leaf %x added", h))
		}
	}
	if len(missing) == 0 {
		return d, nil
	}

	// Name the accounts whose leaves are missing and check each holds nothing
	sb := src.Begin(false)
	defer sb.Discard()
	db := dst.Begin(false)
	defer db.Discard()
	it := sb.IterateAccounts()
	for it.Next() {
		h := it.Value().Key().Hash()
		if !missing[h] {
			continue
		}
		delete(missing, h)
		u := it.Value().Url()
		empty, err := holdsNothing(db.Account(u))
		if err != nil {
			return nil, err
		}
		switch {
		case !empty:
			d.Other = append(d.Other, fmt.Sprintf("leaf of %v missing, and it holds something", u))
		case d.Empty == nil:
			d.Empty = a[h]
			d.Dropped = append(d.Dropped, u)
		case !bytes.Equal(d.Empty, a[h]):
			d.Other = append(d.Other, fmt.Sprintf("leaf of empty %v missing, but its value %x is not the empty account's %x", u, a[h], d.Empty))
		default:
			d.Dropped = append(d.Dropped, u)
		}
	}
	if it.Err() != nil {
		return nil, it.Err()
	}
	for h := range missing {
		d.Other = append(d.Other, fmt.Sprintf("leaf %x missing, account not resolved", h))
	}
	return d, nil
}

func holdsNothing(a *database.Account) (bool, error) {
	_, err := a.Main().Get()
	switch {
	case err == nil:
		return false, nil
	case !errors.Is(err, errors.NotFound):
		return false, err
	}
	chains, err := a.Chains().Get()
	if err != nil || len(chains) > 0 {
		return false, err
	}
	pending, err := a.Pending().Get()
	if err != nil || len(pending) > 0 {
		return false, err
	}
	dir, err := a.Directory().Get()
	return err == nil && len(dir) == 0, err
}
