package control

import (
	"encoding/json"
	"strings"
	"testing"
)

func allocationRegressionRaw(t *testing.T) []byte {
	t.Helper()
	_, raw := allocationBoundarySnapshotRaw(t)
	return raw
}

func allocationRegressionRoot(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	return root
}

func allocationRegressionDecode(t *testing.T, root map[string]any) error {
	t.Helper()
	raw, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	_, err = DecodeSnapshot(raw, CoreBuild{"dev", "none"})
	return err
}

func allocationRegressionClone(t *testing.T, value map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func allocationRegressionPreview(root map[string]any) map[string]any {
	return root["selections"].([]any)[0].(map[string]any)["allocation"].(map[string]any)
}

func allocationRegressionRulesNode(root map[string]any) map[string]any {
	return allocationTreeItem(root)["children"].([]any)[0].(map[string]any)
}

func allocationRegressionProviderNode(root map[string]any) map[string]any {
	return allocationRegressionRulesNode(root)["children"].([]any)[0].(map[string]any)
}

func allocationRegressionPath(root map[string]any) map[string]any {
	return allocationObservation(root)["path"].(map[string]any)
}

func TestAllocationSnapshotRawClosedUnion(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(map[string]any)
	}{
		{"node future field", func(root map[string]any) {
			allocationTreeItem(root)["future"] = true
		}},
		{"trace future field", func(root map[string]any) {
			trace := allocationRegressionRulesNode(root)["conditions"].([]any)[0].(map[string]any)["trace"].(map[string]any)
			trace["future"] = true
		}},
		{"nested trace future field", func(root map[string]any) {
			trace := allocationRegressionRulesNode(root)["conditions"].([]any)[0].(map[string]any)["trace"].(map[string]any)
			child := trace["children"].([]any)[0].(map[string]any)
			child["future"] = true
		}},
		{"provider mode empty", func(root map[string]any) {
			allocationRegressionProviderNode(root)["mode"] = ""
		}},
		{"provider with child", func(root map[string]any) {
			provider := allocationRegressionProviderNode(root)
			child := allocationRegressionClone(t, provider)
			child["key"] = "route[0]/member[0]/rule[0]/child"
			provider["children"] = []any{child}
		}},
		{"card provider and empty group", func(root map[string]any) {
			allocationRegressionProviderNode(root)["card"] = map[string]any{"provider": "p1", "group": ""}
		}},
		{"scope load future field", func(root map[string]any) {
			allocationRegressionPreview(root)["loads"] = []any{map[string]any{
				"node_key": "route[0]", "known": true,
				"provider": map[string]any{"concurrency": nil, "effective": nil, "future": 0},
				"model":    map[string]any{"concurrency": nil, "effective": nil},
			}}
		}},
		{"decision future field", func(root map[string]any) {
			allocationRegressionPreview(root)["decisions"] = []any{map[string]any{
				"node_key": "route[0]", "member_key": "m", "comparison": "ratio", "future": true,
			}}
		}},
		{"path step future field", func(root map[string]any) {
			allocationRegressionPath(root)["source"].([]any)[0].(map[string]any)["future"] = true
		}},
		{"path member future field", func(root map[string]any) {
			allocationRegressionPath(root)["nodes"].([]any)[0].(map[string]any)["member"].(map[string]any)["future"] = true
		}},
		{"attempt future field", func(root map[string]any) {
			allocationObservation(root)["attempts"].([]any)[0].(map[string]any)["future"] = true
		}},
		{"wait future field", func(root map[string]any) {
			allocationObservation(root)["waits"] = []any{map[string]any{
				"attempt": 1, "kind": "capacity", "elapsed_ms": nil, "future": true,
			}}
		}},
		{"nested case alias scope load", func(root map[string]any) {
			allocationRegressionPreview(root)["loads"] = []any{map[string]any{
				"node_key": "route[0]", "known": true,
				"provider": map[string]any{"Concurrency": "0", "effective": nil},
				"model":    map[string]any{"concurrency": nil, "effective": nil},
			}}
		}},
		{"selection allocation null", func(root map[string]any) {
			root["selections"].([]any)[0].(map[string]any)["allocation"] = nil
		}},
		{"session allocation null", func(root map[string]any) {
			root["sessions"].([]any)[0].(map[string]any)["allocation"] = nil
		}},
		{"request allocation null", func(root map[string]any) {
			root["recent_requests"].([]any)[0].(map[string]any)["allocation"] = nil
		}},
		{"selection allocation case alias null", func(root map[string]any) {
			selection := root["selections"].([]any)[0].(map[string]any)
			delete(selection, "allocation")
			selection["Allocation"] = nil
		}},
		{"session allocation case alias present", func(root map[string]any) {
			session := root["sessions"].([]any)[0].(map[string]any)
			allocation := session["allocation"]
			delete(session, "allocation")
			session["Allocation"] = allocation
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := allocationRegressionRoot(t, allocationRegressionRaw(t))
			tc.edit(root)
			if err := allocationRegressionDecode(t, root); err == nil {
				t.Fatal("closed allocation field was accepted")
			}
		})
	}
}

func TestAllocationSnapshotDuplicateAllocationKeys(t *testing.T) {
	base := string(allocationRegressionRaw(t))
	for _, tc := range []struct {
		name string
		from string
		to   string
	}{
		{
			name: "future then escaped allocation",
			from: `"kind":"allocation"`,
			to:   `"kind":"future","k\u0069nd":"allocation"`,
		},
		{
			name: "escaped allocation then future",
			from: `"kind":"allocation"`,
			to:   `"k\u0069nd":"allocation","kind":"future"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Replace(base, tc.from, tc.to, 1)
			if raw == base {
				t.Fatal("fixture did not contain the raw key")
			}
			if _, err := DecodeSnapshot([]byte(raw), CoreBuild{"dev", "none"}); err == nil {
				t.Fatal("duplicate decoded allocation key was accepted")
			}
		})
	}
}

func TestAllocationSnapshotPathIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*testing.T, map[string]any)
	}{
		{"same node twice", func(t *testing.T, root map[string]any) {
			path := allocationRegressionPath(root)
			nodes := path["nodes"].([]any)
			path["nodes"] = append(nodes, allocationRegressionClone(t, nodes[0].(map[string]any)))
		}},
		{"same group different node", func(t *testing.T, root map[string]any) {
			path := allocationRegressionPath(root)
			nodes := path["nodes"].([]any)
			duplicate := allocationRegressionClone(t, nodes[0].(map[string]any))
			duplicate["node_key"] = "route[0]/member[1]"
			path["nodes"] = append(nodes, duplicate)
		}},
		{"same node different group", func(t *testing.T, root map[string]any) {
			path := allocationRegressionPath(root)
			nodes := path["nodes"].([]any)
			duplicate := allocationRegressionClone(t, nodes[0].(map[string]any))
			duplicate["group_id"] = "branch"
			path["nodes"] = append(nodes, duplicate)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := allocationRegressionRoot(t, allocationRegressionRaw(t))
			tc.edit(t, root)
			if err := allocationRegressionDecode(t, root); err == nil {
				t.Fatal("duplicate path identity was accepted")
			}
		})
	}

	t.Run("distinct group and node accepted", func(t *testing.T) {
		root := allocationRegressionRoot(t, allocationRegressionRaw(t))
		path := allocationRegressionPath(root)
		nodes := path["nodes"].([]any)
		second := allocationRegressionClone(t, nodes[0].(map[string]any))
		second["node_key"] = "route[0]/member[1]"
		second["group_id"] = "branch"
		path["nodes"] = append(nodes, second)
		if err := allocationRegressionDecode(t, root); err != nil {
			t.Fatalf("distinct path identities rejected: %v", err)
		}
	})
}

func TestAllocationSnapshotTreeAncestorCycles(t *testing.T) {
	t.Run("ancestor group rejected", func(t *testing.T) {
		root := allocationRegressionRoot(t, allocationRegressionRaw(t))
		child := allocationRegressionRulesNode(root)
		child["group_id"] = "alloc"
		child["card"] = map[string]any{"group": "alloc"}
		if err := allocationRegressionDecode(t, root); err == nil {
			t.Fatal("ancestor group cycle was accepted")
		}
	})

	t.Run("sibling reuse accepted", func(t *testing.T) {
		root := allocationRegressionRoot(t, allocationRegressionRaw(t))
		parent := allocationTreeItem(root)
		child := parent["children"].([]any)[0].(map[string]any)
		sibling := allocationRegressionClone(t, child)
		sibling["key"] = "route[0]/member[1]"
		sibling["source"].([]any)[2] = map[string]any{"kind": "member", "index": 1}
		parent["children"] = append(parent["children"].([]any), sibling)
		if err := allocationRegressionDecode(t, root); err != nil {
			t.Fatalf("legal sibling group reuse rejected: %v", err)
		}
	})
}

func TestAllocationSnapshotLoadKnown(t *testing.T) {
	loads := func(known bool, provider, model map[string]any) func(map[string]any) {
		return func(root map[string]any) {
			allocationRegressionPreview(root)["loads"] = []any{map[string]any{
				"node_key": "route[0]", "known": known,
				"provider": provider, "model": model,
			}}
		}
	}
	for _, tc := range []struct {
		name string
		edit func(map[string]any)
	}{
		{"provider unknown zero", loads(false,
			map[string]any{"concurrency": "0", "effective": "0"},
			map[string]any{"concurrency": nil, "effective": nil})},
		{"model unknown zero", loads(false,
			map[string]any{"concurrency": nil, "effective": nil},
			map[string]any{"concurrency": "0", "effective": "0"})},
		{"unknown partial zero", loads(false,
			map[string]any{"concurrency": "0", "effective": nil},
			map[string]any{"concurrency": nil, "effective": nil})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := allocationRegressionRoot(t, allocationRegressionRaw(t))
			tc.edit(root)
			if err := allocationRegressionDecode(t, root); err == nil {
				t.Fatal("unknown numeric load was accepted")
			}
		})
	}

	t.Run("known null denominator and real zero accepted", func(t *testing.T) {
		root := allocationRegressionRoot(t, allocationRegressionRaw(t))
		loads(true,
			map[string]any{"concurrency": nil, "effective": "0"},
			map[string]any{"concurrency": "0", "effective": "0"})(root)
		if err := allocationRegressionDecode(t, root); err != nil {
			t.Fatalf("known zero observation rejected: %v", err)
		}
	})
}

func TestAllocationSnapshotLegacyAdditiveStillAccepted(t *testing.T) {
	root := allocationRegressionRoot(t, allocationRegressionRaw(t))
	root["future_root"] = true
	root["selections"].([]any)[0].(map[string]any)["future_legacy"] = true
	root["sessions"].([]any)[0].(map[string]any)["future_legacy"] = true
	root["recent_requests"].([]any)[0].(map[string]any)["future_legacy"] = true
	if err := allocationRegressionDecode(t, root); err != nil {
		t.Fatalf("legacy additive unknown field was rejected: %v", err)
	}
}
