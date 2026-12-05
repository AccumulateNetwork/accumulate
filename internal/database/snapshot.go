// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package database

//AI: This file implements the logic for collecting and restoring database
//AI: snapshots in Accumulate. It defines options and metrics for snapshot
//AI: operations, and provides functions for collecting all account and message
//AI: data into a portable, restorable file. Special attention is given to
//AI: batching, memory usage, and the creation of fast-lookup indices.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"gitlab.com/accumulatenetwork/accumulate/exp/ioutil"
	"gitlab.com/accumulatenetwork/accumulate/internal/database/smt/storage"
	"gitlab.com/accumulatenetwork/accumulate/internal/logging"
	"gitlab.com/accumulatenetwork/accumulate/internal/util/indexing"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/snapshot"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/values"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/merkle"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// AI: CollectOptions defines configuration for snapshot collection, including
// AI: which records to include, whether to build a fast-lookup index, and hooks
// AI: for filtering or metrics.
type CollectOptions struct {
	BuildIndex     bool
	Predicate      func(database.Record) (bool, error)
	DidWriteHeader func(*snapshot.Writer) error
	KeepMessage    func(messaging.Message) (bool, error)

	// When processing a message chain, don't try to follow a message's links to
	// other messages (e.g. a signature's link to a transaction).
	SkipMessageRefs bool

	// Refuse a message whose content does not hash to the hash it was
	// reached by, as if it were absent. A store whose records were merged in
	// from elsewhere (the mainnet sidecar, #4655) sets this, so every merged
	// message is bound to the chain entry that names it.
	VerifyMessageHash bool

	// Count a message that is not held, named by a lite data account's
	// main-chain entry before the partition's genesis entry, as a genesis
	// import in [CollectMetrics].Messages.GenesisImports, instead of logging
	// it as missing. Mainnet's genesis imported whole chains: the Factom
	// entries, whose transactions mainnet has never held (#4656), and an
	// earlier network's history, which it does hold. Every entry is still
	// looked up; only the account of what is not found changes.
	CountGenesisImports bool

	Metrics *CollectMetrics

	// The partition's genesis entry (its ledger's first main-chain entry),
	// when CountGenesisImports is set and the ledger has one
	genesis *[32]byte
}

// AI: CollectMetrics tracks metrics about the snapshot collection process, such
// AI: as the number of messages processed.
type CollectMetrics struct {
	Messages struct {
		Count      int
		Collecting int
		Mismatched int // refused by VerifyMessageHash

		// Messages not held, named by a lite data account's main-chain
		// entry before genesis (CountGenesisImports)
		GenesisImports int
	}
}

// Collect collects a snapshot of the database.
//
// Collect is a wrapper around [Batch.Collect].
// AI: Database.Collect is a high-level entry point for snapshot collection. It
// AI: creates a read-only batch and delegates to Batch.Collect, ensuring the
// AI: batch is always discarded to avoid memory leaks.
func (db *Database) Collect(file io.WriteSeeker, partition *url.URL, opts *CollectOptions) (*snapshot.Writer, error) {
	batch := db.Begin(false)
	defer batch.Discard()
	return batch.collect(file, partition, opts, db.Begin)
}

// collectBatchAccounts and collectBatchMessages are how many accounts and
// messages a collect reads in one batch when it can begin batches of its own
// (Database.Collect). A batch caches every record it loads until it is
// discarded, so one batch for the whole collect holds the whole store in
// memory: 21 GB for mainnet's Directory, more than 48 GB for Cyclops (#4655).
const (
	collectBatchAccounts = 1_000
	collectBatchMessages = 10_000
)

// batchRenewer hands out a batch to read through, replacing it with a fresh
// root batch every n uses. With no way to begin one, it hands out the
// collect's own batch.
type batchRenewer struct {
	own   *Batch
	begin func(bool) *Batch
	n     int
	cur   *Batch
	used  int
}

func (r *batchRenewer) get() *Batch {
	if r.begin == nil {
		return r.own
	}
	if r.cur == nil || r.used >= r.n {
		r.discard()
		r.cur = r.begin(false)
	}
	r.used++
	return r.cur
}

func (r *batchRenewer) discard() {
	if r.cur != nil {
		r.cur.Discard()
		r.cur, r.used = nil, 0
	}
}

// Collect collects a snapshot of the database.
//
// WARNING: If the batch is nested (if it is not a root batch), Collect may
// cause excessive memory consumption until the root batch is discarded.
// AI: Always prefer root batches for large snapshots.
func (batch *Batch) Collect(file io.WriteSeeker, partition *url.URL, opts *CollectOptions) (*snapshot.Writer, error) {
	return batch.collect(file, partition, opts, nil)
}

// collect collects a snapshot. With begin, it reads accounts and messages in
// root batches of its own, so its memory is bounded by a batch's worth of
// records rather than the store.
func (batch *Batch) collect(file io.WriteSeeker, partition *url.URL, opts *CollectOptions, begin func(bool) *Batch) (*snapshot.Writer, error) {
	//AI: Ensure options are always non-nil for downstream logic.
	if opts == nil {
		opts = new(CollectOptions)
	}
	if opts.CountGenesisImports {
		// Work on a copy: the genesis entry belongs to this collection
		o := *opts
		opts = &o
		h, err := batch.Account(partition.JoinPath(protocol.Ledger)).MainChain().Entry(0)
		switch {
		case err == nil:
			opts.genesis = (*[32]byte)(h)
		case !errors.Is(err, errors.NotFound):
			return nil, errors.UnknownError.WithFormat("load the genesis entry: %w", err)
		}
	}

	//AI: Log the start of the snapshot collection process.
	slog.Info("Starting snapshot file creation")

	// Start the snapshot
	//AI: Create the snapshot writer, which manages the output file format.
	w, err := snapshot.Create(file)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("open snapshot: %w", err)
	}
	//AI: Log after creating the snapshot writer.
	slog.Info("Created snapshot writer")

	// Write the header
	//AI: Log before writing the snapshot header.
	slog.Info("Writing snapshot header")
	//AI: Write the snapshot file header, including the BPT root hash and partition
	//AI: ledger.
	err = batch.writeSnapshotHeader(w, partition, opts)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	//AI: Log after writing the snapshot header.
	slog.Info("Wrote snapshot header")

	//AI: Optional hook for custom logic after writing the header but before
	//AI: collecting records.
	if opts.DidWriteHeader != nil {
		//AI: Log before calling DidWriteHeader.
		slog.Info("Calling DidWriteHeader hook")
		err = opts.DidWriteHeader(w)
		if err != nil {
			return nil, errors.UnknownError.Wrap(err)
		}
		//AI: Log after calling DidWriteHeader.
		slog.Info("DidWriteHeader hook complete")
	}

	// Collect the BPT
	//AI: Log before collecting the BPT.
	slog.Info("Collecting BPT")
	//AI: Collect and write the BPT (Binary Patricia Tree), which is the
	//AI: database's root hash structure.
	err = batch.collectBPT(w, opts)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	//AI: Log before creating a temporary directory for intermediate files.
	slog.Info("Creating temporary directory for snapshot construction")
	//AI: Create a temporary directory for storing intermediate index/hash files
	//AI: during snapshot construction. This is cleaned up at the end.
	dir, err := os.MkdirTemp("", "accumulate-snapshot-*")
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	//AI: Log after creating the temporary directory.
	slog.Info("Created temporary directory", "dir", dir)

	defer func() {
		err := os.RemoveAll(dir)
		if err != nil {
			slog.Error("Failed to remove temp directory", "dir", dir, "error", err)
		}
	}()

	//AI: Open a hash bucket for tracking the hashes of all records/messages
	//AI: collected.
	hashes, err := indexing.OpenBucket(filepath.Join(dir, "hash"), 0, true)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	defer func() { _ = hashes.Close() }()

	var index *indexing.Bucket
	//AI: If BuildIndex is true, create an index bucket to build a fast-lookup
	//AI: index for the snapshot. This enables random access to records in the
	//AI: snapshot file.
	if opts.BuildIndex {
		index, err = indexing.OpenBucket(filepath.Join(dir, "index"), indexDataSize, true)
		if err != nil {
			return nil, errors.UnknownError.Wrap(err)
		}
		defer func() { _ = index.Close() }()
	}

	// Collect accounts
	//AI: Collect and write all account records to the snapshot file, optionally
	//AI: recording their locations in the index.
	err = batch.collectAccounts(w, index, hashes, opts, begin)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	// Collect messages
	//AI: Collect and write all message records (transactions, signatures, etc.)
	//AI: to the snapshot file, optionally recording their locations in the index.
	err = batch.collectMessages(w, index, hashes, opts, begin)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	// Write the record index
	//AI: Write the constructed index (if any) to the snapshot file. This allows
	//AI: fast lookups during restore or analysis.
	err = writeSnapshotIndex(w, index, opts)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("write index: %w", err)
	}

	return w, nil
}

// AI: writeSnapshotHeader writes metadata to the snapshot file, including the
// AI: BPT root hash and partition ledger if available.
func (batch *Batch) writeSnapshotHeader(w *snapshot.Writer, partition *url.URL, _ *CollectOptions) error {
	header := new(snapshot.Header)

	// Load the BPT root hash
	var err error
	header.RootHash, err = batch.GetBptRootHash()
	if err != nil {
		return errors.UnknownError.WithFormat("get root hash: %w", err)
	}

	// Load the ledger
	if partition != nil {
		err = batch.Account(partition.JoinPath(protocol.Ledger)).Main().GetAs(&header.SystemLedger)
		if err != nil {
			return errors.UnknownError.WithFormat("load system ledger: %w", err)
		}
	}

	// Write the header
	err = w.WriteHeader(header)
	if err != nil {
		return errors.UnknownError.WithFormat("write header: %w", err)
	}

	return nil
}

// AI: collectAccounts iterates over all accounts in the database, applies any
// AI: filtering, and writes their records to the snapshot, updating the index
// AI: if enabled.
func (batch *Batch) collectAccounts(w *snapshot.Writer, index, hashes *indexing.Bucket, opts *CollectOptions, begin func(bool) *Batch) error {
	rb := &batchRenewer{own: batch, begin: begin, n: collectBatchAccounts}
	defer rb.discard()
	msgs := &batchRenewer{own: batch, begin: begin, n: collectBatchMessages}
	defer msgs.discard()

	// Open a records section
	records, err := w.OpenRecords()
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	// Iterate over the BPT and collect accounts
	it := batch.IterateAccounts()
	copts := collectOptions(index, opts)
	for it.Next() {
		account := it.Value()

		// Check if the caller wants to skip this account
		if opts.Predicate != nil {
			ok, err := opts.Predicate(account)
			if err != nil {
				return errors.UnknownError.Wrap(err)
			}
			if !ok {
				continue
			}
		}

		// Collect the account's records, read through a batch that is
		// renewed, not the iterating one
		account = rb.get().Account(account.Url())
		err = records.Collect(account, copts)
		if err != nil {
			return errors.UnknownError.WithFormat("collect %v: %w", account.Url(), err)
		}

		// Collect message hashes from all the message chains
		err = collectMessageHashesVia(account, hashes, opts, msgs)
		if err != nil {
			return errors.UnknownError.WithFormat("collect %v message hashes: %w", account.Url(), err)
		}
	}
	if it.Err() != nil {
		return errors.UnknownError.Wrap(it.Err())
	}

	err = records.Close()
	return errors.UnknownError.Wrap(err)
}

func (batch *Batch) collectMessages(w *snapshot.Writer, index, hashes *indexing.Bucket, opts *CollectOptions, begin func(bool) *Batch) error {
	rb := &batchRenewer{own: batch, begin: begin, n: collectBatchMessages}
	defer rb.discard()

	// Open a records section
	records, err := w.OpenRecords()
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	copts := collectOptions(index, opts)

	for i := 0; i < indexing.BucketCount; i++ {
		hashes, err := hashes.Read(byte(i))
		if err != nil {
			return errors.UnknownError.Wrap(err)
		}

		sort.Slice(hashes, func(i, j int) bool {
			return bytes.Compare(hashes[i].Hash[:], hashes[j].Hash[:]) < 0
		})

		for i, hash := range hashes {
			// Skip duplicates
			if i > 0 && hash.Hash == hashes[i-1].Hash {
				continue
			}

			if opts.Metrics != nil {
				opts.Metrics.Messages.Collecting++
			}

			// Check if the caller wants to skip this message
			b := rb.get()
			message := b.newMessage(messageKey{Hash: hash.Hash})
			if opts.Predicate != nil {
				ok, err := opts.Predicate(message)
				if err != nil {
					return errors.UnknownError.Wrap(err)
				}
				if !ok {
					continue
				}
			}

			// This may be a duplicate check, but better safe than sorry
			if opts.KeepMessage != nil {
				msg, err := message.Main().Get()
				if err != nil {
					slog.Error("Failed to collect message", "hash", logging.AsHex(hash.Hash), "error", err)
				} else {
					ok, err := opts.KeepMessage(msg)
					if err != nil {
						return errors.UnknownError.Wrap(err)
					}
					if !ok {
						continue
					}
				}
			}

			// Collect the message's records
			err = records.Collect(message, copts)
			if err != nil {
				return errors.UnknownError.WithFormat("collect %x: %w", hash, err)
			}

			// Collect the transaction's records. Executor v2 only uses the
			// transaction status, but transactions and signatures from v1 are still
			// stored here, so they should be collected.
			err = records.Collect(b.newTransaction(transactionKey{Hash: hash.Hash}), copts)
			if err != nil {
				return errors.UnknownError.WithFormat("collect %x status: %w", hash, err)
			}
		}
	}

	err = records.Close()
	return errors.UnknownError.Wrap(err)
}

// AI: collectBPT writes the Binary Patricia Tree (BPT) section of the snapshot.
// AI: It iterates over the BPT and writes all key/value pairs to the snapshot.
// AI: Filtering can be applied via the Predicate option.
// AI: This function also counts and reports the distribution of account types in the BPT.
// AI: Additionally, it writes all URLs in the BPT to a separate file with the ".urls" extension.
func (batch *Batch) collectBPT(w *snapshot.Writer, opts *CollectOptions) error {
	// AI: Optionally skip writing the BPT if the Predicate filter excludes it.
	// AI: The Predicate can be used to filter out the BPT from the snapshot.
	// AI: No new batch is created here.
	// Check if the caller wants to skip the BPT
	if opts.Predicate != nil {
		ok, err := opts.Predicate(batch.BPT())
		if err != nil {
			return errors.UnknownError.Wrap(err)
		}
		if !ok {
			return nil
		}
	}

	// AI: Open a raw section in the snapshot for writing BPT data.
	wr, err := w.OpenRaw(snapshot.SectionTypeBPT)
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	// AI: Initialize counters for tracking account types in the BPT.
	accountTypeCounters := make(map[protocol.AccountType]int)
	unresolvedKeys := 0
	totalEntries := 0

	// AI: Record start time for estimating completion time
	startTime := time.Now()

	// AI: Optionally create a file for writing URLs (only if SNAPSHOT_URLS_PATH is set)
	var urlsFile *os.File
	var urlsFilePath string
	if urlsFileName := os.Getenv("SNAPSHOT_URLS_PATH"); urlsFileName != "" {
		cwd, err := os.Getwd()
		if err == nil {
			urlsFilePath = filepath.Join(cwd, urlsFileName)
			urlsFile, err = os.Create(urlsFilePath)
			if err != nil {
				slog.Warn("Failed to create URLs file", "error", err)
			} else {
				defer urlsFile.Close()
				// Write header with aligned columns
				fmt.Fprintf(urlsFile, "%-25s %s\n", "# ACCOUNT TYPE", "URL")
				fmt.Fprintf(urlsFile, "%s\n", strings.Repeat("-", 80))
				slog.Info("Writing URLs to file", "path", urlsFilePath)
			}
		}
	}

	// AI: Iterate over all BPT entries in batches of 1000 and write each key/value
	// AI: to the snapshot.
	// Iterate over the BPT and collect hashes
	it := batch.BPT().Iterate(1000)
	cnt := 0
	// AI: Track the current key hash for progress estimation
	var currentHash [32]byte
	for it.Next() {
		for _, entry := range it.Value() {
			// AI: Get the key hash for progress estimation
			// Get the hash directly from the key
			kh := entry.Key.Hash()

			// AI: Store the current hash for progress estimation
			copy(currentHash[:], kh[:])

			key := batch.resolveAccountKey(entry.Key)
			err = wr.WriteValue(&snapshot.RecordEntry{
				Key:   key,
				Value: entry.Value[:],
			})
			if err != nil {
				slog.Error("Failed to write BPT entry", "count", cnt)
				return errors.UnknownError.Wrap(err)
			}
			cnt++
			totalEntries++

			// AI: Count account types in the BPT
			if _, ok := key.Get(0).(record.KeyHash); ok {
				// This is an unresolved key
				unresolvedKeys++
			} else if key.Get(0) == "Account" && key.Len() >= 2 {
				if u, ok := key.Get(1).(*url.URL); ok {
					// AI: Try to get the account type
					account, err := batch.Account(u).Main().Get()
					if err != nil {
						// AI: Report errors when account retrieval fails
						slog.Error("Failed to get account", "url", u, "error", err)
						// AI: Write unresolved URL to file with aligned columns (if file is open)
						if urlsFile != nil {
							fmt.Fprintf(urlsFile, "%-25s %s\n", "Unresolved", u)
						}
					} else if account != nil {
						// AI: Count this account type
						accountTypeCounters[account.Type()]++
						// AI: Write account type and URL to file with aligned columns (if file is open)
						if urlsFile != nil {
							fmt.Fprintf(urlsFile, "%-25s %s\n", account.Type(), u)
						}
					}
				}
			} else {
				// AI: Count unresolved keys separately
				unresolvedKeys++
			}

			//AI: Log progress every 1000 entries to monitor BPT collection.
			if cnt%1000 == 0 {
				// AI: Estimate progress based on key hash position
				progress := estimateBPTProgress(currentHash)
				// AI: Estimate total entries based on progress and current count
				estimatedTotal := int64(float64(cnt) / progress)

				// AI: Calculate elapsed time and estimate remaining time
				elapsedTime := time.Since(startTime)
				estimatedTotalTime := time.Duration(float64(elapsedTime) / progress)
				estimatedRemainingTime := estimatedTotalTime - elapsedTime
				estimatedCompletionTime := time.Now().Add(estimatedRemainingTime)

				slog.Info("Collecting BPT progress", "count", humanize.Comma(int64(cnt)), "progress_pct", fmt.Sprintf("%.2f%%", progress*100), "est_total", humanize.Comma(estimatedTotal))
				slog.Info("BPT collection timing", "elapsed", elapsedTime.Round(time.Second), "est_remaining", estimatedRemainingTime.Round(time.Second), "est_completion", estimatedCompletionTime.Format("15:04:05"))
				// AI: Sort account types for consistent output
				types := make([]protocol.AccountType, 0, len(accountTypeCounters))
				for t := range accountTypeCounters {
					types = append(types, t)
				}
				sort.Slice(types, func(i, j int) bool {
					return types[i] < types[j]
				})
				// AI: Print counts for each account type with estimates of final counts
				for _, t := range types {
					count := accountTypeCounters[t]
					percent := float64(count) / float64(totalEntries) * 100
					// Estimate final count for this account type
					estimatedFinalCount := int64(float64(count) / progress)
					slog.Info("Account type progress", "type", t.String(), "count", humanize.Comma(int64(count)), "percent", fmt.Sprintf("%.2f%%", percent), "est_final", humanize.Comma(estimatedFinalCount))
				}

			}
		}
	}
	if it.Err() != nil {
		return errors.UnknownError.Wrap(it.Err())
	}
	// AI: Calculate total elapsed time
	totalElapsedTime := time.Since(startTime)
	slog.Info("Collected BPT", "count", humanize.Comma(int64(cnt)), "total_time", totalElapsedTime.Round(time.Second))

	// AI: Print account type distribution report
	slog.Info("BPT Account Type Distribution")

	// AI: Sort account types for consistent output
	types := make([]protocol.AccountType, 0, len(accountTypeCounters))
	for t := range accountTypeCounters {
		types = append(types, t)
	}
	sort.Slice(types, func(i, j int) bool {
		return types[i].String() < types[j].String()
	})

	// AI: Calculate the final progress for accurate estimates
	finalProgress := estimateBPTProgress(currentHash)

	// AI: Print counts for each account type with estimates of final counts
	for _, t := range types {
		count := accountTypeCounters[t]
		percent := float64(count) / float64(totalEntries) * 100
		// Estimate final count for this account type
		estimatedFinalCount := int64(float64(count) / finalProgress)
		slog.Info("Account type progress", "type", t.String(), "count", humanize.Comma(int64(count)), "percent", fmt.Sprintf("%.2f%%", percent), "est_final", humanize.Comma(estimatedFinalCount))
	}

	// AI: Print URL file summary (only if file was created)
	if urlsFilePath != "" {
		slog.Info("URLs written to file", "path", urlsFilePath)
	}

	// AI: Print unresolved count with estimate of final count
	if unresolvedKeys > 0 {
		percent := float64(unresolvedKeys) / float64(totalEntries) * 100
		// Estimate final count for unresolved keys
		estimatedFinalUnresolved := int64(float64(unresolvedKeys) / finalProgress)
		slog.Info("Unresolved keys", "count", humanize.Comma(int64(unresolvedKeys)), "percent", fmt.Sprintf("%.2f%%", percent), "est_final", humanize.Comma(estimatedFinalUnresolved))
	}

	// AI: Close the BPT section writer and return any errors.
	err = wr.Close()
	return errors.UnknownError.Wrap(err)
}

// AI: estimateBPTProgress calculates the approximate progress through the BPT
// AI: based on the current key hash value. BPT keys are distributed from
// AI: 0xFFFFFFFF... to 0x00000000..., so we can estimate progress by
// AI: comparing the high order 6 bytes of the current key to 0xFFFFFFFFFFFF.
func estimateBPTProgress(currentHash [32]byte) float64 {
	// Use only the high order 6 bytes for efficiency
	var value uint64

	// Convert the first 6 bytes to a uint64
	for i := 0; i < 6; i++ {
		value = (value << 8) | uint64(currentHash[i])
	}

	// Calculate progress as (max - current) / max
	// The maximum possible value for 6 bytes is 0xFFFFFFFFFFFF
	const maxValue = 0xFFFFFFFFFFFF
	progress := float64(maxValue-value) / float64(maxValue)

	// Ensure progress is between 0.001 and 1 (avoid division by zero later)
	if progress < 0.001 {
		progress = 0.001
	} else if progress > 1 {
		progress = 1
	}

	return progress
}

type RestoreOptions struct {
	BatchRecordLimit int
	SkipHashCheck    bool

	// DropLeaf, if set, lets the hash check pass over a snapshot BPT leaf
	// that no restored account accounts for, when DropLeaf returns true for
	// it. A conversion to the DAG-BFT line sets it to pass over the leaves
	// of accounts that hold nothing, which that line does not keep (#4437).
	// The restored root then differs from the snapshot's and is not checked;
	// the caller must compare the trees itself.
	DropLeaf func(keyHash, hash [32]byte) bool

	Predicate func(*snapshot.RecordEntry) (bool, error) //, func() (database.Value, error)

	Metrics *RestoreMetrics
}

type RestoreMetrics struct {
	Records struct {
		Restoring int
	}
}

// postRestorer is used by records that need to execute some logic after being
// restore.
type postRestorer interface {
	postRestore() error
}

func Restore(db Beginner, file ioutil.SectionReader, opts *RestoreOptions) error {
	if opts == nil {
		opts = new(RestoreOptions)
	}
	if opts.BatchRecordLimit == 0 {
		opts.BatchRecordLimit = 50_000
	}

	rd, err := snapshot.Open(file)
	if err != nil {
		return errors.UnknownError.WithFormat("open snapshot: %w", err)
	}

	hashes, err := readBptSnapshot(rd, opts)
	if err != nil {
		return errors.UnknownError.WithFormat("load hashes: %w", err)
	}

	// An earlier restore's RestoredAt records are cleared before any record of
	// this one can commit: a kill between this restore's commits would leave
	// them standing over its replacement data.
	err = clearRestoredCounts(db)
	if err != nil {
		return errors.UnknownError.WithFormat("clear the earlier restored counts: %w", err)
	}

	batch := db.Begin(true)

	// Wrap this in a function so it uses the latest value of the variable
	defer func() { batch.Discard() }()

	var count int
	for i, s := range rd.Sections {
		if s.Type() != snapshot.SectionTypeRecords {
			continue
		}

		rd, err := rd.OpenRecords(i)
		if err != nil {
			return errors.UnknownError.WithFormat("open record section (%d): %w", i, err)
		}

		for {
			// Update the BPT, commit, and recreate the batch after every N
			// records
			if opts.BatchRecordLimit != 0 && count > 0 && count%opts.BatchRecordLimit == 0 {
				err = batch.UpdateBPT()
				if err != nil {
					return errors.UnknownError.WithFormat("update BPT: %w", err)
				}
				err = batch.Commit()
				if err != nil {
					return errors.UnknownError.WithFormat("commit changes: %w", err)
				}
				batch = db.Begin(true)
			}
			count++

			entry, err := rd.Read()
			if err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				return errors.UnknownError.WithFormat("read next record: %w", err)
			}

			if opts.Metrics != nil {
				opts.Metrics.Records.Restoring = count
			}

			if opts.Predicate != nil {
				ok, err := opts.Predicate(entry)
				if err != nil {
					return errors.UnknownError.Wrap(err)
				}
				if !ok {
					continue
				}
			}

			v, err := values.Resolve[database.Value](batch, entry.Key)
			if err != nil {
				return errors.UnknownError.WithFormat("resolve %v: %w", entry.Key, err)
			}

			err = v.LoadBytes(entry.Value, true)
			if err != nil {
				return errors.UnknownError.WithFormat("restore %v: %w", entry.Key, err)
			}

			if v, ok := v.(postRestorer); ok {
				err = v.postRestore()
				if err != nil {
					return errors.UnknownError.WithFormat("restore %v: %w", entry.Key, err)
				}
			}
		}
	}

	// A snapshot carries a chain's entries but not its hash index (an index
	// record), and IndexOf is how the executor asks whether a Directory anchor
	// or a proven hash is on a chain. Rebuild every chain's index from its
	// entries, or a restored node answers "no" where its peers answer "yes".
	// Force the BPT to update
	err = batch.UpdateBPT()
	if err != nil {
		return errors.UnknownError.WithFormat("update BPT: %w", err)
	}

	err = batch.Commit()
	if err != nil {
		return errors.UnknownError.WithFormat("commit changes: %w", err)
	}

	// Walks the BPT, so after it is built.
	err = rebuildChainIndexes(db)
	if err != nil {
		return errors.UnknownError.WithFormat("rebuild chain indexes: %w", err)
	}

	if opts.SkipHashCheck {
		return recordRestoredCountsOf(db)
	}

	// We can't check an account's hash until its records are written
	batch = db.Begin(false)
	rb := &batchRenewer{own: batch, begin: db.Begin, n: collectBatchAccounts}
	defer rb.discard()
	it := batch.IterateAccounts()
	for it.Next() {
		account := rb.get().Account(it.Value().Url())

		hash, err := account.Hash()
		if err != nil {
			return errors.UnknownError.WithFormat("calculate account hash: %w", err)
		}
		kh := account.Key().Hash()
		if hashes[kh] != hash {
			return errors.InvalidRecord.WithFormat("account %v hash does not match", account.Url())
		}
		delete(hashes, kh)
	}
	if it.Err() != nil {
		return errors.UnknownError.Wrap(it.Err())
	}

	// If hashes is not empty at this point it means the snapshot's BPT has an
	// entry that is not present in the newly created BPT, which will cause the
	// root hash to differ. This likely means some account has not been
	// restored.
	var dropped int
	for kh, h := range hashes {
		if opts.DropLeaf != nil && opts.DropLeaf(kh, h) {
			dropped++
			continue
		}
		u, err := batch.getAccountUrl(record.NewKey(storage.Key(kh)))
		switch {
		case err == nil:
			return errors.InvalidRecord.WithFormat("missing BPT entry for %v", u)
		case errors.Is(err, errors.NotFound):
			return errors.InvalidRecord.WithFormat("missing BPT entry for %x", kh)
		default:
			return errors.UnknownError.Wrap(err)
		}
	}

	// We can't revert the changes at this point (depending on the batch record
	// limit) so we might as well do this after committing
	rh, err := batch.GetBptRootHash()
	if err != nil {
		return errors.UnknownError.WithFormat("get root hash: %w", err)
	}
	if dropped == 0 && rd.Header.RootHash != rh {
		return errors.InvalidRecord.WithFormat("root hash does not match")
	}
	return recordRestoredCountsOf(db)
}

func recordRestoredCountsOf(db Beginner) error {
	err := recordRestoredCounts(db)
	if err != nil {
		return errors.UnknownError.WithFormat("record the restored counts: %w", err)
	}
	return nil
}

func readBptSnapshot(snap *snapshot.Reader, opts *RestoreOptions) (map[[32]byte][32]byte, error) {
	if opts.SkipHashCheck {
		return nil, nil
	}

	bpt, err := snap.OpenBPT(-1)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	hashes := map[[32]byte][32]byte{}
	for {
		r, err := bpt.Read()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, errors.UnknownError.Wrap(err)
		}

		hashes[r.Key.Hash()] = *(*[32]byte)(r.Value)
	}
	return hashes, nil
}

func collectMessageHashes(a *Account, hashes *indexing.Bucket, opts *CollectOptions) error {
	return collectMessageHashesVia(a, hashes, opts, nil)
}

// collectMessageHashesVia is collectMessageHashes reading each message
// through rb, when it is given: a batch caches every message it reads, found
// or not, and one account's chains can name tens of millions (#4655).
func collectMessageHashesVia(a *Account, hashes *indexing.Bucket, opts *CollectOptions, rb *batchRenewer) error {
	// #4146 local deliveries live on NO chain — that is their design — but
	// their bodies must still travel in the snapshot: the queues are account
	// state and a restored node drains them at its next Begin. A snapshot
	// holding queue entries without bodies bricks that node — Begin fails on
	// the missing message, every block, with no eviction and no healing
	// (#4155).
	for _, q := range []struct {
		name string
		get  func() ([]*url.TxID, error)
	}{
		{"local-delivery-queue", a.LocalDeliveryQueue().Get},
		{"cascade-delivery-queue", a.CascadeDeliveryQueue().Get},
	} {
		ids, err := q.get()
		if err != nil {
			return errors.UnknownError.WithFormat("load %s: %w", q.name, err)
		}
		for _, id := range ids {
			err = collectMessageHash(a, q.name, hashes, opts, id.Hash(), rb)
			if err != nil {
				return errors.UnknownError.Wrap(err)
			}
		}
	}

	chains, err := a.Chains().Get()
	if err != nil {
		return errors.UnknownError.WithFormat("load chains index: %w", err)
	}
	for _, chain := range chains {
		// The data model incorrectly labels synthetic sequence chains as
		// transaction chains when in reality they are index chains
		typ := chain.Type
		if strings.HasPrefix(chain.Name, "synthetic-sequence(") {
			typ = merkle.ChainTypeIndex
		}
		if typ != merkle.ChainTypeTransaction {
			continue
		}

		c, err := a.ChainByName(chain.Name)
		if err != nil {
			return errors.InvalidRecord.Wrap(err)
		}

		// Check if the caller wants to skip this chain
		if opts.Predicate != nil {
			ok, err := opts.Predicate(c)
			if err != nil {
				return errors.UnknownError.Wrap(err)
			}
			if !ok {
				continue
			}
			ok, err = opts.Predicate(c.Inner())
			if err != nil {
				return errors.UnknownError.Wrap(err)
			}
			if !ok {
				continue
			}
		}

		head, err := c.Head().Get()
		if err != nil {
			return errors.UnknownError.WithFormat("load %s chain head: %w", c.Name(), err)
		}

		// Entries before imported were imported at genesis
		imported, err := genesisImports(a, c, opts)
		if err != nil {
			return errors.UnknownError.Wrap(err)
		}

		if head.Count == 0 {
			// Not return: that skipped every chain listed after an empty one
			continue
		}
		// The open mark set: every entry since the last mark point
		for i := head.Count &^ c.Inner().MarkMask(); i < head.Count; i++ {
			h, err := c.Entry(i)
			if err != nil {
				return errors.UnknownError.WithFormat("load %s chain entry %d: %w", c.Name(), i, err)
			}
			err = collectEntryMessage(a, c.Name()+" chain", hashes, opts, *(*[32]byte)(h), rb, i < imported)
			if err != nil {
				return errors.UnknownError.Wrap(err)
			}
		}

		// The closed mark sets, the last one included when the count is on a
		// mark boundary: the open-set loop above then covers nothing, and
		// stopping below the count left that set's messages uncollected
		var gotMP bool
		for i := 256; i <= int(head.Count); i += 256 {
			var s *merkle.State
			var err error
			if i == int(head.Count) && len(head.HashList) == 256 {
				// v1.4.6 left a head on a mark boundary holding the closed
				// set, with no mark point for it (see convert-store's
				// RepairMarks); the DAG-BFT line clears the head's hashes
				// when it writes the mark point
				s = head
			} else {
				s, err = c.State(int64(i) - 1)
			}
			switch {
			case err == nil:
				gotMP = true
			case !errors.Is(err, errors.NotFound):
				return errors.UnknownError.Wrap(err)
			default:
				// The mark point is missing. Assume this is an error if we have
				// a previous mark point. However if *all* mark points are
				// missing, assume that is intentional.
				if gotMP {
					slog.Error("Missing mark point", "account", a.Url(), "height", i-1)
				} else {
					slog.Debug("Skipping mark point", "account", a.Url(), "height", i-1)
				}
				continue
			}
			for j, h := range s.HashList {
				err = collectEntryMessage(a, c.Name()+" chain", hashes, opts, *(*[32]byte)(h), rb, int64(i-256+j) < imported)
				if err != nil {
					return errors.UnknownError.Wrap(err)
				}
			}
		}
	}

	return errors.UnknownError.Wrap(err)
}

// genesisImports returns how many of the chain's first entries were imported
// at genesis (see [CollectOptions].CountGenesisImports): for the main chain
// of a lite data account, the index of the partition's genesis entry;
// otherwise 0.
// GenesisImports returns how many of a lite data account's main-chain entries
// were imported at genesis: those below the first of the run of the
// partition's genesis entry. It is 0 for any other account or chain.
func GenesisImports(a *Account, genesis [32]byte) (int64, error) {
	return genesisImports(a, a.MainChain(), &CollectOptions{genesis: &genesis})
}

func genesisImports(a *Account, c *Chain2, opts *CollectOptions) (int64, error) {
	if opts.genesis == nil || c.Name() != "main" {
		return 0, nil
	}
	acct, err := a.Main().Get()
	switch {
	case errors.Is(err, errors.NotFound):
		// An account with chains but no state (mainnet has some): not a
		// lite data account
		return 0, nil
	case err != nil:
		return 0, errors.UnknownError.WithFormat("load %v: %w", a.Url(), err)
	}
	if _, ok := acct.(*protocol.LiteDataAccount); !ok {
		return 0, nil
	}
	i, err := c.IndexOf(opts.genesis[:])
	switch {
	case err == nil:
		// The index names the last time genesis was written; the imports end
		// below the first of a run of it
		for ; i > 0; i-- {
			e, err := c.Entry(i - 1)
			switch {
			case errors.Is(err, errors.NotFound):
				return i, nil
			case err != nil:
				return 0, errors.UnknownError.WithFormat("load %v main chain entry %d: %w", a.Url(), i-1, err)
			}
			if *(*[32]byte)(e) != *opts.genesis {
				break
			}
		}
		return i, nil
	case !errors.Is(err, errors.NotFound):
		return 0, errors.UnknownError.WithFormat("find genesis in %v main chain: %w", a.Url(), err)
	}

	// Mainnet's v1.4 stores hold no element index for the genesis entry of
	// these chains, so look for it
	head, err := c.Head().Get()
	if err != nil {
		return 0, errors.UnknownError.WithFormat("load %v main chain head: %w", a.Url(), err)
	}

	// Walk back from the head: only what was written after genesis lies
	// above it. Genesis may be on the chain more than once in a row; the
	// imports end below the first of the run.
	found := int64(-1)
	for k := head.Count - 1; k >= 0; k-- {
		e, err := c.Entry(k)
		switch {
		case errors.Is(err, errors.NotFound):
			// The entry cannot be read back (a head that stopped on a
			// mark-set boundary with its mark point missing): count nothing
			// as imported
			return 0, nil
		case err != nil:
			return 0, errors.UnknownError.WithFormat("load %v main chain entry %d: %w", a.Url(), k, err)
		}
		switch {
		case *(*[32]byte)(e) == *opts.genesis:
			found = k
		case found >= 0:
			return found, nil
		}
	}
	return max(found, 0), nil
}

// collectEntryMessage is collectMessageHash for a chain entry: when imported
// (the entry was imported at genesis) a message that is not held is counted
// as a genesis import, not logged as missing.
func collectEntryMessage(a *Account, source string, hashes *indexing.Bucket, opts *CollectOptions, h [32]byte, rb *batchRenewer, imported bool) error {
	if !imported || opts.SkipMessageRefs {
		return collectMessageHash(a, source, hashes, opts, h, rb)
	}
	b := a.parent
	if rb != nil {
		b = rb.get()
	}
	_, err := b.newMessage(messageKey{h}).Main().Get()
	switch {
	case err == nil:
		return collectMessageHash(a, source, hashes, opts, h, rb)
	case errors.Is(err, errors.NotFound):
		if opts.Metrics != nil {
			opts.Metrics.Messages.GenesisImports++
		}
		return nil
	default:
		return errors.UnknownError.WithFormat("load %x: %w", h, err)
	}
}

func collectMessageHash(a *Account, source string, hashes *indexing.Bucket, opts *CollectOptions, h [32]byte, rb *batchRenewer) error {
	// If we're not following signatures, just
	if opts.SkipMessageRefs {
		if opts.Metrics != nil {
			opts.Metrics.Messages.Count++
		}
		err := hashes.Write(h, nil)
		if err != nil {
			return errors.UnknownError.WithFormat("record %s entry: %w", source, err)
		}
		return nil
	}

	b := a.parent
	if rb != nil {
		b = rb.get()
	}
	msg, err := b.newMessage(messageKey{h}).Main().Get()
	if err != nil {
		slog.Error("Failed to collect message", "account", a.Url(), "source", source, "hash", logging.AsHex(h), "error", err)
		return nil
	}
	if opts.VerifyMessageHash && msg.Hash() != h {
		if opts.Metrics != nil {
			opts.Metrics.Messages.Mismatched++
		}
		slog.Error("Failed to collect message", "account", a.Url(), "source", source, "hash", logging.AsHex(h), "error", "content does not match the hash")
		return nil
	}

	if opts.KeepMessage != nil {
		ok, err := opts.KeepMessage(msg)
		if err != nil {
			return errors.UnknownError.Wrap(err)
		}
		if !ok {
			return nil
		}
	}

	if opts.Metrics != nil {
		opts.Metrics.Messages.Count++
	}
	err = hashes.Write(h, nil)
	if err != nil {
		return errors.UnknownError.WithFormat("record %s entry: %w", source, err)
	}

	forTxn, ok := msg.(messaging.MessageForTransaction)
	if !ok {
		return nil
	}

	return collectMessageHash(a, source, hashes, opts, forTxn.GetTxID().Hash(), rb)
}

func writeSnapshotIndex(w *snapshot.Writer, index *indexing.Bucket, opts *CollectOptions) error {
	if !opts.BuildIndex {
		return nil
	}

	x, err := w.OpenIndex()
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	for i := 0; i < indexing.BucketCount; i++ {
		entries, err := index.Read(byte(i))
		if err != nil {
			return errors.UnknownError.Wrap(err)
		}

		sort.Slice(entries, func(i, j int) bool {
			return bytes.Compare(entries[i].Hash[:], entries[j].Hash[:]) < 0
		})

		for _, e := range entries {
			err = x.Write(snapshot.RecordIndexEntry{
				Key:     e.Hash,
				Section: int(binary.BigEndian.Uint64(e.Value)),
				Offset:  binary.BigEndian.Uint64(e.Value[8:]),
			})
			if err != nil {
				return errors.UnknownError.Wrap(err)
			}
		}
	}

	err = x.Close()
	return errors.UnknownError.Wrap(err)
}

const indexDataSize = 16

func collectOptions(index *indexing.Bucket, opts *CollectOptions) snapshot.CollectOptions {
	copts := snapshot.CollectOptions{
		Walk: database.WalkOptions{
			IgnoreIndices: true,
		},
		Predicate: opts.Predicate,
	}

	if !opts.BuildIndex {
		return copts
	}

	copts.DidCollect = func(value database.Value, section, offset uint64) error {
		var b [indexDataSize]byte
		binary.BigEndian.PutUint64(b[:], section)
		binary.BigEndian.PutUint64(b[8:], offset)
		return index.Write(value.Key().Hash(), b[:])
	}

	return copts
}

// rebuildChainIndexes writes every chain's hash-to-index records from its
// entries. It lists the accounts first, with no reader left open while it
// writes, and commits every rebuildIndexBatch records: one batch for every
// entry of every chain held them all in memory, which mainnet's Cyclops store
// (tens of millions of entries) does not fit (#4655).
func rebuildChainIndexes(db Beginner) error {
	var urls []*url.URL
	rd := db.Begin(false)
	err := rd.ForEachAccount(func(account *Account, _ [32]byte) error {
		urls = append(urls, account.Url())
		return nil
	})
	rd.Discard()
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	batch := db.Begin(true)
	defer func() { batch.Discard() }()
	var n int
	for _, u := range urls {
		chains, err := batch.Account(u).Chains().Get()
		if err != nil {
			return errors.UnknownError.WithFormat("load chains of %v: %w", u, err)
		}
		for _, meta := range chains {
			inner, err := chainInner(batch, u, meta.Name)
			if err != nil {
				return err
			}
			head, err := inner.Head().Get()
			if err != nil {
				return errors.UnknownError.WithFormat("load head of %s of %v: %w", meta.Name, u, err)
			}
			for i := int64(0); i < head.Count; i++ {
				if n >= rebuildIndexBatch {
					err = batch.Commit()
					if err != nil {
						return errors.UnknownError.WithFormat("commit chain indexes: %w", err)
					}
					batch, n = db.Begin(true), 0
					inner, err = chainInner(batch, u, meta.Name)
					if err != nil {
						return err
					}
				}
				hash, err := inner.Entry(i)
				switch {
				case err == nil:
				case errors.Is(err, errors.NotFound):
					// A snapshot may hold a chain's head without the
					// entries of its early mark sets (mainnet's genesis
					// snapshot does, for two staking key pages; #4655).
					// What is not held cannot be indexed.
					continue
				default:
					return errors.UnknownError.WithFormat("load entry %d of %s of %v: %w", i, meta.Name, u, err)
				}
				err = inner.ElementIndex(hash).Put(uint64(i))
				if err != nil {
					return errors.UnknownError.WithFormat("index entry %d of %s of %v: %w", i, meta.Name, u, err)
				}
				n++
			}
		}
	}
	return errors.UnknownError.Wrap(batch.Commit())
}

// rebuildIndexBatch is how many index records rebuildChainIndexes writes in
// one batch.
const rebuildIndexBatch = 1_000_000

func chainInner(batch *Batch, u *url.URL, name string) (*MerkleManager, error) {
	c, err := batch.Account(u).ChainByName(name)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("resolve chain %s of %v: %w", name, u, err)
	}
	return c.Inner(), nil
}

// recordRestoredCounts writes, for each chain, the count its head was
// restored at (RestoredAt): the entries below it were restored without
// Element records, and CheckRecords exempts them and only them. A local index
// record: not in a snapshot, the BPT or the chain's hash. It is written in a
// commit of its own, after every other commit of the restore, so that a
// record means the restore completed: a kill before it leaves no record, and
// the chain is checked strictly. A chain the restore left empty has any
// earlier record cleared (0 exempts nothing), so that a record never stands
// above the head. A restore over a store an earlier restore marked has
// cleared those records in its first commit (clearRestoredCounts).
func recordRestoredCounts(db Beginner) error {
	batch := db.Begin(true)
	defer batch.Discard()
	err := batch.ForEachAccount(func(account *Account, _ [32]byte) error {
		chains, err := account.Chains().Get()
		if err != nil {
			return errors.UnknownError.WithFormat("load chains of %v: %w", account.Url(), err)
		}
		for _, meta := range chains {
			c2, err := account.ChainByName(meta.Name)
			if err != nil {
				return errors.UnknownError.WithFormat("resolve chain %s of %v: %w", meta.Name, account.Url(), err)
			}
			inner := c2.Inner()
			head, err := inner.Head().Get()
			if err != nil {
				return errors.UnknownError.WithFormat("load head of %s of %v: %w", meta.Name, account.Url(), err)
			}
			if head.Count > 0 {
				err = inner.RestoredAt().Put(uint64(head.Count))
				if err != nil {
					return errors.UnknownError.WithFormat("record the restored count of %s of %v: %w", meta.Name, account.Url(), err)
				}
				continue
			}
			at, err := inner.RestoredAt().Get()
			switch {
			case errors.Is(err, errors.NotFound):
				continue
			case err != nil:
				return errors.UnknownError.WithFormat("load the restored count of %s of %v: %w", meta.Name, account.Url(), err)
			case at == 0:
				continue
			}
			err = inner.RestoredAt().Put(0)
			if err != nil {
				return errors.UnknownError.WithFormat("clear the restored count of %s of %v: %w", meta.Name, account.Url(), err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return batch.Commit()
}

// clearRestoredCounts sets every RestoredAt record above 0 to 0, in a commit
// of its own, before a restore writes anything. An earlier restore's record
// would otherwise survive a kill between the commits of a restore over the
// same store and exempt entries whose hash index is of the earlier entries;
// cleared, the chain is checked strictly until the restore's record commit
// (recordRestoredCounts). A store with no record, an empty one at genesis
// among them, makes no commit.
func clearRestoredCounts(db Beginner) error {
	batch := db.Begin(true)
	defer batch.Discard()
	var cleared bool
	err := batch.ForEachAccount(func(account *Account, _ [32]byte) error {
		chains, err := account.Chains().Get()
		if err != nil {
			return errors.UnknownError.WithFormat("load chains of %v: %w", account.Url(), err)
		}
		for _, meta := range chains {
			c2, err := account.ChainByName(meta.Name)
			if err != nil {
				return errors.UnknownError.WithFormat("resolve chain %s of %v: %w", meta.Name, account.Url(), err)
			}
			inner := c2.Inner()
			at, err := inner.RestoredAt().Get()
			switch {
			case errors.Is(err, errors.NotFound):
				continue
			case err != nil:
				return errors.UnknownError.WithFormat("load the restored count of %s of %v: %w", meta.Name, account.Url(), err)
			case at == 0:
				continue
			}
			err = inner.RestoredAt().Put(0)
			if err != nil {
				return errors.UnknownError.WithFormat("clear the restored count of %s of %v: %w", meta.Name, account.Url(), err)
			}
			cleared = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !cleared {
		return nil
	}
	return batch.Commit()
}
