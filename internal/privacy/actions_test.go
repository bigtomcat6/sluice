package privacy

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPrivacyActionsAndOverlap(t *testing.T) {
	const key = "sk-proj-Wn4rT7yQ2mLx9VbK3cZp"
	const mail = "warned.only@kelvarn.io"
	s := privacySettings()
	s.Secrets = true
	s.Personal = true
	s.Actions = map[string]string{"EMAIL": warnAction, "API_KEY": blockAction}
	p := mustSettingsPolicy(t, s)

	in := "key " + key + " mail " + mail
	found, err := FindCandidates(in, p)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := ResolveCandidates(in, p, found)
	if err != nil {
		t.Fatal(err)
	}
	requireCandidate(t, in, resolved, key, "API_KEY", ByRule, blockAction)
	requireCandidate(t, in, resolved, mail, "EMAIL", ByRule, warnAction)

	// The allow list excludes the complete value before any action --
	// block included -- is computed.
	s.Allow = []string{strings.ToUpper(key), "  warned.only@KELVARN.io "}
	p = mustSettingsPolicy(t, s)
	found, err = FindCandidates(in, p)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 0 {
		t.Fatalf("allowed values became candidates: %+v", found)
	}
	resolved, err = ResolveCandidates(in, p, []Candidate{
		{Start: strings.Index(in, key), End: strings.Index(in, key) + len(key), Kind: "API_KEY", By: ByRule, Action: blockAction},
		{Start: strings.Index(in, mail), End: strings.Index(in, mail) + len(mail), Kind: "EMAIL", By: ByRule, Action: warnAction},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved) != 0 {
		t.Fatalf("allow after action: %+v", resolved)
	}

	// A valid block inside a larger mask range must survive resolution;
	// otherwise the request could go out because the display range won.
	text := "prefix secret value suffix"
	mask := Candidate{Start: 0, End: len(text), Kind: "SECRET", By: ByWord}
	block := Candidate{Start: 7, End: 19, Kind: "API_KEY", By: ByYours}
	resolved, err = ResolveCandidates(text, p, []Candidate{mask, block})
	if err != nil {
		t.Fatal(err)
	}
	maskWant := mask
	maskWant.Action = maskAction
	blockWant := block
	blockWant.Action = blockAction
	if !hasCandidate(resolved, maskWant) || !hasCandidate(resolved, blockWant) {
		t.Fatalf("block swallowed by larger mask: %+v", resolved)
	}

	display := mustSettingsPolicy(t, privacySettings())

	// The complete (longest) interval wins an overlap with a shorter one.
	long := Candidate{Start: 2, End: 18, Kind: "API_KEY", By: ByRule}
	short := Candidate{Start: 4, End: 9, Kind: "SECRET", By: ByYours}
	resolved, err = ResolveCandidates(text, display, []Candidate{short, long})
	if err != nil {
		t.Fatal(err)
	}
	if hasSpan(resolved, short) || !hasSpan(resolved, long) {
		t.Fatalf("longest complete interval not chosen: %+v", resolved)
	}

	// Same range: fixed source order, including the rule split between a
	// built-in secret and a built-in personal rule that share ByRule.
	same := []Candidate{
		{Start: 0, End: 4, Kind: "EMAIL", By: ByRule},
		{Start: 0, End: 4, Kind: "API_KEY", By: ByRule},
	}
	resolved, err = ResolveCandidates("abcd", display, same)
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved) != 1 || resolved[0].Kind != "API_KEY" {
		t.Fatalf("secret/personal source order: %+v", resolved)
	}

	modelPolicySettings := privacySettings()
	modelPolicySettings.Secrets = true
	modelPolicySettings.Personal = true
	modelPolicySettings.ModelEnabled = true
	modelPolicy := mustSettingsPolicy(t, modelPolicySettings)
	order := []Candidate{
		{Start: 0, End: 4, Kind: "KNOWN", By: ByKnown},
		{Start: 0, End: 4, Kind: "PERSON", By: ByModel},
		{Start: 0, End: 4, Kind: "EMAIL", By: ByRule},
		{Start: 0, End: 4, Kind: "TERM", By: ByWord},
		{Start: 0, End: 4, Kind: "CUSTOM", By: ByYours},
	}
	resolved, err = ResolveCandidates("Rina", modelPolicy, order)
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved) != 1 || resolved[0].By != ByYours {
		t.Fatalf("fixed source order: %+v", resolved)
	}
}

func TestPrivacyModelSourceOrderPairs(t *testing.T) {
	s := privacySettings()
	s.Secrets = true
	s.Personal = true
	s.ModelEnabled = true
	p := mustSettingsPolicy(t, s)
	const text = "Rina"
	pairs := []struct{ high, low Candidate }{
		{Candidate{Start: 0, End: 4, Kind: "API_KEY", By: ByRule}, Candidate{Start: 0, End: 4, Kind: "CUSTOM", By: ByYours}},
		{Candidate{Start: 0, End: 4, Kind: "CUSTOM", By: ByYours}, Candidate{Start: 0, End: 4, Kind: "TERM", By: ByWord}},
		{Candidate{Start: 0, End: 4, Kind: "TERM", By: ByWord}, Candidate{Start: 0, End: 4, Kind: "EMAIL", By: ByRule}},
		{Candidate{Start: 0, End: 4, Kind: "EMAIL", By: ByRule}, Candidate{Start: 0, End: 4, Kind: "PERSON", By: ByModel}},
		{Candidate{Start: 0, End: 4, Kind: "PERSON", By: ByModel}, Candidate{Start: 0, End: 4, Kind: "KNOWN", By: ByKnown}},
	}
	for _, pair := range pairs {
		out, err := ResolveCandidates(text, p, []Candidate{pair.low, pair.high})
		if err != nil {
			t.Fatal(err)
		}
		if len(out) != 1 || out[0].Start != pair.high.Start || out[0].End != pair.high.End ||
			out[0].Kind != pair.high.Kind || out[0].By != pair.high.By {
			t.Errorf("source order %+v over %+v: %+v", pair.high, pair.low, out)
		}
	}
}

func TestPrivacyResolvedActionsComeFromPolicy(t *testing.T) {
	s := privacySettings()
	s.Secrets = true
	s.Personal = true
	s.ModelEnabled = true
	s.Actions = map[string]string{"SECRET": blockAction, "API_KEY": blockAction}
	p := mustSettingsPolicy(t, s)

	const modelText = "the api key is 9f2c4e1a7b3d5c8e9f2c4e1a7b3d5c8e"
	start := strings.Index(modelText, "9f2c4e1a7b3d5c8e9f2c4e1a7b3d5c8e")
	modelCand := Candidate{Start: start, End: start + 32, Kind: "SECRET", By: ByModel, Action: warnAction}
	out, err := ResolveCandidates(modelText, p, []Candidate{modelCand})
	if err != nil {
		t.Fatal(err)
	}
	requireCandidate(t, modelText, out, "9f2c4e1a7b3d5c8e9f2c4e1a7b3d5c8e", "SECRET", ByModel, blockAction)

	const knownKey = "sk-proj-Bl0cKq8Wm3Rt6YxN2vLp"
	const knownText = "token " + knownKey
	start = strings.Index(knownText, knownKey)
	knownCand := Candidate{Start: start, End: start + len(knownKey), Kind: "API_KEY", By: ByKnown, Action: warnAction}
	out, err = ResolveCandidates(knownText, p, []Candidate{knownCand})
	if err != nil {
		t.Fatal(err)
	}
	requireCandidate(t, knownText, out, knownKey, "API_KEY", ByKnown, blockAction)
}

func TestPrivacyOverlapKeepsCompatibleSpans(t *testing.T) {
	s := privacySettings()
	s.Words = []string{"abcdef", "fghij", "jklmno"}
	p := mustSettingsPolicy(t, s)
	const text = "abcdefghijklmno"
	found, err := FindCandidates(text, p)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 3 {
		t.Fatalf("fixture words: %+v", found)
	}
	out, err := ResolveCandidates(text, p, found)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 {
		t.Fatalf("compatible span lost: %+v", out)
	}
	for _, want := range []Candidate{
		{Start: 0, End: 6, Kind: "TERM", By: ByWord, Action: maskAction},
		{Start: 9, End: 15, Kind: "TERM", By: ByWord, Action: maskAction},
	} {
		if !hasCandidate(out, want) {
			t.Fatalf("want %+v in %+v", want, out)
		}
	}
}

func TestPrivacyKnownCustomKindGate(t *testing.T) {
	s := privacySettings()
	s.Secrets = true
	s.Personal = false
	s.Rules = []Rule{{Kind: "EMAIL", Prefix: "acme-"}}
	p := mustSettingsPolicy(t, s)
	const text = "acme-Zx9_ab-12cd"
	out, err := ResolveCandidates(text, p, []Candidate{{
		Start: 0, End: len(text), Kind: "EMAIL", By: ByKnown,
	}})
	if err != nil {
		t.Fatal(err)
	}
	requireCandidate(t, text, out, text, "EMAIL", ByKnown, maskAction)
}

func TestPrivacyDisjointResolutionWorkBound(t *testing.T) {
	const n = 2000
	in := make([]Candidate, n)
	for i := range in {
		in[i] = Candidate{Start: i * 3, End: i*3 + 2, Kind: "TERM", By: ByWord, Action: maskAction}
	}
	out, work := resolveOverlapsCount(in)
	if len(out) != n {
		t.Fatalf("disjoint spans: got %d, want %d", len(out), n)
	}
	if work > 8*n {
		t.Fatalf("disjoint resolution work = %d for %d candidates", work, n)
	}
}

func TestPrivacyMixedOverlapResolutionWorkBound(t *testing.T) {
	const groups = 1500
	in := make([]Candidate, 0, groups*3)
	for i := 0; i < groups; i++ {
		base := i * 20
		in = append(in,
			Candidate{Start: base, End: base + 6, Kind: "TERM", By: ByWord, Action: maskAction},
			Candidate{Start: base + 5, End: base + 10, Kind: "TERM", By: ByWord, Action: maskAction},
			Candidate{Start: base + 9, End: base + 15, Kind: "TERM", By: ByWord, Action: maskAction},
		)
	}
	out, work := resolveOverlapsCount(in)
	if len(out) != groups*2 {
		t.Fatalf("mixed overlap spans: got %d, want %d", len(out), groups*2)
	}
	if work > 12*len(in) {
		t.Fatalf("mixed resolution work = %d for %d candidates", work, len(in))
	}
	for i := 0; i < groups; i++ {
		base := i * 20
		if !hasSpan(out, Candidate{Start: base, End: base + 6, Kind: "TERM", By: ByWord}) ||
			!hasSpan(out, Candidate{Start: base + 9, End: base + 15, Kind: "TERM", By: ByWord}) {
			t.Fatalf("group %d lost a compatible span", i)
		}
	}
}

func hasCandidate(list []Candidate, want Candidate) bool {
	for _, c := range list {
		if c == want {
			return true
		}
	}
	return false
}

func hasSpan(list []Candidate, want Candidate) bool {
	for _, c := range list {
		if c.Start == want.Start && c.End == want.End && c.Kind == want.Kind && c.By == want.By {
			return true
		}
	}
	return false
}

func TestPrivacyCandidateValidation(t *testing.T) {
	p := mustSettingsPolicy(t, privacySettings())
	if _, err := FindCandidates("\xff", p); err == nil {
		t.Fatal("invalid UTF-8 accepted")
	}
	const text = "é"
	valid := []Candidate{{Start: 0, End: 2, Kind: "EMAIL", By: ByRule}}
	if _, err := ResolveCandidates(text, p, valid); err != nil {
		t.Fatalf("valid candidate rejected: %v", err)
	}
	for _, bad := range [][]Candidate{
		{{Start: -1, End: 2, Kind: "EMAIL", By: ByRule}},
		{{Start: 2, End: 1, Kind: "EMAIL", By: ByRule}},
		{{Start: 0, End: 3, Kind: "EMAIL", By: ByRule}},
		{{Start: 1, End: 2, Kind: "EMAIL", By: ByRule}}, // split UTF-8
		{{Start: 0, End: 2, Kind: "email", By: ByRule}},
		{{Start: 0, End: 2, Kind: "EMAIL", By: "elsewhere"}},
		{{Start: 0, End: 2, Kind: "EMAIL", By: ByRule, Action: "drop"}},
	} {
		if _, err := ResolveCandidates(text, p, bad); err == nil {
			t.Errorf("invalid candidate accepted: %+v", bad)
		}
	}
	if _, err := ResolveCandidates("\xff", p, nil); err == nil {
		t.Fatal("invalid UTF-8 accepted by resolver")
	}
}

func TestPrivacyCategoriesContract(t *testing.T) {
	cats := Categories()
	raw, err := json.Marshal(cats)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"id"`, `"kinds"`, `"default_on"`} {
		if !strings.Contains(string(raw), field) {
			t.Errorf("wire JSON %s missing %s", raw, field)
		}
	}
	if len(cats) == 0 {
		t.Fatal("no categories")
	}
	seen := map[string]bool{}
	for _, c := range cats {
		if seen[c.ID] {
			t.Fatalf("category %q repeated", c.ID)
		}
		seen[c.ID] = true
		if got, ok := referenceCategories[c.ID]; !ok || got != c.DefaultOn {
			t.Errorf("category %q default %v, reference %v/%v", c.ID, c.DefaultOn, got, ok)
		}
		if len(c.Kinds) == 0 {
			t.Errorf("category %q has no kinds", c.ID)
		}
		for _, k := range c.Kinds {
			if !containsString(kindCategories(k), c.ID) {
				t.Errorf("category %q lists %q, which no rule finds", c.ID, k)
			}
		}
	}
	// The returned descriptors are copies: mutating one must not change the
	// package's fixed table.
	first := cats[0]
	first.Kinds[0] = "MUTATED"
	if again := Categories(); again[0].Kinds[0] == "MUTATED" {
		t.Fatal("Categories exposed mutable global state")
	}
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestPrivacyWordsAndCustomRE2(t *testing.T) {
	s := privacySettings()
	s.Words = []string{"Nightjar", " москва "}
	p := mustSettingsPolicy(t, s)

	in := "Nightjar, NIGHTJAR and nightjar; МОСКВА is Москва. A nightjars' night."
	cands := findResolved(t, in, p)
	requireCandidate(t, in, cands, "Nightjar", "TERM", ByWord, maskAction)
	if !hasTerm(cands, in, "Nightjar", 1) || len(cands) != 1 {
		t.Fatalf("as-written words: %+v", cands)
	}

	s.WordsAnyCase = true
	p = mustSettingsPolicy(t, s)
	cands = findResolved(t, in, p)
	for vi, value := range []string{"Nightjar", "NIGHTJAR", "nightjar", "МОСКВА", "Москва"} {
		if !hasValue(cands, in, value, "TERM") {
			t.Errorf("word case %d (length %d) not matched in any case; got %d candidates",
				vi, len(value), len(cands))
		}
	}

	// A custom prefix, a custom RE2 group, actions keyed by the user's kind,
	// and the deterministic source order against a built-in rule.
	s = privacySettings()
	s.Secrets = true
	s.Rules = []Rule{
		{Kind: "GW_KEY", Prefix: "acme-"},
		{Kind: "NS_TOKEN", Regex: `nstok:([0-9a-f]{12})`},
		{Kind: "OC", Prefix: "oc_sk_"},
	}
	s.Actions = map[string]string{"GW_KEY": warnAction}
	p = mustSettingsPolicy(t, s)
	in = "use acme-Zx9_ab-12cd then nstok:0123456789ab and oc_sk_AAAABBBBccccDDDD1234eeeeFFFF5678"
	cands = findResolved(t, in, p)
	requireCandidate(t, in, cands, "acme-Zx9_ab-12cd", "GW_KEY", ByYours, warnAction)
	requireCandidate(t, in, cands, "0123456789ab", "NS_TOKEN", ByYours, maskAction)
	// The fixed source order puts a built-in secret ahead of a custom rule
	// for the same complete range, even though both found it.
	requireCandidate(t, in, cands, "oc_sk_AAAABBBBccccDDDD1234eeeeFFFF5678", "API_KEY", ByRule, maskAction)
	raw, err := FindCandidates(in, p)
	if err != nil {
		t.Fatal(err)
	}
	if !hasValue(raw, in, "oc_sk_AAAABBBBccccDDDD1234eeeeFFFF5678", "OC") {
		t.Fatalf("custom rule did not find its own value: %+v", raw)
	}
	if out := findResolved(t, "acme-short", p); len(out) != 0 {
		t.Fatalf("short prefix value found: %+v", out)
	}

	// The 32-rule boundary is accepted; 33 is rejected by the repository
	// boundary. The 32 rules all remain detectable.
	rules := make([]Rule, MaxRules)
	texts := make([]string, MaxRules)
	for i := range rules {
		prefix := "rk" + twoDigits(i) + "-"
		rules[i] = Rule{Kind: "K" + twoDigits(i), Prefix: prefix}
		texts[i] = prefix + "abcdefgh"
	}
	s = privacySettings()
	s.Secrets = true
	s.Rules = rules
	p = mustSettingsPolicy(t, s)
	in = strings.Join(texts, " ")
	cands = findResolved(t, in, p)
	for _, text := range texts {
		requireCandidate(t, in, cands, text, "K"+twoDigits(indexOf(texts, text)), ByYours, maskAction)
	}

	s.Rules = append(rules, Rule{Kind: "OVER", Prefix: "over-"})
	if _, _, err := compileSettings(s); err == nil {
		t.Fatal("33 rules accepted")
	}
	s.Rules = []Rule{{Kind: "EMPTY", Regex: ""}}
	if _, _, err := compileSettings(s); err == nil {
		t.Fatal("empty regex accepted")
	}
	s.Rules = []Rule{{Kind: "EMPTY_MATCH", Regex: "x*"}}
	if _, _, err := compileSettings(s); err == nil {
		t.Fatal("regex matching the empty string accepted")
	}
}

func twoDigits(i int) string {
	return string([]byte{'0' + byte(i/10), '0' + byte(i%10)})
}

func indexOf(list []string, want string) int {
	for i, s := range list {
		if s == want {
			return i
		}
	}
	return -1
}

func hasTerm(cands []Candidate, text, value string, occurrences int) bool {
	n := 0
	for _, c := range cands {
		if c.By == ByWord && text[c.Start:c.End] == value {
			n++
		}
	}
	return n == occurrences
}

func hasValue(cands []Candidate, text, value, kind string) bool {
	for _, c := range cands {
		if c.Kind == kind && text[c.Start:c.End] == value {
			return true
		}
	}
	return false
}
