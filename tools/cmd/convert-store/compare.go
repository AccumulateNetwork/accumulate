// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"

	"gitlab.com/accumulatenetwork/accumulate/pkg/database/snapshot"
)

// RecordSet is a snapshot's records: each key's hash, mapped to the key and
// the hash of its value.
type RecordSet map[[32]byte]recordSum

type recordSum struct {
	Key   string
	Value [32]byte
}

// ReadRecordSet reads every record section of the snapshot at path.
func ReadRecordSet(path string) (RecordSet, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	rd, err := snapshot.Open(f)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	set := RecordSet{}
	for i, s := range rd.Sections {
		if s.Type() != snapshot.SectionTypeRecords {
			continue
		}
		r, err := rd.OpenRecords(i)
		if err != nil {
			return nil, fmt.Errorf("open record section %d of %s: %w", i, path, err)
		}
		for {
			e, err := r.Read()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", path, err)
			}
			h := e.Key.Hash()
			if _, dup := set[h]; dup {
				return nil, fmt.Errorf("%s holds %v twice", path, e.Key)
			}
			set[h] = recordSum{Key: e.Key.String(), Value: sha256.Sum256(e.Value)}
		}
	}
	return set, nil
}

// Diff is how two record sets differ.
type Diff struct {
	Records        int // in a
	Missing, Added []string
	Changed        []string
	Allowed        []string // missing records the caller expects to be missing
	Repaired       []string // records the conversion wrote on purpose
}

// Allow moves the missing records whose keys are in keys to Allowed.
func (d *Diff) Allow(keys map[string]bool) {
	d.Missing, d.Allowed = split(d.Missing, keys, d.Allowed)
}

// AllowRepaired moves the added and changed records whose keys are in keys
// to Repaired.
func (d *Diff) AllowRepaired(keys map[string]bool) {
	d.Added, d.Repaired = split(d.Added, keys, d.Repaired)
	d.Changed, d.Repaired = split(d.Changed, keys, d.Repaired)
}

func split(l []string, keys map[string]bool, out []string) (still, moved []string) {
	for _, k := range l {
		if keys[k] {
			out = append(out, k)
		} else {
			still = append(still, k)
		}
	}
	return still, out
}

func (d *Diff) Empty() bool { return len(d.Missing)+len(d.Added)+len(d.Changed) == 0 }

func (d *Diff) String() string {
	s := fmt.Sprintf("  %d records compared: %d missing, %d added, %d changed\n", d.Records, len(d.Missing), len(d.Added), len(d.Changed))
	if len(d.Repaired) > 0 {
		s += fmt.Sprintf("  %d more added or changed as expected: the mark points the conversion repaired, and their heads\n", len(d.Repaired))
	}
	if len(d.Allowed) > 0 {
		s += fmt.Sprintf("  %d more missing as expected: the Url records of the dropped empty accounts\n", len(d.Allowed))
	}
	show := func(name string, l []string) {
		sort.Strings(l)
		for i, k := range l {
			if i == 20 {
				s += fmt.Sprintf("    ... %d more %s\n", len(l)-20, name)
				break
			}
			s += fmt.Sprintf("    %s %s\n", name, k)
		}
	}
	s += shapes("missing", d.Missing)
	s += shapes("changed", d.Changed)
	show("missing", d.Missing)
	show("added", d.Added)
	show("changed", d.Changed)
	return s
}

// CompareRecordSets reports the records of a that b lacks or holds with a
// different value, and the records b holds that a does not.
func CompareRecordSets(a, b RecordSet) *Diff {
	d := &Diff{Records: len(a)}
	for h, ra := range a {
		rb, ok := b[h]
		switch {
		case !ok:
			d.Missing = append(d.Missing, ra.Key)
		case rb.Value != ra.Value:
			d.Changed = append(d.Changed, ra.Key)
		}
	}
	for h, rb := range b {
		if _, ok := a[h]; !ok {
			d.Added = append(d.Added, rb.Key)
		}
	}
	return d
}

var (
	reURL  = regexp.MustCompile(`acc://[^.]+(\.acme)?[^.]*`)
	reHash = regexp.MustCompile(`\b[0-9a-f]{64}\b`)
	reNum  = regexp.MustCompile(`\.[0-9]+\b`)
)

// shapes counts keys by their shape: URLs, hashes and numbers replaced.
func shapes(name string, keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	c := map[string]int{}
	for _, k := range keys {
		k = reURL.ReplaceAllString(k, "U")
		k = reHash.ReplaceAllString(k, "H")
		k = reNum.ReplaceAllString(k, ".N")
		c[k]++
	}
	type kv struct {
		k string
		n int
	}
	var l []kv
	for k, n := range c {
		l = append(l, kv{k, n})
	}
	sort.Slice(l, func(i, j int) bool { return l[i].n > l[j].n })
	s := fmt.Sprintf("    %s by shape:\n", name)
	for i, e := range l {
		if i == 25 {
			break
		}
		s += fmt.Sprintf("      %9d %s\n", e.n, e.k)
	}
	return s
}
