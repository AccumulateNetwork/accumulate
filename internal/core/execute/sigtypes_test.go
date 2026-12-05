// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package execute

import (
	"bytes"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// testMLDSA87Sig returns an MLDSA87 signature whose binary encoding can be
// found in an encoded envelope.
func testMLDSA87Sig() *protocol.MLDSA87Signature {
	return &protocol.MLDSA87Signature{PublicKey: []byte{0xA1, 0xA2, 0xA3}, Signature: []byte{0xB1, 0xB2, 0xB3}}
}

// requireUndecodableWithoutType18 encodes the envelope, checks that it decodes
// to an envelope holding an MLDSA87 signature, and checks that the same bytes
// with the signature type replaced by an unassigned value fail to decode, as
// they do for a decoder that does not know type 18.
func requireUndecodableWithoutType18(t *testing.T, env *messaging.Envelope) {
	t.Helper()
	raw, err := env.MarshalBinary()
	require.NoError(t, err)
	decoded := new(messaging.Envelope)
	require.NoError(t, decoded.UnmarshalBinary(raw))
	require.True(t, EnvelopeHasSignatureType(decoded, protocol.SignatureTypeMLDSA87), "not found after decoding")

	sig, err := testMLDSA87Sig().MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, []byte{0x01, byte(protocol.SignatureTypeMLDSA87)}, sig[:2])
	i := bytes.Index(raw, sig)
	require.GreaterOrEqual(t, i, 0, "encoded signature not found")
	old := bytes.Clone(raw)
	old[i+1] = 0x7f
	require.Error(t, new(messaging.Envelope).UnmarshalBinary(old))
}

// Every position of an envelope that holds a signature is visited.
func TestEnvelopeHasSignatureType(t *testing.T) {
	ml := func() protocol.Signature { return testMLDSA87Sig() }
	ed := func() protocol.Signature { return &protocol.ED25519Signature{} }
	deleg := func(sig protocol.Signature, depth int) protocol.Signature {
		for i := 0; i < depth; i++ {
			sig = &protocol.DelegatedSignature{Signature: sig}
		}
		return sig
	}
	sigMsg := func(sig protocol.Signature) messaging.Message { return &messaging.SignatureMessage{Signature: sig} }
	txn := &messaging.TransactionMessage{Transaction: &protocol.Transaction{}}
	fwd := func(sig protocol.Signature) *protocol.Transaction {
		return &protocol.Transaction{
			Header: protocol.TransactionHeader{Principal: protocol.AcmeUrl()},
			Body:   &protocol.SyntheticForwardTransaction{Signatures: []protocol.RemoteSignature{{Destination: protocol.AcmeUrl(), Signature: sig}}},
		}
	}
	nested := func(sig protocol.Signature) *protocol.Transaction {
		return &protocol.Transaction{
			Header: protocol.TransactionHeader{Principal: protocol.AcmeUrl()},
			Body:   &protocol.SyntheticForwardTransaction{Transaction: fwd(sig)},
		}
	}
	update := func(sig protocol.Signature) []*protocol.NetworkAccountUpdate {
		return []*protocol.NetworkAccountUpdate{{Name: "x", Body: fwd(sig).Body}}
	}
	anchor := func(sig protocol.Signature) *protocol.Transaction {
		body := &protocol.DirectoryAnchor{Updates: []protocol.NetworkAccountUpdate{*update(sig)[0]}}
		return &protocol.Transaction{Header: protocol.TransactionHeader{Principal: protocol.AcmeUrl()}, Body: body}
	}
	keySig := func(s protocol.Signature) protocol.KeySignature { return s.(protocol.KeySignature) }

	cases := []struct {
		name string
		env  func(protocol.Signature) *messaging.Envelope
	}{
		{"direct", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Signatures: []protocol.Signature{ed(), s}}
		}},
		{"delegated 1", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Signatures: []protocol.Signature{ed(), deleg(s, 1)}}
		}},
		{"delegated 20", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Signatures: []protocol.Signature{deleg(s, 20)}}
		}},
		{"delegated 21", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Signatures: []protocol.Signature{deleg(s, 21)}}
		}},
		{"remote", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Signatures: []protocol.Signature{&protocol.RemoteSignature{Signature: deleg(s, 1)}}}
		}},
		{"set", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Signatures: []protocol.Signature{&protocol.SignatureSet{Signatures: []protocol.Signature{ed(), s}}}}
		}},
		{"signature message", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Messages: []messaging.Message{txn, sigMsg(s)}}
		}},
		{"sequenced", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Messages: []messaging.Message{&messaging.SequencedMessage{Message: sigMsg(deleg(s, 2))}}}
		}},
		{"synthetic message", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Messages: []messaging.Message{&messaging.SyntheticMessage{Message: &messaging.SequencedMessage{Message: sigMsg(s)}}}}
		}},
		{"synthetic key signature", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Messages: []messaging.Message{&messaging.SyntheticMessage{Signature: keySig(s)}}}
		}},
		{"bad synthetic message", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Messages: []messaging.Message{&messaging.BadSyntheticMessage{Message: sigMsg(s)}}}
		}},
		{"bad synthetic key signature", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Messages: []messaging.Message{&messaging.BadSyntheticMessage{Signature: keySig(s)}}}
		}},
		{"block anchor key signature", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Messages: []messaging.Message{&messaging.BlockAnchor{Signature: keySig(s)}}}
		}},
		{"block anchor message", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Messages: []messaging.Message{&messaging.BlockAnchor{Anchor: &messaging.SequencedMessage{Message: sigMsg(s)}}}}
		}},
		{"forwarded signature in a transaction message", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Messages: []messaging.Message{&messaging.TransactionMessage{Transaction: fwd(s)}}}
		}},
		{"forwarded signature in the envelope transaction list", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Transaction: []*protocol.Transaction{fwd(s)}}
		}},
		{"forwarded signature in a nested forwarded transaction", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Messages: []messaging.Message{&messaging.TransactionMessage{Transaction: nested(s)}}}
		}},
		{"forwarded signature in a sequenced transaction", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Messages: []messaging.Message{&messaging.SequencedMessage{Message: &messaging.TransactionMessage{Transaction: fwd(s)}}}}
		}},
		{"network update body", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Messages: []messaging.Message{&messaging.NetworkUpdate{Accounts: update(s)}}}
		}},
		{"directory anchor updates", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Transaction: []*protocol.Transaction{anchor(s)}}
		}},
		{"directory anchor in a synthetic message", func(s protocol.Signature) *messaging.Envelope {
			return &messaging.Envelope{Messages: []messaging.Message{&messaging.BlockAnchor{Anchor: &messaging.SequencedMessage{Message: &messaging.TransactionMessage{Transaction: anchor(s)}}}}}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.True(t, EnvelopeHasSignatureType(c.env(ml()), protocol.SignatureTypeMLDSA87))
			requireUndecodableWithoutType18(t, c.env(ml()))
			require.False(t, EnvelopeHasSignatureType(c.env(ed()), protocol.SignatureTypeMLDSA87), "Ed25519 in the same position")
		})
	}

	t.Run("empty", func(t *testing.T) {
		require.False(t, EnvelopeHasSignatureType(&messaging.Envelope{}, protocol.SignatureTypeMLDSA87))
		require.False(t, EnvelopeHasSignatureType(nil, protocol.SignatureTypeMLDSA87))
	})

	t.Run("nil fields", func(t *testing.T) {
		env := &messaging.Envelope{
			Signatures:  []protocol.Signature{nil, &protocol.DelegatedSignature{}, &protocol.RemoteSignature{}, (*protocol.DelegatedSignature)(nil), (*protocol.MLDSA87Signature)(nil)},
			Transaction: []*protocol.Transaction{nil, {}, {Body: (*protocol.SyntheticForwardTransaction)(nil)}},
			Messages:    []messaging.Message{nil, &messaging.SignatureMessage{}, &messaging.SequencedMessage{}, &messaging.SyntheticMessage{}, &messaging.BlockAnchor{}, (*messaging.SequencedMessage)(nil), &messaging.NetworkUpdate{Accounts: []*protocol.NetworkAccountUpdate{nil, {}}}},
		}
		require.NotPanics(t, func() {
			require.False(t, EnvelopeHasSignatureType(env, protocol.SignatureTypeMLDSA87))
		})
	})

	t.Run("shared pointers", func(t *testing.T) {
		// The same signature reached twice is still found
		sig := ml()
		env := &messaging.Envelope{Signatures: []protocol.Signature{&protocol.DelegatedSignature{Signature: sig}, sig}}
		require.True(t, EnvelopeHasSignatureType(env, protocol.SignatureTypeMLDSA87))
	})
}

func TestCheckEnvelopeSignatureTypes(t *testing.T) {
	env := &messaging.Envelope{Signatures: []protocol.Signature{&protocol.ED25519Signature{}, testMLDSA87Sig()}}
	classical := &messaging.Envelope{Signatures: []protocol.Signature{&protocol.ED25519Signature{}}}
	for _, v := range []protocol.ExecutorVersion{0, protocol.ExecutorVersionV1SignatureAnchoring, protocol.ExecutorVersionV1Halt, protocol.ExecutorVersionV2, protocol.ExecutorVersionV2Kourou} {
		err := CheckEnvelopeSignatureTypes(v, env)
		require.ErrorIs(t, err, errors.BadRequest, "%v", v)
		require.ErrorContains(t, err, "unsupported signature type mldsa87")
		require.NoError(t, CheckEnvelopeSignatureTypes(v, classical), "%v", v)
	}
	for _, v := range []protocol.ExecutorVersion{protocol.ExecutorVersionV2Starbase, protocol.ExecutorVersionV2Wallops, protocol.ExecutorVersionVNext} {
		require.NoError(t, CheckEnvelopeSignatureTypes(v, env), "%v", v)
	}
}

// sigCoverageUnions lists the concrete types of every union that can be
// decoded within an envelope.
func sigCoverageUnions(t *testing.T) []reflect.Type {
	var all []reflect.Type
	add := func(v any, err error) {
		if err == nil && v != nil {
			all = append(all, reflect.TypeOf(v))
		}
	}
	for i := uint64(0); i < 1<<10; i++ {
		var st protocol.SignatureType
		if st.SetEnumValue(i) {
			add(protocol.NewSignature(st))
		}
		var tt protocol.TransactionType
		if tt.SetEnumValue(i) {
			add(protocol.NewTransactionBody(tt))
			add(protocol.NewTransactionResult(tt))
		}
		var at protocol.AccountType
		if at.SetEnumValue(i) {
			add(protocol.NewAccount(at))
		}
		var dt protocol.DataEntryType
		if dt.SetEnumValue(i) {
			add(protocol.NewDataEntry(dt))
		}
		var kt protocol.KeyPageOperationType
		if kt.SetEnumValue(i) {
			add(protocol.NewKeyPageOperation(kt))
		}
		var aat protocol.AccountAuthOperationType
		if aat.SetEnumValue(i) {
			add(protocol.NewAccountAuthOperation(aat))
		}
		var nt protocol.NetworkMaintenanceOperationType
		if nt.SetEnumValue(i) {
			add(protocol.NewNetworkMaintenanceOperation(nt))
		}
		var mt messaging.MessageType
		if mt.SetEnumValue(i) {
			add(messaging.NewMessage(mt))
		}
	}
	require.NotEmpty(t, all)
	return all
}

// sigSlot is one way to fill a field: the field's index and the concrete
// struct type placed in it (through the field's pointers, slices and
// interfaces).
type sigSlot struct {
	field int
	typ   reflect.Type
}

// elemOf strips pointers, slices and arrays.
func elemOf(t reflect.Type) reflect.Type {
	for {
		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array:
			t = t.Elem()
		default:
			return t
		}
	}
}

// placeIn sets field i of the struct pointed to by parent to hold child, a
// pointer to a struct, through the field's pointers, slices and interfaces.
func placeIn(parent reflect.Value, i int, child reflect.Value) {
	var set func(dst reflect.Value)
	set = func(dst reflect.Value) {
		switch dst.Kind() {
		case reflect.Interface:
			dst.Set(child)
		case reflect.Pointer:
			if dst.Type() == child.Type() {
				dst.Set(child)
				return
			}
			dst.Set(reflect.New(dst.Type().Elem()))
			set(dst.Elem())
		case reflect.Struct:
			dst.Set(child.Elem())
		case reflect.Slice:
			dst.Set(reflect.MakeSlice(dst.Type(), 1, 1))
			set(dst.Index(0))
		case reflect.Array:
			set(dst.Index(0))
		default:
			panic(fmt.Sprintf("cannot place %v in %v", child.Type(), dst.Type()))
		}
	}
	set(parent.Elem().Field(i))
}

// coveragePosition is an envelope that holds an element at one position.
type coveragePosition struct {
	name string
	env  *messaging.Envelope
}

// coveragePositions returns an envelope for every position at which a value
// that can be decoded within an envelope can hold an element. holder returns,
// for a struct type that holds the element itself, a function that builds a
// pointer to a value of the type holding it, and the names of the fields that
// hold it, if any. The positions are the fields of every type reachable from
// the envelope schema (an interface field leads to every union member that
// implements it) that can lead to a holder, and the holders' own fields. Each
// envelope holds the element at its position and reaches the position by the
// shortest path.
func coveragePositions(t *testing.T, holder func(reflect.Type) (func() reflect.Value, []string)) []coveragePosition {
	t.Helper()
	all := sigCoverageUnions(t)
	impls := map[reflect.Type][]reflect.Type{}
	missing := map[string]bool{}
	resolve := func(i reflect.Type) []reflect.Type {
		if r, ok := impls[i]; ok {
			return r
		}
		var r []reflect.Type
		for _, c := range all {
			if c.Implements(i) {
				r = append(r, c)
			}
		}
		if len(r) == 0 {
			missing[i.String()] = true
		}
		impls[i] = r
		return r
	}
	slotsOf := func(s reflect.Type) []sigSlot {
		var r []sigSlot
		for i := 0; i < s.NumField(); i++ {
			f := s.Field(i)
			if !f.IsExported() {
				continue
			}
			switch e := elemOf(f.Type); e.Kind() {
			case reflect.Interface:
				for _, c := range resolve(e) {
					r = append(r, sigSlot{i, c.Elem()})
				}
			case reflect.Struct:
				r = append(r, sigSlot{i, e})
			case reflect.Map:
				missing[fmt.Sprintf("map field %v.%s", s, f.Name)] = true
			}
		}
		return r
	}

	root := reflect.TypeOf(messaging.Envelope{})

	// Breadth-first from the envelope: the parent edge of each type
	type edge struct {
		parent reflect.Type
		field  int
	}
	parent := map[reflect.Type]*edge{root: nil}
	edges := map[reflect.Type][]sigSlot{}
	queue := []reflect.Type{root}
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		edges[s] = slotsOf(s)
		for _, sl := range edges[s] {
			if _, ok := parent[sl.typ]; !ok {
				parent[sl.typ] = &edge{s, sl.field}
				queue = append(queue, sl.typ)
			}
		}
	}
	var missingList []string
	for m := range missing {
		missingList = append(missingList, m)
	}
	sort.Strings(missingList)
	require.Empty(t, missingList, "interfaces without a known union (add the union to sigCoverageUnions) or map fields")

	// The holders reachable from the envelope
	build := map[reflect.Type]func() reflect.Value{}
	fields := map[reflect.Type][]string{}
	dist := map[reflect.Type]int{}
	for s := range edges {
		if b, f := holder(s); b != nil {
			build[s], fields[s], dist[s] = b, f, 0
		}
	}
	require.NotEmpty(t, build, "no holder is reachable from the envelope")

	// For each type, the next step on a shortest path to a holder
	next := map[reflect.Type]sigSlot{}
	for changed := true; changed; {
		changed = false
		for s, sls := range edges {
			for _, sl := range sls {
				d, ok := dist[sl.typ]
				if !ok {
					continue
				}
				if old, ok := dist[s]; !ok || d+1 < old {
					dist[s] = d + 1
					next[s] = sl
					changed = true
				}
			}
		}
	}

	// witness builds a pointer to a value of type s that holds the element
	var witness func(s reflect.Type) reflect.Value
	witness = func(s reflect.Type) reflect.Value {
		if b, ok := build[s]; ok {
			return b()
		}
		v := reflect.New(s)
		sl := next[s]
		placeIn(v, sl.field, witness(sl.typ))
		return v
	}

	// embed places a value of type s in an envelope by the shortest path
	embed := func(s reflect.Type, v reflect.Value) *messaging.Envelope {
		for s != root {
			e := parent[s]
			p := reflect.New(e.parent)
			placeIn(p, e.field, v)
			s, v = e.parent, p
		}
		return v.Interface().(*messaging.Envelope)
	}

	var positions []coveragePosition
	for s, sls := range edges {
		for _, sl := range sls {
			if _, ok := dist[sl.typ]; !ok {
				continue
			}
			v := reflect.New(s)
			placeIn(v, sl.field, witness(sl.typ))
			name := fmt.Sprintf("%s.%s=%s", s.Name(), s.Field(sl.field).Name, sl.typ.Name())
			positions = append(positions, coveragePosition{name, embed(s, v)})
		}
	}
	for s, names := range fields {
		for _, f := range names {
			positions = append(positions, coveragePosition{fmt.Sprintf("%s.%s=%s", s.Name(), f, elemOf(mustField(s, f).Type).Name()), embed(s, build[s]())})
		}
	}
	sort.Slice(positions, func(i, j int) bool { return positions[i].name < positions[j].name })
	return positions
}

func mustField(s reflect.Type, name string) reflect.StructField {
	f, ok := s.FieldByName(name)
	if !ok {
		panic(fmt.Sprintf("%v has no field %s", s, name))
	}
	return f
}

// An MLDSA87 signature in any field of any type that can be decoded within an
// envelope, directly or through other values, is found. For each position
// (see [coveragePositions]) the test checks that the walk finds the
// signature, that the encoded envelope decodes and the walk finds it again,
// and that the same bytes with the signature type replaced by an unassigned
// value do not decode.
func TestEnvelopeSignatureTypeCoverage(t *testing.T) {
	target := reflect.TypeOf(protocol.MLDSA87Signature{})
	all := coveragePositions(t, func(s reflect.Type) (func() reflect.Value, []string) {
		if s != target {
			return nil, nil
		}
		return func() reflect.Value { return reflect.ValueOf(testMLDSA87Sig()) }, nil
	})

	var positions []string
	for _, p := range all {
		positions = append(positions, p.name)
		env := p.env
		t.Run(p.name, func(t *testing.T) {
			require.True(t, EnvelopeHasSignatureType(env, protocol.SignatureTypeMLDSA87), "not found")
			requireUndecodableWithoutType18(t, env)
		})
	}
	sort.Strings(positions)
	t.Logf("%d positions:\n%s", len(positions), strings.Join(positions, "\n"))

	// The positions include the ones known to hold signatures
	joined := "\n" + strings.Join(positions, "\n") + "\n"
	for _, p := range []string{
		"Envelope.Signatures=MLDSA87Signature",
		"Envelope.Transaction=Transaction",
		"Envelope.Messages=TransactionMessage",
		"Envelope.Messages=SignatureMessage",
		"Envelope.Messages=NetworkUpdate",
		"Transaction.Body=SyntheticForwardTransaction",
		"Transaction.Body=DirectoryAnchor",
		"Transaction.Body=SyntheticCreateIdentity",
		"SyntheticCreateIdentity.Accounts=SystemLedger",
		"SystemLedger.PendingUpdates=NetworkAccountUpdate",
		"SystemLedger.Anchor=DirectoryAnchor",
		"SyntheticForwardTransaction.Signatures=RemoteSignature",
		"SyntheticForwardTransaction.Transaction=Transaction",
		"RemoteSignature.Signature=MLDSA87Signature",
		"DelegatedSignature.Signature=MLDSA87Signature",
		"SignatureSet.Signatures=MLDSA87Signature",
		"NetworkAccountUpdate.Body=SyntheticForwardTransaction",
		"DirectoryAnchor.Updates=NetworkAccountUpdate",
		"SyntheticMessage.Signature=MLDSA87Signature",
		"BadSyntheticMessage.Signature=MLDSA87Signature",
		"BlockAnchor.Signature=MLDSA87Signature",
		"BlockAnchor.Anchor=SequencedMessage",
		"SequencedMessage.Message=TransactionMessage",
	} {
		require.Contains(t, joined, "\n"+p+"\n")
	}
}
