// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package simulator

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/cometbft/cometbft/libs/log"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	accumulated "gitlab.com/accumulatenetwork/accumulate/internal/node/daemon"
	"gitlab.com/accumulatenetwork/accumulate/pkg/client/signing"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/memory"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator/consensus"
)

// With ACC_EQUIV_DUMP=<dir>, the default memory database of each simulator
// writes every committed change set of every node to a file in dir: one line
// per commit with a digest of the sorted writes, the BPT root record, and the
// code, error text and result of every transaction status written. Two builds
// run over the same tests must produce identical files. Call sites are left
// out of status errors because they name source lines.

// With ACC_EQUIV_DUMP_VALUES=1 the dump also lists every written key and value.
var equivDumpValues = os.Getenv("ACC_EQUIV_DUMP_VALUES") != ""

// Dump files are named <test function>~<network name>~<n>-<partition>-<node>,
// n counting the simulators built with that test function and network name. A
// process-wide sequence would not do: tests that range over a map (for example
// test/e2e/bad_synthetic_unproven_test.go) run their subtests in a different
// order on each run.
var equivDumpNames = struct {
	sync.Mutex
	seen map[string]int
}{seen: map[string]int{}}

func defaultDbOpener(networkID func() string) OpenDatabaseFunc {
	dir := os.Getenv("ACC_EQUIV_DUMP")
	if dir == "" {
		return MemoryDbOpener
	}
	test := equivDumpTest()
	var once sync.Once
	var prefix string
	return func(partition *protocol.PartitionInfo, node int, _ log.Logger) keyvalue.Beginner {
		once.Do(func() {
			base := equivDumpSafe(test) + "~" + equivDumpSafe(networkID())
			equivDumpNames.Lock()
			equivDumpNames.seen[base]++
			prefix = fmt.Sprintf("%s~%d", base, equivDumpNames.seen[base])
			equivDumpNames.Unlock()
		})
		name := fmt.Sprintf("%s-%s-%d.txt", prefix, partition.ID, node)
		return &equivDumpDB{db: memory.New(nil), path: filepath.Join(dir, name)}
	}
}

// equivDumpTest returns the outermost Test function on the caller's stack.
func equivDumpTest() string {
	name := "none"
	pc := make([]uintptr, 64)
	frames := runtime.CallersFrames(pc[:runtime.Callers(2, pc)])
	for {
		f, more := frames.Next()
		if i := strings.LastIndex(f.Function, ".Test"); i >= 0 {
			name = f.Function[i+1:]
		}
		if !more {
			return name
		}
	}
}

// equivDumpSafe keeps letters, digits and dots and replaces anything else.
func equivDumpSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '.' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return '_'
	}, s)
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
		// raw is what a V line shows: the value, except that status records
		// lose their call sites (source paths and lines) and BPT roots their
		// MaxHeight, as in the digest
		value, raw := e.Value, e.Value
		if s, ok := equivDumpStatus(e.Key, value); ok {
			fmt.Fprintf(&out, "S %v %s\n", e.Key, s)
			value, raw = []byte(s), []byte(s)
		}
		if r, ok := equivDumpBPTRoot(e.Key, value); ok {
			value, raw = r, r
		}
		if equivDumpValues {
			if e.Delete {
				fmt.Fprintf(&out, "V %v delete\n", e.Key)
			} else {
				fmt.Fprintf(&out, "V %v %x\n", e.Key, raw)
			}
		}
		if e.Key.Len() == 2 && e.Key.Get(0) == "BPT" && e.Key.Get(1) == "Root" {
			fmt.Fprintf(&out, "B %x\n", value)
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

// equivDumpBPTRoot drops MaxHeight from a BPT root record (magic c0ffee, then
// field 1 the root hash if the tree is not empty, field 2 MaxHeight). MaxHeight is the deepest the tree
// has ever been. BPT.executePending (pkg/database/bpt/mutate.go) applies the
// pending inserts and deletes in map order, so a block that inserts and deletes
// keys can reach a different depth on each run with the same root hash.
// MaxHeight is not hashed into any root.
func equivDumpBPTRoot(key *record.Key, value []byte) ([]byte, bool) {
	if key.Len() < 2 || key.Get(key.Len()-1) != "Root" || key.Get(key.Len()-2) != "BPT" {
		return nil, false
	}
	if !bytes.HasPrefix(value, []byte{0xc0, 0xff, 0xee}) {
		return nil, false
	}
	head := 3
	if len(value) > head && value[head] == 0x01 {
		head += 1 + 32 // an empty tree has no root hash field
	}
	if len(value) <= head || value[head] != 0x02 {
		return nil, false
	}
	end := head + 1
	for end < len(value) && value[end]&0x80 != 0 {
		end++
	}
	if end >= len(value) {
		return nil, false
	}
	out := append(append([]byte{}, value[:head]...), value[end+1:]...)
	return out, true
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

// Validators stamp the key signatures of block anchors and of messages served
// by the sequencer with the wall clock (crosschain/anchoring.go signTransaction,
// api/v3/sequencer.go). The stamp is part of the message hash, so every run
// commits different anchor messages. With ACC_EQUIV_DUMP, equivDispatcher
// re-signs those signatures with timestamp 1 before they leave the node, the
// value the executor already uses for synthetic messages (block_begin.go
// signTransaction).

type equivDispatcher struct {
	execute.Dispatcher
	keys map[[32]byte]ed25519.PrivateKey
}

func equivWrapDispatcher(network *accumulated.NetworkInit, d execute.Dispatcher) execute.Dispatcher {
	if os.Getenv("ACC_EQUIV_DUMP") == "" {
		return d
	}
	keys := map[[32]byte]ed25519.PrivateKey{}
	add := func(bvn *accumulated.BvnInit) {
		if bvn == nil {
			return
		}
		for _, n := range bvn.Nodes {
			if len(n.PrivValKey) == ed25519.PrivateKeySize {
				keys[[32]byte(n.PrivValKey[32:])] = ed25519.PrivateKey(n.PrivValKey)
			}
		}
	}
	for _, bvn := range network.Bvns {
		add(bvn)
	}
	add(network.Bsn)
	return &equivDispatcher{Dispatcher: d, keys: keys}
}

func (d *equivDispatcher) Submit(ctx context.Context, dest *url.URL, env *messaging.Envelope) error {
	env = env.Copy()
	for _, msg := range env.Messages {
		switch m := msg.(type) {
		case *messaging.BlockAnchor:
			if m.Anchor != nil {
				m.Signature = d.restamp(m.Signature, m.Anchor)
			}
		case *messaging.SyntheticMessage:
			if m.Message != nil {
				m.Signature = d.restamp(m.Signature, m.Message)
			}
		case *messaging.BadSyntheticMessage:
			if m.Message != nil {
				m.Signature = d.restamp(m.Signature, m.Message)
			}
		}
	}
	return d.Dispatcher.Submit(ctx, dest, env)
}

// restamp re-signs a validator ED25519 signature of signed with timestamp 1.
// Anything else is returned unchanged.
func (d *equivDispatcher) restamp(sig protocol.KeySignature, signed protocol.Signable) protocol.KeySignature {
	ed, ok := sig.(*protocol.ED25519Signature)
	if !ok || ed.Timestamp == 1 || len(ed.Memo) > 0 || len(ed.Data) > 0 || ed.Vote != 0 || len(ed.PublicKey) != ed25519.PublicKeySize {
		return sig
	}
	key, ok := d.keys[[32]byte(ed.PublicKey)]
	if !ok || !ed.Verify(nil, signed) {
		return sig
	}
	h := signed.Hash()
	out, err := new(signing.Builder).
		SetType(protocol.SignatureTypeED25519).
		SetPrivateKey(key).
		SetUrl(ed.Signer).
		SetVersion(ed.SignerVersion).
		SetTimestamp(1).
		Sign(h[:])
	if err != nil {
		return sig
	}
	ks, ok := out.(protocol.KeySignature)
	if !ok {
		return sig
	}
	return ks
}

// Background tasks started by a block (crosschain Conductor anchoring and
// healing, run through BackgroundTaskLauncher) submit while the hub is still
// delivering that block, so whether a message reaches another partition in the
// same step or the next depends on goroutine scheduling. With ACC_EQUIV_DUMP,
// dispatchers hold what is submitted until the step has flushed its tasks.

type equivHeld struct {
	mu   sync.Mutex
	list []*consensus.Dispatcher
}

func (f *simFactory) getEquivHeld() *equivHeld {
	if f.equivHeld == nil && os.Getenv("ACC_EQUIV_DUMP") != "" {
		f.equivHeld = new(equivHeld)
	}
	return f.equivHeld
}

func (h *equivHeld) add(d *consensus.Dispatcher) {
	d.Hold()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.list = append(h.list, d)
}

func (h *equivHeld) release() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, d := range h.list {
		d.Release()
	}
}
