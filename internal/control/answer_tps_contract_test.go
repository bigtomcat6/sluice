package control

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAnswerTPSControlContract(t *testing.T) {
	s := review9ConfiguredSnapshot()
	normalizeControlFixture(&s)
	for _, n := range []int64{0, 9007199254740991} {
		s.RecentRequests[0].Usage.ReasoningTokens = ptr(n)
		s.RecentRequests[0].FirstTextAtMS = ptr(n)
		s.RecentRequests[0].AnswerGenerationMS = ptr(n)
		blob, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		got, err := DecodeSnapshot(blob, s.CoreBuild)
		if err != nil || got.RecentRequests[0].Usage.ReasoningTokens == nil || *got.RecentRequests[0].Usage.ReasoningTokens != n || *got.RecentRequests[0].FirstTextAtMS != n || *got.RecentRequests[0].AnswerGenerationMS != n {
			t.Fatalf("answer facts failed round trip: %v", err)
		}
		for _, key := range []string{"reasoning_tokens", "first_text_at_ms", "answer_generation_ms"} {
			for _, invalid := range []string{`-1`, `9007199254740992`, `0.5`, `"0"`, `true`} {
				bad := strings.Replace(string(blob), `"`+key+`":`+jsonInt(n), `"`+key+`":`+invalid, 1)
				if _, err := DecodeSnapshot([]byte(bad), s.CoreBuild); err == nil {
					t.Fatalf("accepted %s=%s", key, invalid)
				}
			}
			for _, absent := range []bool{false, true} {
				var raw map[string]any
				if err := json.Unmarshal(blob, &raw); err != nil {
					t.Fatal(err)
				}
				row := raw["recent_requests"].([]any)[0].(map[string]any)
				if key == "reasoning_tokens" {
					row = row["usage"].(map[string]any)
				}
				row[key] = nil
				if absent {
					delete(row, key)
				}
				old, err := json.Marshal(raw)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := DecodeSnapshot(old, s.CoreBuild); err != nil {
					t.Fatalf("rejected unknown %s: %v", key, err)
				}
			}
		}
	}
}

func jsonInt(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
