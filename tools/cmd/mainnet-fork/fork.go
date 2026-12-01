// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
	"strings"

	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// Fork says what a partition's store becomes (#4656).
type Fork struct {
	// NetworkName is the fork's network name. It must not be a well-known
	// network's name, or a node of the fork would look for that network's
	// peers.
	NetworkName string

	// Validators are the fork's validator keys (ed25519 public keys). They
	// replace the whole validator set and every operator page key.
	Validators [][]byte

	// Operator is the operator recorded on each new validator. Nil keeps the
	// operator of the first validator in the old set.
	Operator *url.URL
}

// Result reports what Apply changed.
type Result struct {
	Partition    string
	OldName      string
	OldVersion   uint64
	NewVersion   uint64
	OldRoot      [32]byte
	NewRoot      [32]byte
	Partitions   []string // Partitions the new validators are active on
	OldValidator [][32]byte
	NewValidator [][32]byte
	Trusted      bool // Whether node-local TrustedNetwork was rewritten
}

// wellKnown are network names a fork must never take. v1.4.6.11 looks up
// peers for these on mainnet.accumulatenetwork.io.
var wellKnown = []string{"mainnet", "kermit", "fozzie", "testnet"}

func (f *Fork) check() error {
	name := strings.TrimSpace(f.NetworkName)
	if name == "" {
		return errors.BadRequest.With("the fork needs a network name")
	}
	for _, w := range wellKnown {
		if strings.EqualFold(name, w) {
			return errors.BadRequest.WithFormat("%q is a well-known network's name; a fork must not use it", name)
		}
	}
	if len(f.Validators) == 0 {
		return errors.BadRequest.With("the fork needs at least one validator key")
	}
	seen := map[[32]byte]bool{}
	for i, k := range f.Validators {
		if len(k) != ed25519.PublicKeySize {
			return errors.BadRequest.WithFormat("validator key %d is %d bytes, want an ed25519 public key (%d)", i, len(k), ed25519.PublicKeySize)
		}
		h := sha256.Sum256(k)
		if seen[h] {
			return errors.BadRequest.WithFormat("validator key %d is listed twice", i)
		}
		seen[h] = true
	}
	return nil
}

// Apply rewrites one partition's store as a fork of the network it holds:
// the network definition (validators, name, version), the partition's
// operator page, and the node-local trusted network record. It recomputes
// the BPT entries of what it changed. The caller commits the batch.
//
// Run it with the same definition on every partition's store, or the
// partitions disagree on the validator set and reject each other's anchors.
func Apply(batch *database.Batch, partition string, f *Fork) (*Result, error) {
	if err := f.check(); err != nil {
		return nil, err
	}
	part := protocol.PartitionUrl(partition)
	r := &Result{Partition: partition}

	// The store must hold the named partition.
	var ledger *protocol.SystemLedger
	if err := batch.Account(part.JoinPath(protocol.Ledger)).Main().GetAs(&ledger); err != nil {
		return nil, errors.BadRequest.WithFormat("this store has no %v ledger (is it %s's store?): %w", part, partition, err)
	}

	var err error
	r.OldRoot, err = batch.GetBptRootHash()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("old BPT root: %w", err)
	}

	// The network definition.
	netUrl := part.JoinPath(protocol.Network)
	var netAcct *protocol.DataAccount
	if err := batch.Account(netUrl).Main().GetAs(&netAcct); err != nil {
		return nil, errors.UnknownError.WithFormat("load %v: %w", netUrl, err)
	}
	old, err := entryValue(netAcct.Entry, new(protocol.NetworkDefinition))
	if err != nil {
		return nil, errors.UnknownError.WithFormat("%v: %w", netUrl, err)
	}
	if len(old.Validators) == 0 {
		return nil, errors.BadRequest.WithFormat("%v lists no validators", netUrl)
	}
	r.OldName, r.OldVersion = old.NetworkName, old.Version

	def := old.Copy()
	def.NetworkName = f.NetworkName
	def.Version = old.Version + 1
	def.Validators = nil

	// The new validators are active on every partition the old set covered.
	var parts []string
	have := map[string]bool{}
	for _, v := range old.Validators {
		r.OldValidator = append(r.OldValidator, v.PublicKeyHash)
		for _, p := range v.Partitions {
			if !have[strings.ToLower(p.ID)] {
				have[strings.ToLower(p.ID)] = true
				parts = append(parts, p.ID)
			}
		}
	}
	r.Partitions = parts
	operator := f.Operator
	if operator == nil {
		operator = old.Validators[0].Operator
	}
	for _, k := range f.Validators {
		for _, p := range parts {
			def.AddValidator(k, p, true)
		}
	}
	for _, v := range def.Validators {
		v.Operator = operator
		r.NewValidator = append(r.NewValidator, v.PublicKeyHash)
	}
	r.NewVersion = def.Version

	netAcct.Entry, err = sameKindEntry(netAcct.Entry, def)
	if err != nil {
		return nil, err
	}
	if err := batch.Account(netUrl).Main().Put(netAcct); err != nil {
		return nil, errors.UnknownError.WithFormat("store %v: %w", netUrl, err)
	}

	// The operator page: the fork's keys only, at the globals' threshold.
	var globals *protocol.NetworkGlobals
	globAcct := new(protocol.DataAccount)
	if err := batch.Account(part.JoinPath(protocol.Globals)).Main().GetAs(&globAcct); err == nil {
		globals, err = entryValue(globAcct.Entry, new(protocol.NetworkGlobals))
		if err != nil {
			return nil, errors.UnknownError.WithFormat("%v: %w", part.JoinPath(protocol.Globals), err)
		}
	} else if !errors.Is(err, errors.NotFound) {
		return nil, errors.UnknownError.WithFormat("load globals: %w", err)
	}

	pageUrl := protocol.FormatKeyPageUrl(part.JoinPath(protocol.Operators), 0)
	var page *protocol.KeyPage
	if err := batch.Account(pageUrl).Main().GetAs(&page); err != nil {
		return nil, errors.UnknownError.WithFormat("load %v: %w", pageUrl, err)
	}
	page.Keys = nil
	for _, k := range f.Validators {
		h := sha256.Sum256(k)
		page.AddKeySpec(&protocol.KeySpec{PublicKeyHash: h[:]})
	}
	page.AcceptThreshold = 1
	if globals != nil {
		page.AcceptThreshold = globals.OperatorAcceptThreshold.Threshold(len(page.Keys))
	}
	page.Version++
	if err := batch.Account(pageUrl).Main().Put(page); err != nil {
		return nil, errors.UnknownError.WithFormat("store %v: %w", pageUrl, err)
	}

	// The node-local record of the set this node trusts (DAG-BFT only).
	trusted, err := batch.SystemData(partition).TrustedNetwork().Get()
	switch {
	case errors.Is(err, errors.NotFound) || err == nil && len(trusted) == 0:
	case err != nil:
		return nil, errors.UnknownError.WithFormat("load the trusted network: %w", err)
	default:
		b, err := def.MarshalBinary()
		if err != nil {
			return nil, errors.UnknownError.Wrap(err)
		}
		if err := batch.SystemData(partition).TrustedNetwork().Put(b); err != nil {
			return nil, errors.UnknownError.WithFormat("store the trusted network: %w", err)
		}
		r.Trusted = true
	}

	r.NewRoot, err = batch.GetBptRootHash()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("new BPT root: %w", err)
	}
	return r, nil
}

type binaryValue interface {
	MarshalBinary() ([]byte, error)
	UnmarshalBinary([]byte) error
}

func entryValue[T binaryValue](entry protocol.DataEntry, v T) (T, error) {
	if entry == nil {
		return v, errors.BadRequest.With("the entry is missing")
	}
	if n := len(entry.GetData()); n != 1 {
		return v, errors.BadRequest.WithFormat("want 1 record, got %d", n)
	}
	return v, v.UnmarshalBinary(entry.GetData()[0])
}

// sameKindEntry keeps the entry type the account already had, so the account
// reads back the way the executor that wrote it would have written it.
func sameKindEntry(old protocol.DataEntry, v binaryValue) (protocol.DataEntry, error) {
	b, err := v.MarshalBinary()
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	switch old.(type) {
	case *protocol.DoubleHashDataEntry:
		return &protocol.DoubleHashDataEntry{Data: [][]byte{b}}, nil
	case *protocol.AccumulateDataEntry:
		return &protocol.AccumulateDataEntry{Data: [][]byte{b}}, nil
	default:
		return nil, errors.BadRequest.WithFormat("unexpected entry type %T", old)
	}
}

func (r *Result) String() string {
	var b bytes.Buffer
	fmt.Fprintf(&b, "partition      %s\n", r.Partition)
	fmt.Fprintf(&b, "network        %q -> fork, definition version %d -> %d\n", r.OldName, r.OldVersion, r.NewVersion)
	fmt.Fprintf(&b, "active on      %s\n", strings.Join(r.Partitions, ", "))
	for _, h := range r.OldValidator {
		fmt.Fprintf(&b, "removed        %x\n", h)
	}
	for _, h := range r.NewValidator {
		fmt.Fprintf(&b, "validator      %x\n", h)
	}
	fmt.Fprintf(&b, "trusted record %v\n", r.Trusted)
	fmt.Fprintf(&b, "BPT root       %x\n            -> %x\n", r.OldRoot, r.NewRoot)
	return b.String()
}
