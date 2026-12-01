package routepolicy

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
)

// TestAllocationDecodeClosedUnion pins the strict group union: allocation
// groups carry an explicit sequential or balanced mode, legacy kinds never do,
// and every illegal shape fails at its schema-owned field path.
func TestAllocationDecodeClosedUnion(t *testing.T) {
	t.Run("allocation modes round trip", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			mode string
			raw  string
			want string
		}{
			{
				name: "sequential",
				mode: "sequential",
				raw:  `[{"id":"seq","name":"Sequential","kind":"allocation","mode":"sequential","members":[{"provider":"a"},{"group":"inner"}]}]`,
				want: `[{"id":"seq","name":"Sequential","kind":"allocation","mode":"sequential","members":[{"provider":"a"},{"group":"inner"}]}]`,
			},
			{
				name: "balanced",
				mode: "balanced",
				raw:  `[{"id":"bal","name":"Balanced","kind":"allocation","mode":"balanced","members":[{"group":"inner"},{"provider":"b"}]}]`,
				want: `[{"id":"bal","name":"Balanced","kind":"allocation","mode":"balanced","members":[{"group":"inner"},{"provider":"b"}]}]`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				groups, err := DecodeGroups(json.RawMessage(tc.raw), "groups")
				if err != nil {
					t.Fatalf("decode allocation group: %v", err)
				}
				if len(groups) != 1 {
					t.Fatalf("groups: got %d, want 1", len(groups))
				}
				if groups[0].Kind != KindAllocation {
					t.Fatalf("kind: got %q, want %q", groups[0].Kind, KindAllocation)
				}
				if groups[0].Mode != tc.mode {
					t.Fatalf("mode: got %q, want %q", groups[0].Mode, tc.mode)
				}
				encoded, err := json.Marshal(groups)
				if err != nil {
					t.Fatalf("marshal groups: %v", err)
				}
				if !bytes.Equal(encoded, []byte(tc.want)) {
					t.Fatalf("round trip: got %s, want %s", encoded, tc.want)
				}
				again, err := DecodeGroups(encoded, "groups")
				if err != nil {
					t.Fatalf("decode round trip: %v", err)
				}
				reencoded, err := json.Marshal(again)
				if err != nil {
					t.Fatalf("marshal round trip: %v", err)
				}
				if !bytes.Equal(reencoded, encoded) {
					t.Fatalf("second round trip: got %s, want %s", reencoded, encoded)
				}
			})
		}
	})

	t.Run("legacy kinds omit mode", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  string
		}{
			{
				name: "failover",
				raw:  `[{"id":"fail","name":"Fail","kind":"failover","members":[{"provider":"a"},{"provider":"b"}]}]`,
			},
			{
				name: "rules",
				raw:  `[{"id":"rules","name":"Rules","kind":"rules","rules":[{"id":"r1","if":"peak","then":{"provider":"a"}}],"else":{"provider":"b"}}]`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				groups, err := DecodeGroups(json.RawMessage(tc.raw), "groups")
				if err != nil {
					t.Fatalf("decode legacy group: %v", err)
				}
				if len(groups) != 1 {
					t.Fatalf("groups: got %d, want 1", len(groups))
				}
				if groups[0].Mode != "" {
					t.Fatalf("legacy %s group carries mode %q", tc.name, groups[0].Mode)
				}
				encoded, err := json.Marshal(groups)
				if err != nil {
					t.Fatalf("marshal legacy group: %v", err)
				}
				if !bytes.Equal(encoded, []byte(tc.raw)) {
					t.Fatalf("legacy encoding changed: got %s, want %s", encoded, tc.raw)
				}
				if bytes.Contains(encoded, []byte(`"mode"`)) {
					t.Fatalf("legacy group carries mode: %s", encoded)
				}
			})
		}
	})

	t.Run("closed union rejects", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			raw    string
			path   string
			reason string
		}{
			{
				name:   "missing mode",
				raw:    `[{"id":"g","kind":"allocation","members":[{"provider":"a"}]}]`,
				path:   "groups[0].mode",
				reason: "required field",
			},
			{
				name:   "null mode",
				raw:    `[{"id":"g","kind":"allocation","mode":null,"members":[{"provider":"a"}]}]`,
				path:   "groups[0].mode",
				reason: "null is not permitted",
			},
			{
				name:   "non-string mode",
				raw:    `[{"id":"g","kind":"allocation","mode":1,"members":[{"provider":"a"}]}]`,
				path:   "groups[0].mode",
				reason: "must be a string",
			},
			{
				name:   "unknown mode",
				raw:    `[{"id":"g","kind":"allocation","mode":"mystery","members":[{"provider":"a"}]}]`,
				path:   "groups[0].mode",
				reason: "unknown mode",
			},
			{
				name:   "empty mode",
				raw:    `[{"id":"g","kind":"allocation","mode":"","members":[{"provider":"a"}]}]`,
				path:   "groups[0].mode",
				reason: "unknown mode",
			},
			{
				name:   "duplicate key",
				raw:    `[{"id":"g","kind":"allocation","mode":"sequential","mode":"balanced","members":[{"provider":"a"}]}]`,
				path:   "groups",
				reason: "must be strict JSON",
			},
			{
				name:   "allocation with rules",
				raw:    `[{"id":"g","kind":"allocation","mode":"sequential","members":[{"provider":"a"}],"rules":[]}]`,
				path:   "groups[0].rules",
				reason: "not allowed for this kind",
			},
			{
				name:   "allocation with else",
				raw:    `[{"id":"g","kind":"allocation","mode":"sequential","members":[{"provider":"a"}],"else":{"provider":"b"}}]`,
				path:   "groups[0].else",
				reason: "not allowed for this kind",
			},
			{
				name:   "allocation without members",
				raw:    `[{"id":"g","kind":"allocation","mode":"sequential"}]`,
				path:   "groups[0].members",
				reason: "required field",
			},
			{
				name:   "allocation null members",
				raw:    `[{"id":"g","kind":"allocation","mode":"sequential","members":null}]`,
				path:   "groups[0].members",
				reason: "null is not permitted",
			},
			{
				name:   "allocation unknown field",
				raw:    `[{"id":"g","kind":"allocation","mode":"sequential","members":[{"provider":"a"}],"weight":1}]`,
				path:   "groups[0]",
				reason: "unknown field",
			},
			{
				name:   "allocation mixed card",
				raw:    `[{"id":"g","kind":"allocation","mode":"sequential","members":[{"provider":"a","group":"inner"}]}]`,
				path:   "groups[0].members[0]",
				reason: "must contain exactly one of provider or group",
			},
			{
				name:   "failover with mode",
				raw:    `[{"id":"g","kind":"failover","mode":"sequential","members":[{"provider":"a"}]}]`,
				path:   "groups[0].mode",
				reason: "not allowed for this kind",
			},
			{
				name:   "rules with mode",
				raw:    `[{"id":"g","kind":"rules","mode":"balanced","rules":[{"id":"r1","if":"peak","then":{"provider":"a"}}],"else":{"provider":"b"}}]`,
				path:   "groups[0].mode",
				reason: "not allowed for this kind",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := DecodeGroups(json.RawMessage(tc.raw), "groups")
				var ve *ValidationError
				if !errors.As(err, &ve) {
					t.Fatalf("expected *ValidationError, got %T: %v", err, err)
				}
				if ve.Path != tc.path || ve.Reason != tc.reason {
					t.Fatalf("error: got %s: %s, want %s: %s", ve.Path, ve.Reason, tc.path, tc.reason)
				}
			})
		}
	})
}
