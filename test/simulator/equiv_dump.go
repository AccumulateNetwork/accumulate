// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package simulator

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cometbft/cometbft/libs/log"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/memory"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// With ACC_EQUIV_DUMP=<dir>, the default memory database of each simulator
// writes every committed change set of every node to a file in dir: one line
// per commit with a digest of the sorted writes, the BPT root record, and the
// code, error text and result of every transaction status written. Two builds
// run over the same tests must produce identical files. Call sites are left
// out of status errors because they name source lines.

var equivDumpSeq atomic.Int64

func defaultDbOpener() OpenDatabaseFunc {
	dir := os.Getenv("ACC_EQUIV_DUMP")
	if dir == "" {
		return MemoryDbOpener
	}
	sim := equivDumpSeq.Add(1)
	return func(partition *protocol.PartitionInfo, node int, _ log.Logger) keyvalue.Beginner {
		name := fmt.Sprintf("sim%05d-%s-%d.txt", sim, partition.ID, node)
		return &equivDumpDB{db: memory.New(nil), path: filepath.Join(dir, name)}
	}
}

type equivDumpDB struct {
	db   *memory.Database
	path string
	mu   sync.Mutex
	n    int
}

func (d *equivDumpDB) Begin(prefix *record.Key, writable bool) keyvalue.ChangeSet {
	ro := d.db.Begin(nil, false)
	opts := memory.ChangeSetOptions{Prefix: prefix, Get: ro.Get, ForEach: ro.ForEach}
	if writable {
		opts.Commit = d.commit
	}
	return memory.NewChangeSet(opts)
}

func (d *equivDumpDB) commit(entries map[[32]byte]memory.Entry) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	keys := make([][32]byte, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return bytes.Compare(keys[i][:], keys[j][:]) < 0 })

	var out strings.Builder
	digest := sha256.New()
	for _, k := range keys {
		k := k
		e := entries[k]
		value := e.Value
		if s, ok := equivDumpStatus(e.Key, value); ok {
			fmt.Fprintf(&out, "S %v %s\n", e.Key, s)
			value = []byte(s)
		}
		if e.Key.Len() == 2 && e.Key.Get(0) == "BPT" && e.Key.Get(1) == "Root" {
			fmt.Fprintf(&out, "B %x\n", e.Value)
		}
		digest.Write(k[:])
		if e.Delete {
			digest.Write([]byte{0})
		} else {
			digest.Write([]byte{1})
			h := sha256.Sum256(value)
			digest.Write(h[:])
		}
	}
	d.n++
	line := fmt.Sprintf("C %d n=%d %x\n", d.n, len(keys), digest.Sum(nil))

	f, err := os.OpenFile(d.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(line + out.String())
	if err2 := f.Close(); err == nil {
		err = err2
	}
	if err != nil {
		return err
	}

	w := d.db.Begin(nil, true)
	for _, e := range entries {
		if e.Delete {
			err = w.Delete(e.Key)
		} else {
			err = w.Put(e.Key, e.Value)
		}
		if err != nil {
			return err
		}
	}
	return w.Commit()
}

// equivDumpStatus renders a transaction status without call sites.
func equivDumpStatus(key *record.Key, value []byte) (string, bool) {
	if key.Len() == 0 || key.Get(key.Len()-1) != "Status" || value == nil {
		return "", false
	}
	st := new(protocol.TransactionStatus)
	if st.UnmarshalBinary(value) != nil {
		return "", false
	}
	var errText []string
	for e := st.Error; e != nil; e = e.Cause {
		errText = append(errText, fmt.Sprintf("%v:%q:%x", e.Code, e.Message, []byte(e.Data)))
	}
	st.Error = nil
	rest, err := st.MarshalBinary()
	if err != nil {
		return "", false
	}
	var result []byte
	if st.Result != nil {
		result, _ = st.Result.MarshalBinary()
	}
	return fmt.Sprintf("code=%v err=[%s] result=%x rest=%x", st.Code, strings.Join(errText, " <- "), result, sha256.Sum256(rest)), true
}
