// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package execute

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

func testSetSignaturePolicy() *protocol.SetSignaturePolicyKeyPageOperation {
	return &protocol.SetSignaturePolicyKeyPageOperation{
		Accepted: []protocol.SignatureFamily{protocol.SignatureFamilyEd25519, protocol.SignatureFamilyMLDSA},
		Required: []protocol.SignatureFamily{protocol.SignatureFamilyMLDSA},
	}
}

// requireRejectedBeforeWallops checks that the envelope is rejected as a whole
// at V2Starbase, including when V2Wallops is pending, and passes at V2Wallops.
func requireRejectedBeforeWallops(t *testing.T, env *messaging.Envelope, text string) {
	t.Helper()
	for _, v := range []protocol.ExecutorVersion{protocol.ExecutorVersionV2Kourou, protocol.ExecutorVersionV2Starbase} {
		for _, pending := range []protocol.ExecutorVersion{v, protocol.ExecutorVersionV2Wallops} {
			err := CheckEnvelopeWireElements(v, pending, env)
			require.ErrorIs(t, err, errors.BadRequest, "%v pending %v", v, pending)
			require.ErrorContains(t, err, text)
		}
	}
	require.NoError(t, CheckEnvelopeWireElements(protocol.ExecutorVersionV2Wallops, protocol.ExecutorVersionV2Wallops, env))
}

// A SetSignaturePolicy operation in any field of any type that can be decoded
// within an envelope is found, and the envelope is rejected before V2Wallops.
// For each position the encoded envelope decodes, the operation is found
// again, and the same bytes with the operation type replaced by an unassigned
// value do not decode, as they do not for the release before V2Wallops, which
// does not know type 8.
func TestEnvelopeSetSignaturePolicyCoverage(t *testing.T) {
	target := reflect.TypeOf(protocol.SetSignaturePolicyKeyPageOperation{})
	all := coveragePositions(t, func(s reflect.Type) (func() reflect.Value, []string) {
		if s != target {
			return nil, nil
		}
		return func() reflect.Value { return reflect.ValueOf(testSetSignaturePolicy()) }, nil
	})

	opBytes, err := testSetSignaturePolicy().MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, []byte{0x01, byte(protocol.KeyPageOperationTypeSetSignaturePolicy)}, opBytes[:2])

	var positions []string
	for _, p := range all {
		positions = append(positions, p.name)
		env := p.env
		t.Run(p.name, func(t *testing.T) {
			requireRejectedBeforeWallops(t, env, "unsupported key page operation setSignaturePolicy")

			raw, err := env.MarshalBinary()
			require.NoError(t, err)
			decoded := new(messaging.Envelope)
			require.NoError(t, decoded.UnmarshalBinary(raw))
			requireRejectedBeforeWallops(t, decoded, "unsupported key page operation setSignaturePolicy")

			i := bytes.Index(raw, opBytes)
			require.GreaterOrEqual(t, i, 0, "encoded operation not found")
			old := bytes.Clone(raw)
			old[i+1] = 0x7f
			require.Error(t, new(messaging.Envelope).UnmarshalBinary(old))
		})
	}
	t.Logf("%d positions:\n%s", len(positions), strings.Join(positions, "\n"))

	joined := "\n" + strings.Join(positions, "\n") + "\n"
	for _, p := range []string{
		"UpdateKeyPage.Operation=SetSignaturePolicyKeyPageOperation",
		"Transaction.Body=UpdateKeyPage",
		"NetworkAccountUpdate.Body=UpdateKeyPage",
		"NetworkUpdate.Accounts=NetworkAccountUpdate",
		"DirectoryAnchor.Updates=NetworkAccountUpdate",
		"SystemLedger.PendingUpdates=NetworkAccountUpdate",
		"SyntheticForwardTransaction.Transaction=Transaction",
		"SequencedMessage.Message=NetworkUpdate",
	} {
		require.Contains(t, joined, "\n"+p+"\n")
	}
}

// setExecutorVersions sets every executor version reachable from v to x.
func setExecutorVersions(v reflect.Value, x protocol.ExecutorVersion) {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if !v.IsNil() {
			setExecutorVersions(v.Elem(), x)
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				setExecutorVersions(v.Field(i), x)
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			setExecutorVersions(v.Index(i), x)
		}
	default:
		if v.Type() == executorVersionType && v.CanSet() {
			v.SetUint(uint64(x))
		}
	}
}

// An executor version above V2Wallops in any field of any type that can be
// decoded within an envelope is found, and the envelope is rejected before
// V2Wallops. The release before V2Wallops decodes 11 (as VNext) and nothing
// above: for each position the encoded envelope decodes, and the same envelope
// with the version replaced by an unassigned value does not.
func TestEnvelopeExecutorVersionCoverage(t *testing.T) {
	above := protocol.ExecutorVersionV2Wallops + 1
	require.Equal(t, protocol.ExecutorVersionVNext, above)
	var check protocol.ExecutorVersion
	require.False(t, check.SetEnumValue(uint64(above+1)))

	all := coveragePositions(t, func(s reflect.Type) (func() reflect.Value, []string) {
		var names []string
		for i := 0; i < s.NumField(); i++ {
			f := s.Field(i)
			if f.IsExported() && elemOf(f.Type) == executorVersionType {
				names = append(names, f.Name)
			}
		}
		if len(names) == 0 {
			return nil, nil
		}
		return func() reflect.Value {
			v := reflect.New(s)
			setExecutorVersions(v, above)
			for _, n := range names {
				f := v.Elem().FieldByName(n)
				if f.Kind() == reflect.Slice {
					f.Set(reflect.MakeSlice(f.Type(), 1, 1))
					f.Index(0).SetUint(uint64(above))
				}
			}
			return v
		}, names
	})

	var positions []string
	for _, p := range all {
		positions = append(positions, p.name)
		env := p.env
		t.Run(p.name, func(t *testing.T) {
			requireRejectedBeforeWallops(t, env, "unsupported executor version vnext")

			raw, err := env.MarshalBinary()
			require.NoError(t, err)
			decoded := new(messaging.Envelope)
			require.NoError(t, decoded.UnmarshalBinary(raw))
			requireRejectedBeforeWallops(t, decoded, "unsupported executor version vnext")

			// V2Wallops itself (11) is allowed at every version
			setExecutorVersions(reflect.ValueOf(decoded), protocol.ExecutorVersionV2Wallops)
			require.NoError(t, CheckEnvelopeWireElements(protocol.ExecutorVersionV2Starbase, protocol.ExecutorVersionV2Starbase, decoded))

			setExecutorVersions(reflect.ValueOf(decoded), above+1)
			raw, err = decoded.MarshalBinary()
			require.NoError(t, err)
			require.Error(t, new(messaging.Envelope).UnmarshalBinary(raw))
		})
	}
	t.Logf("%d positions:\n%s", len(positions), strings.Join(positions, "\n"))

	joined := "\n" + strings.Join(positions, "\n") + "\n"
	for _, p := range []string{
		"ActivateProtocolVersion.Version=ExecutorVersion",
		"DidUpdateExecutorVersion.Version=ExecutorVersion",
		"SystemLedger.ExecutorVersion=ExecutorVersion",
		"PartitionExecutorVersion.Version=ExecutorVersion",
	} {
		require.Contains(t, joined, "\n"+p+"\n")
	}
}

// Before V2Wallops, a SetSignaturePolicy operation is allowed only in a key
// page update that a network account update carries, in a synthetic message
// sequenced from the Directory Network, and only while V2Wallops is pending
// (AIP-058 sections 3.3 and 8).
func TestEnvelopeSetSignaturePolicyNetworkUpdate(t *testing.T) {
	dn := protocol.PartitionUrl(protocol.Directory)
	bvn := protocol.PartitionUrl("BVN0")
	starbase, wallops := protocol.ExecutorVersionV2Starbase, protocol.ExecutorVersionV2Wallops

	update := func(body protocol.TransactionBody) *messaging.NetworkUpdate {
		return &messaging.NetworkUpdate{Accounts: []*protocol.NetworkAccountUpdate{
			{Name: protocol.Ledger, Body: &protocol.WriteData{}},
			{Name: protocol.Operators, Body: body},
		}}
	}
	policy := func() protocol.TransactionBody {
		return &protocol.UpdateKeyPage{Operation: []protocol.KeyPageOperation{
			&protocol.AddKeyOperation{Entry: protocol.KeySpecParams{KeyHash: []byte{1}}},
			testSetSignaturePolicy(),
		}}
	}
	synthetic := func(source *url.URL, msg messaging.Message) *messaging.SyntheticMessage {
		return &messaging.SyntheticMessage{
			Message:   &messaging.SequencedMessage{Source: source, Destination: bvn, Number: 1, Message: msg},
			Signature: &protocol.ED25519Signature{},
			Proof:     &protocol.AnnotatedReceipt{},
		}
	}
	envelope := func(msgs ...messaging.Message) *messaging.Envelope {
		return &messaging.Envelope{Messages: msgs}
	}
	userTxn := &messaging.TransactionMessage{Transaction: &protocol.Transaction{
		Header: protocol.TransactionHeader{Principal: protocol.AccountUrl("alice", "book", "1")},
		Body:   policy(),
	}}

	allowed := envelope(synthetic(dn, update(policy())))
	require.NoError(t, CheckEnvelopeWireElements(starbase, wallops, allowed))
	require.NoError(t, CheckEnvelopeWireElements(wallops, wallops, allowed))
	require.ErrorContains(t, CheckEnvelopeWireElements(starbase, starbase, allowed), "unsupported key page operation setSignaturePolicy")

	// Two updates from the Directory Network in one envelope
	require.NoError(t, CheckEnvelopeWireElements(starbase, wallops, envelope(
		synthetic(dn, update(policy())),
		synthetic(dn, update(policy())))))

	// The source of the sequenced message is the Directory Network's
	// partition URL or an account of it, as for any synthetic message
	require.NoError(t, CheckEnvelopeWireElements(starbase, wallops, envelope(synthetic(dn.JoinPath(protocol.Ledger), update(policy())))))

	cases := map[string]*messaging.Envelope{
		"from a BVN":     envelope(synthetic(bvn, update(policy()))),
		"without source": envelope(synthetic(nil, update(policy()))),
		"not synthetic":  envelope(update(policy())),
		"not sequenced": envelope(&messaging.SyntheticMessage{
			Message:   update(policy()),
			Signature: &protocol.ED25519Signature{},
		}),
		"in a user transaction":              envelope(userTxn),
		"in a transaction from the DN":       envelope(synthetic(dn, &messaging.TransactionMessage{Transaction: userTxn.Transaction})),
		"forwarded in a network update body": envelope(synthetic(dn, update(&protocol.SyntheticForwardTransaction{Transaction: userTxn.Transaction}))),
		"in a directory anchor": envelope(synthetic(dn, &messaging.TransactionMessage{Transaction: &protocol.Transaction{
			Header: protocol.TransactionHeader{Principal: dn},
			Body:   &protocol.DirectoryAnchor{Updates: []protocol.NetworkAccountUpdate{{Name: protocol.Operators, Body: policy()}}},
		}})),
		"block anchor from the DN": envelope(&messaging.BlockAnchor{
			Signature: &protocol.ED25519Signature{},
			Anchor:    &messaging.SequencedMessage{Source: dn, Destination: bvn, Number: 1, Message: update(policy())},
		}),
		"with another in a user transaction": envelope(synthetic(dn, update(policy())), userTxn),
		"with an executor version above V2Wallops": envelope(synthetic(dn, &messaging.NetworkUpdate{Accounts: []*protocol.NetworkAccountUpdate{
			{Name: protocol.Operators, Body: policy()},
			{Body: &protocol.ActivateProtocolVersion{Version: protocol.ExecutorVersionVNext}},
		}})),
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) {
			for _, pending := range []protocol.ExecutorVersion{starbase, wallops} {
				require.ErrorIs(t, CheckEnvelopeWireElements(starbase, pending, env), errors.BadRequest, "pending %v", pending)
			}
			require.NoError(t, CheckEnvelopeWireElements(wallops, wallops, env))

			// The same after encoding and decoding
			raw, err := env.MarshalBinary()
			require.NoError(t, err)
			decoded := new(messaging.Envelope)
			require.NoError(t, decoded.UnmarshalBinary(raw))
			require.ErrorIs(t, CheckEnvelopeWireElements(starbase, wallops, decoded), errors.BadRequest)
		})
	}

	// The allowed envelope after encoding and decoding
	raw, err := allowed.MarshalBinary()
	require.NoError(t, err)
	decoded := new(messaging.Envelope)
	require.NoError(t, decoded.UnmarshalBinary(raw))
	require.NoError(t, CheckEnvelopeWireElements(starbase, wallops, decoded))
	require.Error(t, CheckEnvelopeWireElements(starbase, starbase, decoded))
}
