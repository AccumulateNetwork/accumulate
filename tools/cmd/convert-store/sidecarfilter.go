// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

// The sidecar's tables carry no bloom filter, so every lookup of a key it
// does not hold reads a block from each level: the 37.7M imported entries
// whose transactions no node holds took collection from minutes to nine
// hours. A keyFilter answers "certainly not held" for nearly all of them from
// memory. It is a bloom filter: it never says a key it was built from is
// absent, so with it the sidecar answers exactly as without.
//
// The sidecar's keys are record-key hashes (SHA-256), uniform already, so the
// probes are taken from the key's own bytes.
type keyFilter struct {
	bits     []uint64
	k        uint64
	n        uint64 // keys added
	manifest string // the sidecar's CURRENT, when built
}

const (
	keyFilterMagic = "SCBLOOM1"
	keyFilterBits  = 1 << 33 // 1 GiB: under 0.2% false positives up to 600M keys
	keyFilterK     = 7
)

func newKeyFilter(m uint64, k uint64) *keyFilter {
	return &keyFilter{bits: make([]uint64, m/64), k: k}
}

func (f *keyFilter) probes(key []byte, fn func(i uint64)) {
	m := uint64(len(f.bits)) * 64
	h1 := binary.LittleEndian.Uint64(key[0:8])
	h2 := binary.LittleEndian.Uint64(key[8:16]) | 1
	for i := uint64(0); i < f.k; i++ {
		fn((h1 + i*h2) % m)
	}
}

func (f *keyFilter) add(key []byte) {
	f.n++
	f.probes(key, func(i uint64) { f.bits[i/64] |= 1 << (i % 64) })
}

func (f *keyFilter) mayHold(key []byte) bool {
	ok := true
	f.probes(key, func(i uint64) {
		if f.bits[i/64]&(1<<(i%64)) == 0 {
			ok = false
		}
	})
	return ok
}

// falsePositive estimates the chance that a key not added is reported held.
func (f *keyFilter) falsePositive() float64 {
	m := float64(len(f.bits) * 64)
	return math.Pow(1-math.Exp(-float64(f.k)*float64(f.n)/m), float64(f.k))
}

func (f *keyFilter) write(w io.Writer) error {
	bw := bufio.NewWriterSize(w, 1<<20)
	hdr := []any{[]byte(keyFilterMagic), uint64(len(f.bits) * 64), f.k, f.n, uint64(len(f.manifest)), []byte(f.manifest)}
	for _, v := range hdr {
		if err := binary.Write(bw, binary.LittleEndian, v); err != nil {
			return err
		}
	}
	if err := binary.Write(bw, binary.LittleEndian, f.bits); err != nil {
		return err
	}
	return bw.Flush()
}

func readKeyFilter(r io.Reader) (*keyFilter, error) {
	br := bufio.NewReaderSize(r, 1<<20)
	magic := make([]byte, len(keyFilterMagic))
	if _, err := io.ReadFull(br, magic); err != nil {
		return nil, err
	}
	if string(magic) != keyFilterMagic {
		return nil, fmt.Errorf("not a sidecar key filter")
	}
	var m, k, n, ml uint64
	for _, v := range []*uint64{&m, &k, &n, &ml} {
		if err := binary.Read(br, binary.LittleEndian, v); err != nil {
			return nil, err
		}
	}
	if m == 0 || m%64 != 0 || ml > 256 {
		return nil, fmt.Errorf("malformed sidecar key filter")
	}
	manifest := make([]byte, ml)
	if _, err := io.ReadFull(br, manifest); err != nil {
		return nil, err
	}
	f := newKeyFilter(m, k)
	f.n, f.manifest = n, string(manifest)
	if err := binary.Read(br, binary.LittleEndian, f.bits); err != nil {
		return nil, err
	}
	return f, nil
}

// sidecarManifest is the sidecar's CURRENT: it changes whenever the database
// does, so a filter built from another state is refused.
func sidecarManifest(dir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, "CURRENT"))
	return string(bytes.TrimSpace(b)), err
}

// loadKeyFilter reads the filter at path and checks it was built from the
// sidecar at dir as it is now.
func loadKeyFilter(path, dir string) (*keyFilter, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	f, err := readKeyFilter(file)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	cur, err := sidecarManifest(dir)
	if err != nil {
		return nil, err
	}
	if cur != f.manifest {
		return nil, fmt.Errorf("%s was built from %s at %s; it is now at %s: build the filter again", path, dir, f.manifest, cur)
	}
	return f, nil
}

func buildKeyFilter(dir string, progress func(n uint64)) (*keyFilter, error) {
	manifest, err := sidecarManifest(dir)
	if err != nil {
		return nil, err
	}
	db, err := leveldb.OpenFile(dir, &opt.Options{ReadOnly: true, ErrorIfMissing: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()

	f := newKeyFilter(keyFilterBits, keyFilterK)
	f.manifest = manifest
	it := db.NewIterator(nil, &opt.ReadOptions{DontFillCache: true})
	defer it.Release()
	for it.Next() {
		key := it.Key()
		if len(key) != 32 {
			return nil, fmt.Errorf("sidecar key %x is not a record-key hash", key)
		}
		f.add(key)
		if progress != nil && f.n%10_000_000 == 0 {
			progress(f.n)
		}
	}
	if err := it.Error(); err != nil {
		return nil, err
	}
	return f, nil
}

var sidecarFilterCmd = &cobra.Command{
	Use:   "sidecar-filter <sidecar.db> <filter file>",
	Short: "Build a bloom filter of the sidecar's keys, for --sidecar-filter",
	Args:  cobra.ExactArgs(2),
	Run: func(_ *cobra.Command, args []string) {
		dir, out := args[0], args[1]
		if _, err := os.Stat(out); err == nil {
			fatalf("%s exists", out)
		}
		start := time.Now()
		f, err := buildKeyFilter(dir, func(n uint64) {
			fmt.Fprintf(os.Stderr, "%d keys, %s\n", n, time.Since(start).Round(time.Second))
		})
		if err != nil {
			fatalf("build: %v", err)
		}
		tmp := out + ".tmp"
		file, err := os.Create(tmp)
		if err != nil {
			fatalf("%v", err)
		}
		if err := f.write(file); err != nil {
			fatalf("write %s: %v", tmp, err)
		}
		if err := file.Close(); err != nil {
			fatalf("%v", err)
		}
		if err := os.Rename(tmp, out); err != nil {
			fatalf("%v", err)
		}
		fmt.Printf("%d keys from %s (%s) in %s; estimated false positives %.4f%%\n",
			f.n, dir, f.manifest, time.Since(start).Round(time.Second), 100*f.falsePositive())
	},
}
