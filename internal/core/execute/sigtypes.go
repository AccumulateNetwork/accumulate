// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package execute

import (
	"fmt"
	"reflect"
	"strings"

	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// gatedWireElement is a value that an envelope may hold only from an executor
// version on, because the release before that version cannot decode it. The
// envelope check rejects an envelope that holds one, before the version, as
// that release rejects it: as an envelope that fails to decode.
type gatedWireElement struct {
	// match returns the element's description if v is the element.
	match func(v any) (string, bool)

	// enabled returns true if the version enables the element.
	enabled func(protocol.ExecutorVersion) bool

	// dnUpdate is true if the element is also allowed in a key page update
	// that a network account update from the Directory Network carries, once
	// the partition has received the activation of the element's version (see
	// [CheckEnvelopeWireElements]).
	dnUpdate bool
}

// gatedWireElements lists the wire elements added after a release, each with
// the check for its activating version:
//   - MLDSA87 signatures from V2Starbase (AIP-057 section 9);
//   - SLHDSAShake256s signatures from V2Wallops (AIP-061 section 10);
//   - the SetSignaturePolicy key page operation from V2Wallops (AIP-058
//     sections 3.3 and 8);
//   - executor versions above V2Wallops from V2Wallops: the release before
//     V2Wallops names 11 VNext and does not decode a higher value.
//
// The fields AIP-058 adds to KeyBook and AuthoritySignature are not listed:
// they decode from the data the release before V2Wallops keeps as extra data
// (they are trailing fields), so every release decodes the same bytes.
var gatedWireElements = []gatedWireElement{
	{match: matchSignatureType(protocol.SignatureTypeMLDSA87), enabled: protocol.ExecutorVersion.V2StarbaseEnabled},
	{match: matchSignatureType(protocol.SignatureTypeSLHDSAShake256s), enabled: protocol.ExecutorVersion.V2WallopsEnabled},
	{match: matchKeyPageOperation(protocol.KeyPageOperationTypeSetSignaturePolicy), enabled: protocol.ExecutorVersion.V2WallopsEnabled, dnUpdate: true},
	{match: matchExecutorVersionAbove(protocol.ExecutorVersionV2Wallops), enabled: protocol.ExecutorVersion.V2WallopsEnabled},
}

func matchSignatureType(typ protocol.SignatureType) func(any) (string, bool) {
	return func(v any) (string, bool) {
		sig, ok := v.(protocol.Signature)
		if !ok || sig.Type() != typ {
			return "", false
		}
		return fmt.Sprintf("signature type %v", typ), true
	}
}

func matchKeyPageOperation(typ protocol.KeyPageOperationType) func(any) (string, bool) {
	return func(v any) (string, bool) {
		op, ok := v.(protocol.KeyPageOperation)
		if !ok || op.Type() != typ {
			return "", false
		}
		return fmt.Sprintf("key page operation %v", typ), true
	}
}

func matchExecutorVersionAbove(max protocol.ExecutorVersion) func(any) (string, bool) {
	return func(v any) (string, bool) {
		ver, ok := v.(protocol.ExecutorVersion)
		if !ok || ver <= max {
			return "", false
		}
		return fmt.Sprintf("executor version %v", ver), true
	}
}

// CheckEnvelopeSignatureTypes applies [CheckEnvelopeWireElements] with no
// version pending.
func CheckEnvelopeSignatureTypes(version protocol.ExecutorVersion, envelope *messaging.Envelope) error {
	return CheckEnvelopeWireElements(version, version, envelope)
}

// CheckEnvelopeWireElements returns an error if the envelope holds, anywhere,
// a wire element that the active executor version does not yet enable (see
// [gatedWireElements]). The error rejects the envelope as a whole, before any
// of its messages is validated or executed, which is the outcome of an
// envelope that fails to decode. Both executor generations call it first in
// Validate and in Block.Process.
//
// There is one exception (AIP-058 sections 3.3 and 8). A SetSignaturePolicy
// operation of an UpdateKeyPage that a network account update carries, in a
// synthetic message sequenced from the Directory Network, is allowed when the
// pending version enables it: the partition has applied the Directory
// Network's activation of V2Wallops in the block being executed. A partition
// receives that activation only from the Directory Network, and a version is
// activated only once every node runs a release that supports it, so no node
// that cannot decode the operation remains. Whether the update is authentic is
// then decided as for any synthetic message, and only an authentic network
// update applies the operation before V2Wallops (see the internal delivery
// check of SetSignaturePolicy).
func CheckEnvelopeWireElements(active, pending protocol.ExecutorVersion, envelope *messaging.Envelope) error {
	var gated []*gatedWireElement
	for i := range gatedWireElements {
		if !gatedWireElements[i].enabled(active) {
			gated = append(gated, &gatedWireElements[i])
		}
	}
	if len(gated) == 0 || envelope == nil {
		return nil
	}
	w := &sigTypeWalker{elements: gated, pending: pending, seen: map[sigTypeVisit]bool{}}
	if w.walk(reflect.ValueOf(envelope)) {
		return errors.BadRequest.WithFormat("unsupported %s", w.found)
	}
	return nil
}

// EnvelopeHasSignatureType returns true if any value reachable from the
// envelope is a signature of the given type. It walks every exported field,
// pointer, slice, array, map and interface value, so it reaches signatures in
// the envelope's signatures, in messages, in transactions and transaction
// bodies, and in anything those hold, at any depth.
func EnvelopeHasSignatureType(envelope *messaging.Envelope, typ protocol.SignatureType) bool {
	if envelope == nil {
		return false
	}
	w := &sigTypeWalker{
		elements: []*gatedWireElement{{match: matchSignatureType(typ)}},
		seen:     map[sigTypeVisit]bool{},
	}
	return w.walk(reflect.ValueOf(envelope))
}

type sigTypeVisit struct {
	typ reflect.Type
	ptr uintptr
}

type sigTypeWalker struct {
	elements []*gatedWireElement
	pending  protocol.ExecutorVersion
	found    string
	seen     map[sigTypeVisit]bool

	// dnUpdateOps are the key page operations at the positions of the
	// exception of [CheckEnvelopeWireElements].
	dnUpdateOps map[protocol.KeyPageOperation]bool
}

func (w *sigTypeWalker) isMatch(v reflect.Value) bool {
	if !v.CanInterface() {
		return false
	}
	x := v.Interface()
	for _, e := range w.elements {
		name, ok := e.match(x)
		if !ok {
			continue
		}
		if e.dnUpdate && e.enabled(w.pending) {
			if op, ok := x.(protocol.KeyPageOperation); ok && w.dnUpdateOps[op] {
				continue
			}
		}
		w.found = name
		return true
	}
	return false
}

// noteDNUpdate records the key page operations of a synthetic message that
// carries a network account update sequenced from the Directory Network.
func (w *sigTypeWalker) noteDNUpdate(v reflect.Value) {
	if !v.CanInterface() {
		return
	}
	syn, ok := v.Interface().(*messaging.SyntheticMessage)
	if !ok || syn == nil {
		return
	}
	seq, ok := syn.Message.(*messaging.SequencedMessage)
	if !ok || seq == nil || seq.Source == nil {
		return
	}
	if id, ok := protocol.ParsePartitionUrl(seq.Source); !ok || !strings.EqualFold(id, protocol.Directory) {
		return
	}
	update, ok := seq.Message.(*messaging.NetworkUpdate)
	if !ok || update == nil {
		return
	}
	for _, account := range update.Accounts {
		if account == nil {
			continue
		}
		body, ok := account.Body.(*protocol.UpdateKeyPage)
		if !ok || body == nil {
			continue
		}
		for _, op := range body.Operation {
			if op == nil {
				continue
			}
			if w.dnUpdateOps == nil {
				w.dnUpdateOps = map[protocol.KeyPageOperation]bool{}
			}
			w.dnUpdateOps[op] = true
		}
	}
}

// holdsNothing returns true for types that cannot hold a signature: scalars
// and strings, and arrays and slices of them.
func holdsNothing(t reflect.Type) bool {
	if t == executorVersionType {
		return false
	}
	switch t.Kind() {
	case reflect.Array, reflect.Slice:
		return holdsNothing(t.Elem())
	case reflect.Interface, reflect.Pointer, reflect.Struct, reflect.Map:
		return false
	default:
		return true
	}
}

// walk visits v and everything it holds. It expects a decoded envelope, which
// is a tree; pointer cycles are tolerated, but a map or slice that contains
// itself is not supported.
func (w *sigTypeWalker) walk(v reflect.Value) bool {
	if !v.IsValid() || holdsNothing(v.Type()) {
		return false
	}

	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return false
		}
		return w.walk(v.Elem())

	case reflect.Pointer:
		if v.IsNil() {
			return false
		}
		key := sigTypeVisit{v.Type(), v.Pointer()}
		if w.seen[key] {
			return false
		}
		w.seen[key] = true
		if w.isMatch(v) {
			return true
		}
		w.noteDNUpdate(v)
		return w.walk(v.Elem())

	case reflect.Struct:
		if v.CanAddr() && w.isMatch(v.Addr()) {
			return true
		}
		if w.isMatch(v) {
			return true
		}
		t := v.Type()
		for i := 0; i < t.NumField(); i++ {
			if !t.Field(i).IsExported() {
				continue
			}
			if w.walk(v.Field(i)) {
				return true
			}
		}
		return false

	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			if w.walk(v.Index(i)) {
				return true
			}
		}
		return false

	case reflect.Map:
		it := v.MapRange()
		for it.Next() {
			if w.walk(it.Key()) || w.walk(it.Value()) {
				return true
			}
		}
		return false

	default:
		return w.isMatch(v)
	}
}

var executorVersionType = reflect.TypeOf(protocol.ExecutorVersion(0))
