package privacy

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// mustSettingsPolicy publishes one complete policy through the real
// repository boundary, so every test uses the explicit DurableAncestor
// fixture instead of an ad-hoc Policy value.
func mustSettingsPolicy(t *testing.T, settings Settings) Policy {
	t.Helper()
	repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "privacy"))
	before := repo.Inspect()
	if !before.Available {
		t.Fatal("fresh repository unavailable")
	}
	snap, err := repo.Update(context.Background(), UpdateRequest{
		BaseRevision: before.Revision,
		Settings:     settings,
	})
	if err != nil {
		t.Fatalf("publish privacy settings: %v", err)
	}
	if !snap.Available {
		t.Fatal("published policy unavailable")
	}
	return repo.Freeze()
}

func privacySettings() Settings {
	s := defaultSettings()
	s.Enabled = true
	return s
}

func allPersonalSettings() Settings {
	s := privacySettings()
	s.Secrets = true
	s.Personal = true
	s.Categories = map[string]bool{
		"ssn": true, "passport": true, "iban": true, "birthday": true,
		"mac": true, "serial": true, "home": true, "userhost": true,
		"ip": true, "bucket": true,
	}
	return s
}

func findResolved(t *testing.T, text string, p Policy) []Candidate {
	t.Helper()
	found, err := FindCandidates(text, p)
	if err != nil {
		t.Fatalf("FindCandidates failed: %v (input bytes %d)", err, len(text))
	}
	resolved, err := ResolveCandidates(text, p, found)
	if err != nil {
		t.Fatalf("ResolveCandidates failed: %v (input bytes %d)", err, len(text))
	}
	return resolved
}

// requireCandidate asserts that value is found exactly once as kind, by, and
// action. Offsets are the whole reason this package exists, so the test does
// not infer success from a substring alone.
func requireCandidate(t *testing.T, text string, cands []Candidate, value, kind, by, action string) {
	t.Helper()
	start := strings.Index(text, value)
	if start < 0 {
		t.Fatalf("fixture missing candidate value: length %d", len(value))
	}
	want := Candidate{Start: start, End: start + len(value), Kind: kind, By: by, Action: action}
	for _, c := range cands {
		if c == want {
			return
		}
	}
	t.Fatalf("missing candidate offset=%d length=%d kind=%s by=%s action=%s; got %d candidates",
		want.Start, want.End-want.Start, kind, by, action, len(cands))
}

// rejectValue asserts that no candidate covers any byte of value. A larger
// legitimate candidate covering it would be a false positive too.
func rejectValue(t *testing.T, text string, cands []Candidate, value string) {
	t.Helper()
	start := strings.Index(text, value)
	if start < 0 {
		t.Fatalf("fixture missing rejected value: length %d", len(value))
	}
	end := start + len(value)
	for _, c := range cands {
		if c.Start < end && c.End > start {
			t.Fatalf("false positive offset=%d length=%d kind=%s by=%s; rejected value offset=%d length=%d",
				c.Start, c.End-c.Start, c.Kind, c.By, start, len(value))
		}
	}
}

func TestPrivacyRuleCorpus(t *testing.T) {
	s := privacySettings()
	s.Secrets = true
	p := mustSettingsPolicy(t, s)

	fakeOpenAI := "sk-" + strings.Repeat("0", 24)
	fakeGitHub := "ghp_" + strings.Repeat("0", 32)
	fakeAWS := "AKIA" + strings.Repeat("0", 16)
	fakeGCP := "AIza" + strings.Repeat("0", 35)
	fakeSlack := "xoxb-" + strings.Repeat("0", 24)
	fakeStripe := "sk_live_" + strings.Repeat("0", 24)
	fakeHugging := "hf_" + strings.Repeat("0", 32)
	fakeJWT := "eyJhbGciOiJub25lIn0." + "eyJzdWIiOiJleGFtcGxlIn0." + strings.Repeat("0", 16)
	fakePEM := strings.Join([]string{"-----BEGIN RSA PRIVATE KEY-----", strings.Repeat("0", 32), "-----END RSA PRIVATE KEY-----"}, "\n")
	placeholderSecret := "aaaa1111aaaa1111"

	cases := []struct {
		in     string
		value  string
		kind   string
		action string
	}{
		{"export OPENAI_API_KEY=" + fakeOpenAI, fakeOpenAI, "API_KEY", maskAction},
		{"token " + fakeGitHub + " now", fakeGitHub, "API_KEY", maskAction},
		{"aws " + fakeAWS + " here", fakeAWS, "API_KEY", maskAction},
		{"relay " + fakeOpenAI, fakeOpenAI, "API_KEY", maskAction},
		{"google " + fakeGCP, fakeGCP, "API_KEY", maskAction},
		{"slack " + fakeSlack, fakeSlack, "API_KEY", maskAction},
		{"stripe " + fakeStripe, fakeStripe, "API_KEY", maskAction},
		{"hugging " + fakeHugging, fakeHugging, "API_KEY", maskAction},
		{"jwt " + fakeJWT, fakeJWT, "TOKEN", maskAction},
		{"postgres://app:s3cretPass@db.internal:5432/app", "s3cretPass", "PASSWORD", maskAction},
		{`DB_PASSWORD="` + placeholderSecret + `"`, placeholderSecret, "SECRET", maskAction},
		{`{"key": "` + placeholderSecret + `"}`, placeholderSecret, "SECRET", maskAction},
		{fakePEM, fakePEM, "PRIVATE_KEY", maskAction},
		{"密码：" + placeholderSecret, placeholderSecret, "PASSWORD", maskAction},
		{"服务器密码是 " + placeholderSecret + "，记得改", placeholderSecret, "PASSWORD", maskAction},
		{"密钥为 " + placeholderSecret, placeholderSecret, "SECRET", maskAction},
		{"密钥为" + placeholderSecret, placeholderSecret, "SECRET", maskAction},
		{"apikey 为 " + placeholderSecret, placeholderSecret, "SECRET", maskAction},
		{"token 是 " + placeholderSecret + "，别外传", placeholderSecret, "SECRET", maskAction},
	}
	for _, c := range cases {
		cands := findResolved(t, c.in, p)
		requireCandidate(t, c.in, cands, c.value, c.kind, ByRule, c.action)
	}

	kept := []string{
		"tokenizer", "getPassword()", "${DB_PASS}", "key = \"someIdentifier\"",
		"monkey: banana1234567890abc", "obj.key = \"abc123\"", `"key": "row-12"`,
		"the task_sk_something_long_name_here module", "abcde_sk_0123456789abcdefghijKL",
		`"key": "${OPENCODE_API_KEY_0123456789}"`, "密码：${DB_PASS}", "密码：****",
		"忘记密码了怎么办", "修改密码功能", "密码：abc", "RSA 密钥为 2048 位",
		"token 是 expired", "这个 key 是 value", "token 是 abc", "请输入密钥：",
		"密钥管理", "令牌桶算法", "私钥文件放在哪", "API Key 为空",
		"secretKey: Uint8Array;", "privateKey: toBase64Url(device.privateKey)",
		`const secretKey = fromBase64Url((await readFile(path, "utf8")).trim());`,
		`{"id": "relay", "key": "value"}`,
		"RSA 密钥为 2048 位", "令牌是 300000 毫秒", "密钥为 12345",
	}
	for ci, in := range kept {
		cands := findResolved(t, in, p)
		if len(cands) != 0 {
			t.Errorf("case %d: false positives %+v", ci, cands)
		}
	}
}

func TestPrivacyMatchDedupeWorkBound(t *testing.T) {
	const n = 5000
	widths := []int{2, 4, 6, 3, 5}
	in := make([][]int, 0, n+1)
	totalWidth := 0
	for i := 0; i < n; i++ {
		w := widths[i%len(widths)]
		m := make([]int, w)
		for j := range m {
			m[j] = i*10 + j
		}
		totalWidth += len(m)
		in = append(in, m)
	}
	in = append(in, append([]int(nil), in[3]...))
	totalWidth += len(in[len(in)-1])
	wantWork := len(in) + totalWidth + len(in) + n
	out, work := dedupeMatchIndexesCount(in)
	if len(out) != n {
		t.Fatalf("match dedupe: got %d, want %d", len(out), n)
	}
	if work != wantWork {
		t.Fatalf("match dedupe work = %d, want %d for %d tuples with total width %d",
			work, wantWork, len(in), totalWidth)
	}
	if !slices.Equal(out[0], in[0]) || !slices.Equal(out[n-1], in[n-1]) {
		t.Fatal("match dedupe changed or reordered match tuples")
	}
}

func TestPrivacyRuleCorpusLimits(t *testing.T) {
	s := privacySettings()
	s.Secrets = true
	// Passwords after their names are only secrets, not personal data.
	s.Personal = false
	p := mustSettingsPolicy(t, s)
	for ci, in := range []string{
		"密码：786kih", "服务器密码是 hunter2，记得改", "WiFi 密碼: 12345678。",
		"口令=Abc!2024.", "パスワードは pa55word です", "비밀번호: qwer1234",
	} {
		cands := findResolved(t, in, p)
		if len(cands) != 1 || cands[0].Kind != "PASSWORD" {
			t.Errorf("case %d: %+v", ci, cands)
		}
	}
	// Escaped JSON text still names the field and its value.
	in := `{"text":"账号 admin 密码 \"s3cr3t\""}`
	cands := findResolved(t, in, p)
	requireCandidate(t, in, cands, "s3cr3t", "PASSWORD", ByRule, maskAction)
}
