// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

// mainnet-fork turns a copy of a converted node's store into a store of a
// private fork of that network (#4656): new validators, a new network name and
// the fork's operator keys. Run it on a stopped node's COPY, once for every
// partition, with the same arguments.
//
//	mainnet-fork --name MainNetFork1 --validator <hex ed25519 pubkey> [--validator ...] \
//	    [--operator acc://operator.acme] [--dry-run] <path/to/store> <partition>
//
// It takes public keys only. Never give it a key of the network being forked.
package main

import (
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/bcdb"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
)

var flag = struct {
	Name       string
	Validators []string
	Operator   string
	DryRun     bool
}{}

func main() {
	cmd := &cobra.Command{
		Use:   "mainnet-fork <store> <partition>",
		Short: "Rewrite a converted store as a private fork of its network (#4656)",
		Args:  cobra.ExactArgs(2),
		Run:   run,
	}
	cmd.Flags().StringVar(&flag.Name, "name", "", "the fork's network name (required)")
	cmd.Flags().StringSliceVar(&flag.Validators, "validator", nil, "a fork validator's ed25519 public key, hex (repeatable)")
	cmd.Flags().StringVar(&flag.Operator, "operator", "", "the operator recorded on the new validators (default: the old first validator's)")
	cmd.Flags().BoolVar(&flag.DryRun, "dry-run", false, "report what would change, and commit nothing")
	if err := cmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func run(_ *cobra.Command, args []string) {
	f := &Fork{NetworkName: flag.Name}
	for _, s := range flag.Validators {
		k, err := hex.DecodeString(strings.TrimSpace(s))
		check(err)
		f.Validators = append(f.Validators, k)
	}
	if flag.Operator != "" {
		u, err := url.Parse(flag.Operator)
		check(err)
		f.Operator = u
	}

	store, err := bcdb.Open(args[0])
	check(err)
	defer func() { check(store.Close()) }()
	db := database.New(store, nil)

	batch := db.Begin(true)
	r, err := Apply(batch, args[1], f)
	check(err)
	fmt.Print(r)
	if flag.DryRun {
		batch.Discard()
		fmt.Println("dry run: nothing committed")
		return
	}
	check(batch.Commit())
	fmt.Println("committed")
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
