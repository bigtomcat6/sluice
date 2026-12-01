package verify

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hard-audit-v3-go/internal/contract"
	"os"
	"strconv"
	"testing"
)

// Test-only projection runner: no operational executable, descriptor transport,
// admission or callbacks in the pure engine. The explicit corpus is generated
// from fresh source-hashed synthetic snapshots by the test-only Python oracle.
func TestDifferentialProjection(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/semantic-vectors.cj2")
	if err != nil {
		t.Fatal(err)
	}
	type patch struct {
		Path   []string
		Value  json.RawMessage
		Member string
	}
	var corpus struct {
		Bases map[string]struct{ Bundle, Registry, Observation string }
		Rows  []struct {
			Name, CaseID, WireMutation                        string
			EnvelopePatches, DocumentPatches, RegistryPatches []patch
			ExpectedProjection                                json.RawMessage
			CryptoCompatibility                               bool
		}
	}
	if json.Unmarshal(raw, &corpus) != nil || len(corpus.Rows) < 5 {
		t.Fatal("explicit corpus required")
	}
	for _, row := range corpus.Rows {
		t.Run(row.Name, func(t *testing.T) {
			base := corpus.Bases[row.CaseID]
			bundle, err := base64.StdEncoding.Strict().DecodeString(base.Bundle)
			if err != nil {
				t.Fatal(err)
			}
			registry, err := base64.StdEncoding.Strict().DecodeString(base.Registry)
			if err != nil {
				t.Fatal(err)
			}
			obs, err := base64.StdEncoding.Strict().DecodeString(base.Observation)
			if err != nil {
				t.Fatal(err)
			}
			v := registryValue(t, bundle)
			for _, p := range row.EnvelopePatches {
				v = patchValue(t, v, p.Path, registryValue(t, p.Value))
			}
			for _, p := range row.DocumentPatches {
				members, _ := v.Get("members")
				mm, _ := members.Array()
				for i, m := range mm {
					if valueString(m, "logical_name") == p.Member {
						raw, err := base64.StdEncoding.Strict().DecodeString(valueString(m, "data_base64"))
						if err != nil {
							t.Fatal(err)
						}
						doc := patchValue(t, registryValue(t, raw), p.Path, registryValue(t, p.Value))
						data := registryBytes(t, doc)
						mm[i] = registrySet(m, []string{"data_base64"}, contract.StringValue(base64.StdEncoding.EncodeToString(data)))
					}
				}
				v = registrySet(v, []string{"members"}, contract.ArrayValue(mm))
			}
			bundle = registryBytes(t, v)
			switch row.WireMutation {
			case "LF":
				bundle = append(bundle, '\n')
			case "TRUNCATED":
				bundle = bundle[:len(bundle)-1]
			case "DUPLICATE":
				bundle = append([]byte(`{"format":"HARD_AUDIT_BYTE_BUNDLE",`), bundle[1:]...)
			}
			rv := registryValue(t, registry)
			for _, p := range row.RegistryPatches {
				rv = patchValue(t, rv, p.Path, registryValue(t, p.Value))
			}
			registry = registryBytes(t, rv)
			expected := []byte(row.ExpectedProjection)
			var o Observation
			if json.Unmarshal(obs, &o) != nil {
				t.Fatal("observation")
			}
			r, code := NewRegistry(registry, sha256.Sum256(registry), o)
			if code != "" {
				t.Fatal("invalid differential authority", code)
			}
			got := projectionJSON(t, Project(VerifyBundle(bundle, r)))
			if row.CryptoCompatibility {
				b, code := contract.ParseBundle(bundle)
				if code != "" {
					t.Fatal(code)
				}
				var signatures contract.Ed25519Signatures
				var payload []byte
				for _, member := range b.Members {
					if member.LogicalName == "signatures.json" {
						decodeTest(t, member.Data, &signatures)
					}
					if member.LogicalName == "go-boundary.json" {
						payload = member.Data
					}
				}
				pub, err := base64.StdEncoding.Strict().DecodeString(signatures.PublicKey)
				if err != nil {
					t.Fatal(err)
				}
				sig, err := base64.StdEncoding.Strict().DecodeString(signatures.Proofs[1].Signature)
				if err != nil {
					t.Fatal(err)
				}
				message := append([]byte("T18_GO_SIGNED_PAYLOAD_V2\x00"), payload...)
				if !bytes.Equal(sig, identityRTest(message)) || !ed25519.Verify(pub, message, sig) {
					t.Fatal("actual stdlib compatibility observation changed")
				}
				fmt.Println(`GO_COMPATIBILITY {"name":"` + row.Name + `","go_stdlib_accepted":true,"reference_accepted":false,"status":"BLOCKED_GO_ED25519_REFERENCE_COMPATIBILITY"}`)
			}
			proof, _ := json.Marshal(map[string]json.RawMessage{"name": json.RawMessage(fmt.Sprintf("%q", row.Name)), "projection": got})
			fmt.Println("GO_PROJECTION " + string(proof))
			if !bytes.Equal(expected, got) {
				t.Fatalf("semantic discrepancy\ngot %s\nwant %s", got, expected)
			}
		})
	}
}

func patchValue(t *testing.T, v contract.Value, path []string, x contract.Value) contract.Value {
	t.Helper()
	if len(path) == 0 {
		return x
	}
	if a, ok := v.Array(); ok {
		i, err := strconv.Atoi(path[0])
		if err != nil || i < 0 || i >= len(a) {
			t.Fatal("mutation index")
		}
		a[i] = patchValue(t, a[i], path[1:], x)
		return contract.ArrayValue(a)
	}
	o, ok := v.Object()
	if !ok {
		t.Fatal("mutation object")
	}
	o[path[0]] = patchValue(t, o[path[0]], path[1:], x)
	return contract.ObjectValue(o)
}
