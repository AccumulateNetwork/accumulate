// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

// convert-store converts a partition's LevelDB store (a CometBFT-line node's
// accumulate.db) into a BlockchainDB store (#4655 W2.1).
//
//	convert-store [--work DIR] <leveldb accumulate.db> <new bcdb store> <partition>
//
// A LevelDB store holds only key hashes, and BlockchainDB routes each record
// to its permanent or dynamic layer by the record's key, so keys cannot be
// copied across. Instead the source is collected into a full snapshot -- the
// BPT, every account with all its records, every message -- which carries
// each record's key, and the snapshot is restored into the new store. Restore
// rebuilds the chain indexes and refuses a result whose BPT root differs from
// the source's. Run it on a stopped node's COPY.
package main

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/logging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/bcdb"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/overlay"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

var flag = struct {
	Work          string
	Keep          bool
	MemProfile    string
	Verify        bool
	Sidecar       string
	SidecarFilter string
	Factom        string
}{}

func main() {
	cmd := &cobra.Command{
		Use:   "convert-store <leveldb accumulate.db> <new bcdb store> <partition>",
		Short: "Convert a partition's LevelDB store to a BlockchainDB store (#4655 W2.1)",
		Args:  cobra.ExactArgs(3),
		Run:   run,
	}
	cmd.PersistentFlags().StringVar(&flag.Work, "work", "", "directory for the intermediate snapshot (default: next to the new store)")
	cmd.Flags().StringVar(&flag.MemProfile, "memprofile", "", "write a heap profile at the end of collect")
	cmd.Flags().BoolVar(&flag.Verify, "verify", false, "collect the new store again and compare its records with the source's, one by one")
	cmd.Flags().StringVar(&flag.Sidecar, "sidecar", "", "fold in the mainnet sidecar (#4273): a record the walk from the source's state root needs and the source lacks is read from this LevelDB")
	cmd.Flags().StringVar(&flag.SidecarFilter, "sidecar-filter", "", "a bloom filter of the sidecar's keys, from the sidecar-filter command: a key it rules out is not read from the sidecar")
	cmd.Flags().StringVar(&flag.Factom, "factom", "", "fold in the Factom transactions genesis imported, from the factom-db command: a message a lite data account's chain names and neither the source nor the sidecar holds is read from this LevelDB")
	cmd.Flags().BoolVar(&flag.Keep, "keep-snapshot", false, "keep the intermediate snapshot")
	cmd.AddCommand(coverageCmd, compareCmd, marksCmd, repairCmd, sidecarFilterCmd, factomDBCmd, factomTokensCmd, factomShowCmd)
	if err := cmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func run(_ *cobra.Command, args []string) {
	src, dst, part := args[0], args[1], args[2]
	if _, err := os.Stat(dst); err == nil {
		fatalf("%s exists; the new store must not", dst)
	}
	work := flag.Work
	if work == "" {
		work = filepath.Dir(dst)
	}
	snap := filepath.Join(work, filepath.Base(dst)+".snapshot")

	ml, done, err := newMissingLog(slog.NewTextHandler(os.Stderr, nil), dst+".missing-messages")
	if err != nil {
		fatalf("%v", err)
	}
	slog.SetDefault(slog.New(ml))
	r, err := Convert(src, dst, snap, protocol.PartitionUrl(part))
	missing, derr := done()
	if r != nil {
		r.MissingMessages = missing
	}
	if err == nil {
		err = derr
	}
	if !flag.Keep {
		_ = os.Remove(snap)
	}
	if r != nil {
		fmt.Print(r)
	}
	if err != nil {
		fatalf("%v", err)
	}
}

// Result reports a conversion.
type Result struct {
	Partition       string
	SourceRoot      [32]byte
	ConvertRoot     [32]byte
	SnapshotSize    int64
	Collect         time.Duration
	Restore         time.Duration
	Messages        int
	Verify          *Diff
	BPT             *BPTDiff
	MissingMessages int64
	VerifyTime      time.Duration
	Sidecar         string
	SidecarRecords  int64 // records the walk read from the sidecar
	SidecarRuledOut int64 // sidecar lookups its key filter answered without reading
	Factom          string
	FactomRecords   int64 // records the walk read from the Factom transactions
	Mismatched      int   // messages refused: content does not hash to the hash a chain names
	GenesisImports  int   // not held, named by a lite data account's main-chain entry before genesis
	Marks           *MarkCheck
	Repair          *MarkRepair
	DataIndex       *DataIndexResult
}

func (r *Result) String() string {
	return fmt.Sprintf("partition %s\n  source BPT root    %x\n  converted BPT root %x\n  snapshot %d bytes, %d messages\n  collect %v, restore %v\n",
		r.Partition, r.SourceRoot, r.ConvertRoot, r.SnapshotSize, r.Messages, r.Collect.Round(time.Millisecond), r.Restore.Round(time.Millisecond)) + r.sidecarString() + r.factomString() + r.bptString() + r.repairString() + r.dataIndexString() + r.marksString() + fmt.Sprintf("  entries imported at genesis (the Factom entries) whose transactions mainnet never held: %d\n", r.GenesisImports) + fmt.Sprintf("  other messages named by a chain but not held: %d (listed in the .missing-messages file)\n", r.MissingMessages) + r.verifyString()
}

func (r *Result) dataIndexString() string {
	if r.DataIndex == nil {
		return ""
	}
	return r.DataIndex.String()
}

func (r *Result) repairString() string {
	if r.Repair == nil {
		return ""
	}
	return r.Repair.String()
}

func (r *Result) marksString() string {
	if r.Marks == nil {
		return ""
	}
	return r.Marks.String()
}

func (r *Result) factomString() string {
	if r.Factom == "" {
		return ""
	}
	return fmt.Sprintf("  factom %s: %d records read\n", r.Factom, r.FactomRecords)
}

func (r *Result) sidecarString() string {
	if r.Sidecar == "" {
		return ""
	}
	return fmt.Sprintf("  sidecar %s: %d records read; %d lookups ruled out by its key filter; %d messages refused for not matching their hash\n", r.Sidecar, r.SidecarRecords, r.SidecarRuledOut, r.Mismatched)
}

// emptyAccountHash is the BPT value v1.4.6 gave every account that holds
// nothing (see BPTDiff).
var emptyAccountHash = [32]byte{0xdb, 0x56, 0x11, 0x4e, 0x00, 0xfd, 0xd4, 0xc1, 0xf8, 0x5c, 0x89, 0x2b, 0xf3, 0x5a, 0xc9, 0xa8, 0x92, 0x89, 0xaa, 0xec, 0xb1, 0xeb, 0xd0, 0xa9, 0x6c, 0xde, 0x60, 0x6a, 0x74, 0x8b, 0x5d, 0x71}

func (r *Result) bptString() string {
	if r.BPT == nil {
		return ""
	}
	return r.BPT.String()
}

func (r *Result) verifyString() string {
	if r.Verify == nil {
		return ""
	}
	return fmt.Sprintf("verify (%v):\n%v", r.VerifyTime.Round(time.Millisecond), r.Verify)
}

// Convert collects the LevelDB store at src into the snapshot file snap and
// restores it into a new BlockchainDB store at dst. It fails unless the new
// store's BPT root equals the source's.
func Convert(src, dst, snap string, partition *url.URL) (*Result, error) {
	r := &Result{Partition: partition.String()}

	sdb, err := database.OpenLevelDB(src, logging.Nop{})
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", src, err)
	}
	defer func() { _ = sdb.Close() }()

	// The sidecar lies under the source: the walk reads it only for a record
	// the source lacks. Every record so read is reached from the source's
	// state root; collect checks each message against the hash its chain
	// names, and restore's hash check binds every account's records to its
	// leaf.
	if flag.Sidecar != "" {
		side, err := openSidecar(flag.Sidecar)
		if err != nil {
			return nil, fmt.Errorf("open sidecar %s: %w", flag.Sidecar, err)
		}
		defer func() { _ = side.Close() }()
		if flag.SidecarFilter != "" {
			side.filter, err = loadKeyFilter(flag.SidecarFilter, flag.Sidecar)
			if err != nil {
				return nil, fmt.Errorf("sidecar filter: %w", err)
			}
			slog.Info("Loaded the sidecar key filter", "keys", side.filter.n, "false-positives", side.filter.falsePositive())
		}
		defer func() { r.SidecarRecords, r.SidecarRuledOut = side.hits.Load(), side.ruled.Load() }()
		r.Sidecar = flag.Sidecar
		lsrc, _ := sdb.Store()
		sdb = database.New(overlay.Open(lsrc, side), logging.Nop{})
	}

	// The Factom transactions lie under both, and are bound the same way:
	// collect takes a message only when it hashes to the hash its chain names
	if flag.Factom != "" {
		fdb, err := openSidecar(flag.Factom)
		if err != nil {
			return nil, fmt.Errorf("open factom transactions %s: %w", flag.Factom, err)
		}
		defer func() { _ = fdb.Close() }()
		defer func() { r.FactomRecords = fdb.hits.Load() }()
		r.Factom = flag.Factom
		lsrc, _ := sdb.Store()
		sdb = database.New(overlay.Open(lsrc, fdb), logging.Nop{})
	}

	b := sdb.Begin(false)
	r.SourceRoot, err = b.BPT().GetRootHash()
	b.Discard()
	if err != nil {
		return nil, fmt.Errorf("source BPT root: %w", err)
	}

	f, err := os.Create(snap)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	if flag.MemProfile != "" {
		stop := peakProfiler(flag.MemProfile)
		defer stop()
	}

	start := time.Now()
	var metrics database.CollectMetrics
	slog.Info("Collecting", "source", src, "snapshot", snap)
	_, err = sdb.Collect(f, partition, &database.CollectOptions{Metrics: &metrics, VerifyMessageHash: true, CountGenesisImports: true})
	if err != nil {
		return nil, fmt.Errorf("collect: %w", err)
	}
	r.Collect = time.Since(start)
	slog.Info("Collected", "took", r.Collect, "peak-rss", peakRSS())
	r.Messages = metrics.Messages.Count
	r.Mismatched = metrics.Messages.Mismatched
	r.GenesisImports = metrics.Messages.GenesisImports
	if st, err := f.Stat(); err == nil {
		r.SnapshotSize = st.Size()
	}

	store, err := bcdb.Open(dst)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", dst, err)
	}
	// Restore reads back what it wrote (chain indexes, the hash check) past
	// the store's window, so it reads deep
	ddb := database.New(deepStore{store}, nil)
	defer func() { _ = ddb.Close() }()

	start = time.Now()
	slog.Info("Restoring", "store", dst)
	// Restore recomputes every account's hash from its restored records and
	// checks it against the account's leaf. The leaves of accounts that hold
	// nothing are not restored (the DAG-BFT line keeps none), so the roots
	// differ by those; the trees are compared leaf by leaf below.
	err = database.Restore(ddb, f, &database.RestoreOptions{
		DropLeaf: func(_, h [32]byte) bool { return h == emptyAccountHash },
	})
	if err != nil {
		return nil, fmt.Errorf("restore: %w", err)
	}
	r.Restore = time.Since(start)
	slog.Info("Restored", "took", r.Restore, "peak-rss", peakRSS())

	slog.Info("Repairing mark points")
	r.Repair, err = RepairMarks(ddb)
	if err != nil {
		return r, fmt.Errorf("repair mark points: %w", err)
	}

	// A snapshot carries no indexes, and restore rebuilds only the chains'
	slog.Info("Writing data indexes")
	r.DataIndex, err = WriteDataIndexes(sdb, ddb, partition, flag.Factom != "")
	if err != nil {
		return r, fmt.Errorf("write data indexes: %w", err)
	}

	b = ddb.Begin(false)
	r.ConvertRoot, err = b.BPT().GetRootHash()
	b.Discard()
	if err != nil {
		return nil, fmt.Errorf("converted BPT root: %w", err)
	}
	r.BPT, err = CompareBPT(sdb, ddb)
	if err != nil {
		return r, fmt.Errorf("compare state trees: %w", err)
	}
	if len(r.BPT.Other) > 0 {
		return r, fmt.Errorf("the converted state tree differs from the source's beyond the dropped empty-account leaves")
	}
	if len(r.BPT.Dropped) == 0 && r.ConvertRoot != r.SourceRoot {
		return r, fmt.Errorf("converted BPT root %x differs from the source's %x", r.ConvertRoot, r.SourceRoot)
	}

	slog.Info("Checking mark points")
	r.Marks, err = CheckMarks(ddb)
	if err != nil {
		return r, fmt.Errorf("check mark points: %w", err)
	}
	if len(r.Marks.Broken) > 0 {
		return r, fmt.Errorf("a chain's mark points do not replay to its head")
	}
	if !flag.Verify {
		return r, nil
	}

	// Collect the new store the same way and compare record by record
	vpath := snap + ".verify"
	vf, err := os.Create(vpath)
	if err != nil {
		return r, err
	}
	defer func() { _ = vf.Close(); _ = os.Remove(vpath) }()
	start = time.Now()
	slog.Info("Collecting the converted store", "snapshot", vpath)
	missingQuiet.Store(true)
	_, err = ddb.Collect(vf, partition, &database.CollectOptions{CountGenesisImports: true})
	if err != nil {
		return r, fmt.Errorf("collect the converted store: %w", err)
	}
	setA, err := ReadRecordSet(snap)
	if err != nil {
		return r, err
	}
	setB, err := ReadRecordSet(vpath)
	if err != nil {
		return r, err
	}
	r.Verify = CompareRecordSets(setA, setB)
	// An account dropped from the state tree is not walked by collect, so its
	// Url record, the only record such an account holds, is not collected
	dropped := map[string]bool{}
	for _, u := range r.BPT.Dropped {
		dropped["Account."+u.String()+".Url"] = true
	}
	r.Verify.Allow(dropped)
	r.Verify.AllowRepaired(r.Repair.Keys)
	r.VerifyTime = time.Since(start)
	if !r.Verify.Empty() {
		return r, fmt.Errorf("the converted store's records differ from the source's")
	}
	return r, nil
}

// peakRSS reads the process's peak resident set (VmHWM) from /proc.
func peakRSS() string {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return "?"
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "VmHWM:") {
			return strings.TrimSpace(strings.TrimPrefix(l, "VmHWM:"))
		}
	}
	return "?"
}

// peakProfiler writes a heap profile to path whenever the in-use heap is the
// largest it has seen, sampling every two seconds.
func peakProfiler(path string) func() {
	done := make(chan struct{})
	go func() {
		var peak uint64
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
			}
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			if ms.HeapInuse <= peak {
				continue
			}
			peak = ms.HeapInuse
			if pf, err := os.Create(path); err == nil {
				_ = pprof.WriteHeapProfile(pf)
				_ = pf.Close()
			}
			slog.Info("Heap peak", "inuse", peak>>20, "sys", ms.Sys>>20, "rss", peakRSS())
		}
	}()
	return func() { close(done) }
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "Error: "+format+"\n", args...)
	os.Exit(1)
}
