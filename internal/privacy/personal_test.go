package privacy

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestPrivacyPersonalCorpus(t *testing.T) {
	p := mustSettingsPolicy(t, allPersonalSettings())

	cases := []struct {
		in    string
		value string
		kind  string
	}{
		{"mail me: jane.doe@acme.io or 13812345678", "jane.doe@acme.io", "EMAIL"},
		{"mail me: jane.doe@acme.io or 13812345678", "13812345678", "PHONE"},
		{"id 11010519491231002X card 4111 1111 1111 1111", "11010519491231002X", "ID_CARD"},
		{"id 11010519491231002X card 4111 1111 1111 1111", "4111 1111 1111 1111", "BANK_CARD"},
		{"SSN 536-22-1847 on file", "536-22-1847", "SSN"},
		{"my social security number is 536221847.", "536221847", "SSN"},
		{"ssn: 536 22 1847", "536 22 1847", "SSN"},
		{"Passport No.: E12345678, valid", "E12345678", "PASSPORT"},
		{"护照号码：G28233515", "G28233515", "PASSPORT"},
		{"パスポート番号: TZ1234567", "TZ1234567", "PASSPORT"},
		{"IBAN: GB82 WEST 1234 5698 7654 32 BIC", "GB82 WEST 1234 5698 7654 32", "IBAN"},
		{"send to DE89370400440532013000.", "DE89370400440532013000", "IBAN"},
		{"生日：1990-03-15", "1990-03-15", "BIRTHDAY"},
		{"DOB: 03/15/1990", "03/15/1990", "BIRTHDAY"},
		{"I was born on March 5, 1988 in Ohio", "March 5, 1988", "BIRTHDAY"},
		{"出生于1985年7月2日", "1985年7月2日", "BIRTHDAY"},
		{"Geburtsdatum: 15.03.1990", "15.03.1990", "BIRTHDAY"},
		{"ether 3c:22:fb:1a:9e:07 txqueuelen", "3c:22:fb:1a:9e:07", "MAC"},
		{"Physical Address. . : A4-83-E7-2B-11-C9", "A4-83-E7-2B-11-C9", "MAC"},
		{"Serial Number (system): C02XG2JHJGH5", "C02XG2JHJGH5", "SERIAL"},
		{"S/N: 4CE0460D0G", "4CE0460D0G", "SERIAL"},
		{"序列号 F9FX2LMNQ1GC", "F9FX2LMNQ1GC", "SERIAL"},
		{"cwd: /Users/alice/workspace/app", "alice", "USERNAME"},
		{"open /home/carol/.bashrc", "carol", "USERNAME"},
		{`C:\Users\alice\Desktop\a.txt`, "alice", "USERNAME"},
		{"alice@rina-mbp:~/src$ ls", "alice", "USERNAME"},
		{"alice@rina-mbp:~/src$ ls", "rina-mbp", "HOSTNAME"},
		{"[deploy@build-07 ~]$ make", "deploy", "USERNAME"},
		{"[deploy@build-07 ~]$ make", "build-07", "HOSTNAME"},
		{"run ssh bob@bastion.corp.acme.io -p 22", "bob", "USERNAME"},
		{"run ssh bob@bastion.corp.acme.io -p 22", "bastion.corp.acme.io", "HOSTNAME"},
		{"Hostname: rina-mbp.local\n", "rina-mbp.local", "HOSTNAME"},
		{"Host prod\n  HostName box17.acme.io\n  User bob\n", "box17.acme.io", "HOSTNAME"},
		{"Host prod\n  HostName box17.acme.io\n  User bob\n", "bob", "USERNAME"},
		{"主机名：rina-pc", "rina-pc", "HOSTNAME"},
		{"User: bob", "bob", "USERNAME"},
		{"the server 52.95.110.7 is up", "52.95.110.7", "IP"},
		{"connect to 34.117.59.81:443", "34.117.59.81", "IP"},
		{"my ip is 2a03:2880:f12f:83:face:b00c::25de.", "2a03:2880:f12f:83:face:b00c::25de", "IP"},
		{"aws s3 cp s3://acme-prod-logs/2024/01/a.gz .", "acme-prod-logs", "BUCKET"},
		{"gs://rina-ml-data/train.jsonl", "rina-ml-data", "BUCKET"},
		{"oss://acme-backup-cn/db.sql", "acme-backup-cn", "BUCKET"},
		{"https://acme-assets.s3.us-west-2.amazonaws.com/logo.png", "acme-assets", "BUCKET"},
		{"https://storage.googleapis.com/rina-public/x.bin", "rina-public", "BUCKET"},
		{"https://acmestore01.blob.core.windows.net/invoices/a.pdf", "acmestore01", "BUCKET"},
		{"https://acmestore01.blob.core.windows.net/invoices/a.pdf", "invoices", "BUCKET"},
		{"abfss://raw@acmelake.dfs.core.windows.net/x", "raw", "BUCKET"},
		{"abfss://raw@acmelake.dfs.core.windows.net/x", "acmelake", "BUCKET"},
		{"rina.k@example.arpa", "rina.k@example.arpa", "EMAIL"},
		{"admin@build.local", "admin@build.local", "EMAIL"},
		{"j@Example.ARPA", "j@Example.ARPA", "EMAIL"},
		{"postgres://app:hunter2pass@db.acme-corp.cn:5432/x", "hunter2pass", "PASSWORD"},
	}
	for _, c := range cases {
		cands := findResolved(t, c.in, p)
		requireCandidate(t, c.in, cands, c.value, c.kind, ByRule, maskAction)
	}

	// An address in a URL's path or query is still someone's mailbox, but
	// the URL's user and host are not one address.
	in := "https://deploy:gitPa55word@git.acme-corp.cn/?cc=rina.k@example.arpa"
	cands := findResolved(t, in, p)
	requireCandidate(t, in, cands, "gitPa55word", "PASSWORD", ByRule, maskAction)
	requireCandidate(t, in, cands, "rina.k@example.arpa", "EMAIL", ByRule, maskAction)
	for _, c := range cands {
		if c.Kind == "EMAIL" && strings.Contains(in[c.Start:c.End], "@git.acme-corp.cn") {
			t.Fatalf("URL host masked as email: %+v", c)
		}
	}

	kept := []string{
		"000-12-3456", "666-12-3456", "912-34-5678", "123-45-6789", "078-05-1120",
		"536-00-1847", "536-22-0000", "build 2024-10-1234", "ticket ABC-123-45-6789",
		"id 536221848", "E87654321", "passport.js handles auth", "passport: ABCDEFG",
		"GB82WEST12345698765433", "DE8937040044053201300", "ERROR_CODE AB12CDEFGHIJKLMNOP",
		"SHA256 DE89370400440532013000ABCDEF", "x = GB82 WEST 1234 5698 7654 33",
		"released 1990-04-16", "2024-01-01T12:34:56Z", "birthday: 1990",
		"DOB: 13/45/1990", "born in 1990", "updated 04/16/1990",
		"00:00:00:00:00:00", "ff:ff:ff:ff:ff:ff", "aa:bb:cc:dd:ee:ff", "01:23:45:67:89:ab",
		"12:34:56:78:90:12", "SHA1 Fingerprint=3C:22:FB:1A:9E:07:AB:CD:EF:01:23:45",
		"fe80::3e22:fbff:fe1a:9e07", "serialVersionUID = 1234567890123L",
		"serial port /dev/ttyUSB0", "Serial.println(12345678)", "serial: 1", "sn=abc",
		"/Users/$USER/x", "/home/<name>/x", "/home/user/x", "/home/runner/work/a",
		"/home/node/app", "/Users/Shared/x", `C:\Users\Public\x`, "~/home/alice",
		"src/home/index.tsx", "https://acme.io/home/about", "/api/users/42",
		"@types/node@20.1.0", "root@localhost:~#", "user@example.com:/x",
		"pip install foo@git+https://x", "hostname = socket.gethostname()",
		"hostname: str", "hostname = os.hostname", `hostname: "localhost",`,
		"user = request.user", "user: User", "User: continue", "User: thanks",
		"username: string", "User guide", "user: str = None", "  User ${USER}",
		"10.1.2.3", "192.168.1.10", "127.0.0.1", "169.254.169.254", "100.64.0.1",
		"172.16.5.4", "192.0.2.1", "198.51.100.7", "203.0.113.9", "8.8.8.8",
		"1.1.1.1", "version 1.2.3.4", "Chrome/120.0.6099.109", "v1.2.3.4",
		"1.2.3.4.5", "OID 1.3.6.1.4.1", "==2.31.0.1", "node-18.17.1.1",
		"2001:db8::1", "fe80::1", "::1", "fd00::5", "12:34:56", "dead:beef:cafe",
		"s3://my-bucket/key", "s3://amzn-s3-demo-bucket/x",
		"https://s3.us-east-1.amazonaws.com", "s3.amazonaws.com",
		"https://storage.googleapis.com/upload/storage/v1/b",
		"oss-cn-hangzhou.aliyuncs.com", "https://cos.ap-guangzhou.myqcloud.com",
		"xxx@Agents.md", "follow docs@AGENTS.md", "x@pytest.fixture",
		"def@pytest.mark.parametrize", "cls@dataclasses.dataclass",
		"Pictures/261020_14-16-11@2x.jpg", "icon@3x.webp",
		"intro@2x.mp4", "strings@base.json", "icon@2x.zip", "intro@1.5x.mov",
		"claude-opus-4-1-20250805", "gpt-5.1-codex-mini",
		"3f786850e387550fdab836ed7e6dc881de23001b",
		"123e4567-e89b-12d3-a456-426614174000", "go 1.26.8",
		"uses: actions/checkout@v4", "const url = 'https://api.acme.io/v1/users'",
		"2026-10-10 12:00:00",
	}
	for ci, in := range kept {
		cands := findResolved(t, in, p)
		if len(cands) != 0 {
			t.Errorf("case %d: false positives %+v", ci, cands)
		}
	}
}

func TestPrivacyPersonalCategoryToggles(t *testing.T) {
	text := "SSN 536-22-1847, cwd /Users/alice/src, server 34.117.59.83, s3://acme-prod-logs/x, ether 3c:22:fb:1a:9e:07"
	s := allPersonalSettings()
	s.Categories = map[string]bool{"ssn": false, "ip": true}
	p := mustSettingsPolicy(t, s)
	cands := findResolved(t, text, p)
	requireCandidate(t, text, cands, "34.117.59.83", "IP", ByRule, maskAction)
	rejectValue(t, text, cands, "536-22-1847")
	rejectValue(t, text, cands, "alice")
	rejectValue(t, text, cands, "acme-prod-logs")

	s = allPersonalSettings()
	s.Personal = false
	p = mustSettingsPolicy(t, s)
	if cands := findResolved(t, text, p); len(cands) != 0 {
		t.Fatalf("personal data off but masked: %+v", cands)
	}
}

func TestPrivacyChineseNames(t *testing.T) {
	s := allPersonalSettings()
	s.ModelEnabled = true
	p := mustSettingsPolicy(t, s)
	cases := []struct {
		in   string
		gone []string
		keep []string
	}{
		{"帮我写封信给钱七，他住在1 Example Street, Example City", []string{"钱七"}, []string{"，他住在"}},
		{"请把合同发给赵六，她下周一到上海。", []string{"赵六"}, []string{"，她下周一到上海"}},
		{"李四和王五昨天开会讨论了项目进度。", []string{"李四", "王五"}, []string{"和", "昨天开会"}},
		{"客户陈建国反馈导出功能在他电脑上失败了。", []string{"陈建国"}, []string{"反馈导出"}},
		{"客户张三反馈导出失败", []string{"张三"}, []string{"反馈"}},
		{"联系人：赵丽颖，手机", []string{"赵丽颖"}, nil},
		{"提交者是欧阳娜娜，审核人是司马光。", []string{"欧阳娜娜", "司马光"}, []string{"审核人是"}},
		{"钱七先生，您好！感谢您的来信。", []string{"钱七"}, []string{"先生，您好"}},
		{"我叫黄晓明，是这个仓库的维护者。", []string{"黄晓明"}, []string{"我叫"}},
		{"// author: 周杰伦", []string{"周杰伦"}, nil},
		{"给小王发个消息，说老李明天不来了。", []string{"小王", "老李"}, []string{"发个消息", "明天不来了"}},
		{"孙八说过，今天很残酷。", []string{"孙八"}, []string{"说过"}},
		{"山田太郎さんに連絡してください。", []string{"山田太郎"}, nil},
		// none of these is a name
		{"这个函数的作用是把高度转换成像素。", nil, []string{"高度"}},
		{"王国的军队在黄河边扎营。", nil, []string{"王国", "黄河"}},
		{"我们需要一个更高效的排序算法。", nil, []string{"高效"}},
		{"请帮我修复这个 bug，张开的括号没有闭合。", nil, []string{"张开"}},
		{"给张量赋值之前先检查形状。", nil, []string{"张量"}},
		{"在建国路上，路边有一家店。", nil, []string{"建国路", "路边"}},
		{"把方法和文件名都改一下", nil, []string{"方法", "文件"}},
		{"给老师发个消息", nil, []string{"老师"}},
		{"和平时一样，周五发版。", nil, []string{"周五", "和平"}},
		{"方总结一下：说明文档里要写清楚安装步骤。", nil, []string{"方总结", "说明"}},
	}
	// The model found these in the reference run; the post-processing must
	// find the names it missed as well as accept and trim these.
	modelSaid := []string{"赵六", "王五", "赵丽颖", "欧阳娜娜", "司马光", "钱七", "周杰伦", "山田太郎", "钱 七", "李老师"}
	for ci, c := range cases {
		var inCands []Candidate
		for _, name := range modelSaid {
			for at := 0; ; {
				j := strings.Index(c.in[at:], name)
				if j < 0 {
					break
				}
				start := at + j
				inCands = append(inCands, Candidate{Start: start, End: start + len(name), Kind: "PERSON", By: ByModel})
				at = start + len(name)
			}
		}
		cands, err := ResolveCandidates(c.in, p, inCands)
		if err != nil {
			t.Fatalf("ResolveCandidates failed: %v (case %d)", err, ci)
		}
		for ni, name := range c.gone {
			start := strings.Index(c.in, name)
			found := false
			for _, cand := range cands {
				if cand.By == ByModel && cand.Kind == "PERSON" &&
					cand.Start <= start && cand.End >= start+len(name) {
					found = true
				}
			}
			if !found {
				t.Errorf("case %d name %d not found at offset=%d length=%d; got %d candidates",
					ci, ni, start, len(name), len(cands))
			}
		}
		for _, k := range c.keep {
			rejectValue(t, c.in, cands, k)
		}
	}
}

func TestPrivacyModelFilters(t *testing.T) {
	s := allPersonalSettings()
	s.ModelEnabled = true
	p := mustSettingsPolicy(t, s)
	in := "Claude wrote about sequential_cutoff and Rina Kowalczyk met req_011CSzQ8mXv3kBR2."
	start := func(v string) int {
		i := strings.Index(in, v)
		if i < 0 {
			t.Fatalf("fixture missing expected model span: length %d", len(v))
		}
		return i
	}
	inCands := []Candidate{
		{Start: start("Claude"), End: start("Claude") + len("Claude"), Kind: "PERSON", By: ByModel},
		{Start: start("sequential_cutoff"), End: start("sequential_cutoff") + len("sequential_cutoff"), Kind: "PERSON", By: ByModel},
		{Start: start("Rina Kowalczyk"), End: start("Rina Kowalczyk") + len("Rina Kowalczyk"), Kind: "PERSON", By: ByModel},
		{Start: start("req_011CSzQ8mXv3kBR2"), End: start("req_011CSzQ8mXv3kBR2") + len("req_011CSzQ8mXv3kBR2"), Kind: "SECRET", By: ByModel},
	}
	out, err := ResolveCandidates(in, p, inCands)
	if err != nil {
		t.Fatal(err)
	}
	requireCandidate(t, in, out, "Rina Kowalczyk", "PERSON", ByModel, maskAction)
	rejectValue(t, in, out, "Claude")
	rejectValue(t, in, out, "sequential_cutoff")
	rejectValue(t, in, out, "req_011CSzQ8mXv3kBR2")
}

func TestPrivacyRepeatedLabelledDetector(t *testing.T) {
	const lines = 2000
	const line = "ssn: 536221847\n"
	const valueOffset = 5
	const valueLength = 9
	text := strings.Repeat(line, lines)
	p := mustSettingsPolicy(t, allPersonalSettings())
	found, err := FindCandidates(text, p)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ResolveCandidates(text, p, found)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != lines {
		t.Fatalf("repeated detector: got %d candidates, want %d", len(out), lines)
	}
	seen := make(map[Candidate]struct{}, len(out))
	for i, c := range out {
		want := Candidate{
			Start: i*len(line) + valueOffset, End: i*len(line) + valueOffset + valueLength,
			Kind: "SSN", By: ByRule, Action: maskAction,
		}
		if c != want {
			t.Fatalf("repeated detector line %d: got %+v, want %+v", i, c, want)
		}
		if _, dup := seen[c]; dup {
			t.Fatalf("repeated detector line %d: duplicate %+v", i, c)
		}
		seen[c] = struct{}{}
	}
}

func TestPrivacyLongMultibyteHomePath(t *testing.T) {
	p := mustSettingsPolicy(t, allPersonalSettings())
	name := strings.Repeat("汉", 30)
	text := "/Users/" + name + "/x"
	found, err := FindCandidates(text, p)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := ResolveCandidates(text, p, found)
	if err != nil {
		t.Fatal(err)
	}
	requireCandidate(t, text, resolved, name, "USERNAME", ByRule, maskAction)
	for _, c := range resolved {
		if !utf8.ValidString(text[c.Start:c.End]) || !utf8.RuneStart(text[c.Start]) ||
			(c.End < len(text) && !utf8.RuneStart(text[c.End])) {
			t.Fatalf("detector split UTF-8: %+v (input bytes %d)", c, len(text))
		}
	}
}

func TestPrivacyModelRequiresModelEnabled(t *testing.T) {
	s := allPersonalSettings()
	s.ModelEnabled = false
	p := mustSettingsPolicy(t, s)
	const text = "Ask Rina Kowalczyk about it"
	start := strings.Index(text, "Rina Kowalczyk")
	out, err := ResolveCandidates(text, p, []Candidate{{
		Start: start, End: start + len("Rina Kowalczyk"), Kind: "PERSON", By: ByModel,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 0 {
		t.Fatalf("model injected while frozen ModelEnabled is false: %+v", out)
	}
}

func modelTestCandidate(t *testing.T, text, value, label string) Candidate {
	t.Helper()
	kind, ok := modelKinds[label]
	if !ok {
		t.Fatalf("fixture label %q has no safe kind", label)
	}
	start := strings.Index(text, value)
	if start < 0 {
		t.Fatalf("fixture missing model value: label=%s length=%d", label, len(value))
	}
	return Candidate{Start: start, End: start + len(value), Kind: kind, By: ByModel}
}

func modelTestPolicy(t *testing.T) Policy {
	t.Helper()
	s := privacySettings()
	s.Secrets = true
	s.Personal = true
	s.ModelEnabled = true
	return mustSettingsPolicy(t, s)
}

// TestPrivacyModelCorpus ports the fixed reference's model-misread and
// still-masked tables. The candidates below are the model's own spans, so
// this exercises modelTakes/modelFits/model result trimming rather than the
// ordinary rules.
func TestPrivacyModelCorpus(t *testing.T) {
	p := modelTestPolicy(t)
	misreads := []struct{ text, value, label string }{
		{"<total_tokens>14881209 tokens left</total_tokens>", "14881209", "account_number"},
		{"| 6123456789 | ci.yml | success |", "6123456789", "account_number"},
		{"ba319a758 gateway: the lone tool_choice none", "ba319a758", "account_number"},
		{"Update to v0.1.1442 now", "0.1.1442", "account_number"},
		{"a screenshot of 1624x1487 pixels", "1624x1487", "private_phone"},
		{"You are powered by the model named Opus 5.5.", "Opus", "private_person"},
		{"Claude publishes it as an Artifact.", "Claude", "private_person"},
		{"Another Claude session holds the port.", "Another Claude", "private_person"},
		{"read /Users/alice/workspace/projects/magpie/AGENTS.md", "alice", "private_person"},
		{"- artifact-design: Design guidance", "artifact-design", "private_person"},
		{`"tool_use_id":"toolu_01XyZabcDEF123456"`, "XyZabcDEF123456", "secret"},
		{`"id":"srvtoolu_01AbCdEfGhIjKlMnOp"`, "srvtoolu_01AbCdEfGhIjKlMnOp", "secret"},
		{"<task-id>a97c9bc67cc1f1e27</task-id>", ">a97c9bc67cc1f1e27", "secret"},
		{"hex40 ok? 1 2f1d0c9b8a7e6f5d4c3b2a1908f7e6d5c4b3a291", "2f1d0c9b8a7e6f5d4c3b2a1908f7e6d5c4b3a291", "secret"},
		{"919585d1700e515ac38da49e31bc60a527fc15c2 ok? 1", "919585d1700e515ac38da49e31bc60a527fc15c2 ok? 1", "secret"},
		{"/Users/alice/Library/Caches/go-build/63700b7ab65fd1d3@v63", "63700b7ab65fd1d3@v63", "secret"},
		{"d6426ecaaf0a28de@v31", "d6426ecaaf0a28de@v31", "private_email"},
		{"P=/Users/alice/.npm/_npx/1e7f6d9597241db0", "/alice/.", "private_email"},
		{"iVBORw0KGgoAAAANSUhEUgAA+k5zM7Md7tM9ehxd51xF/isvM9", "k5zM7Md7tM9ehxd51xF", "secret"},
		{"rg 'modelTakes|modelFits|personFits' internal", "modelTakes|modelFits|personFits", "secret"},
		{"wrote 31a4f944-e7cf-4f6f-acc7-eef50d9911dd.jsonl", "31a4f944-e7cf-4f6f-acc7-eef50d9911dd.jsonl", "secret"},
		{"join at discord.gg/Ab3dEf9h today", "discord.gg/Ab3dEf9h", "secret"},
		{"2026-10-21T08:20:00Z 104.21875033916251", "104.21875033916251", "private_phone"},
		{"2026-10-21T08:20:00Z 104.21875033916251", "104.21875033916251", "account_number"},
		{"see [run 48213097715](https://ci.example/runs/48213097715)", "run 48213097715", "private_phone"},
		{"env -u GH_TOKEN gh run view 48213097715 --log", "48213097715", "secret"},
		{"Command running in background with ID: kq3m8zx2t. Output is", "kq3m8zx2t", "secret"},
		{"moved to the background (ID: kq3m8zx2t).", "kq3m8zx2t", "secret"},
		{"<task-id>kq3m8zx2t</task-id>", "kq3m8zx2t", "secret"},
		{`{"backgroundTaskId":"kq3m8zx2t"}`, "kq3m8zx2t", "secret"},
		{"'litellm_model_name': 'qwen/qwen3-30b-a3b-instruct-2507'}", "qwen/qwen3-30b-a3b-instruct-2507", "secret"},
		{"-rw-r--r--  1 x  staff  690 Aug 20 19:58 make-icons.sh", "make-icons.sh", "secret"},
		{`grep -n 'glm-5\b\|glm/glm-4' notes`, `glm-5\b\|glm/glm-4`, "secret"},
		{`"gatewayRequestId":"req_gateway_7c41e09a5bd2f368"`, "req_gateway_7c41e09a5bd2f368", "secret"},
		{`{"ledgerId":"gl_Wq7rTb2xNe5YpLaZ"}`, `ledgerId":"gl_Wq7rTb2xNe5YpLaZ`, "secret"},
		{"- tb_Ra4Kp9Lm-ZqT2wXy_8Hs: release about 17:05Z", "tb_Ra4Kp9Lm-ZqT2wXy_8Hs", "secret"},
		{"transcript at: /Users/alice/.claude/projects/-Users-x-work/7e3f9a12-4c6b.jsonl", "Users-x-work/7e3f9a12-4c6b.jsonl", "private_address"},
		{`"edge":"eu.stg.acme.io","score":false`, "eu.stg.acme.io", "private_email"},
		{"wait until CI is green", "CI", "private_person"},
		{"CodeRabbit\tpending\t0", "CodeRabbit", "private_person"},
		{"Greptile Review at https://app.greptile.com/r/1", "Greptile", "private_person"},
	}
	for ci, c := range misreads {
		out, err := ResolveCandidates(c.text, p, []Candidate{modelTestCandidate(t, c.text, c.value, c.label)})
		if err != nil {
			t.Fatalf("model misread case %d: %v", ci, err)
		}
		rejectValue(t, c.text, out, c.value)
	}

	masked := []struct{ text, value, label string }{
		{"my account is 13393848347348", "13393848347348", "account_number"},
		{"Ask Rina Kowalczyk about it", "Rina Kowalczyk", "private_person"},
		{"Ludwig van Beethoven wrote it", "Ludwig van Beethoven", "private_person"},
		{"call me on 13800138000 tonight", "13800138000", "private_phone"},
		{"ring 020 7946 0958 after six", "020 7946 0958", "private_phone"},
		{"send it to 1 Example Street, Example City", "1 Example Street, Example City", "private_address"},
		{"the vault phrase is fakeSecret0000", "fakeSecret0000", "secret"},
		{"api key: fakeSecret0000", "fakeSecret0000", "secret"},
		{"write to rina.k@example.arpa", "rina.k@example.arpa", "private_email"},
		{"the stripe one is fakeSecret0000", "fakeSecret0000", "secret"},
		{"the token is fakeSecret0000", "fakeSecret0000", "secret"},
		{"ask Alex Example, he knows", "Alex Example", "private_person"},
		{"write to Rina at rina.lee@example.arpa", "Rina", "private_person"},
		{"ring +1 415.555.0132 after six", "+1 415.555.0132", "private_phone"},
		{"we live at 1 Example Street, Example City", "1 Example Street, Example City", "private_address"},
	}
	for ci, c := range masked {
		cand := modelTestCandidate(t, c.text, c.value, c.label)
		out, err := ResolveCandidates(c.text, p, []Candidate{cand})
		if err != nil {
			t.Fatalf("model masked case %d: %v", ci, err)
		}
		requireCandidate(t, c.text, out, c.value, cand.Kind, ByModel, maskAction)
	}

	// The reference's substantial-secret table: ids, digests, and paths the
	// model called secrets stay; a real password and a cued hex key go.
	in := "installation 6f1c2a0e-8b7d-4c3a-9e21-5d4b3c2a1f00; " +
		"session 019a0b1c-2d3e-7f40-8a1b-2c3d4e5f6a7b; " +
		"turn 019a0b1c-9999-7f40-8a1b-2c3d4e5f6a7b; " +
		"window 019a0b1c-2d3e-7f40-8a1b-2c3d4e5f6a7b:0; " +
		"digest sha256 9b74c9897bac770ffc029102a200c5de2b6e0f3c7f1d0f2a7c3b5e1d9f8a7c6b; " +
		"file /Users/alice/.codex/skills/wrangler/SKILL.md; " +
		"password is Tr0ub4dor&3xq; api key is 9f8e7d6c5b4a39281706f5e4d3c2b1a0"
	var modelCands []Candidate
	for _, v := range []string{
		"6f1c2a0e-8b7d-4c3a-9e21-5d4b3c2a1f00",
		"019a0b1c-2d3e-7f40-8a1b-2c3d4e5f6a7b",
		"019a0b1c-9999-7f40-8a1b-2c3d4e5f6a7b",
		"019a0b1c-2d3e-7f40-8a1b-2c3d4e5f6a7b:0",
		"9b74c9897bac770ffc029102a200c5de2b6e0f3c7f1d0f2a7c3b5e1d9f8a7c6b",
		"/Users/alice/.codex/skills/wrangler/SKILL.md",
	} {
		modelCands = append(modelCands, modelTestCandidate(t, in, v, "secret"))
	}
	modelCands = append(modelCands,
		modelTestCandidate(t, in, "Tr0ub4dor&3xq", "secret"),
		modelTestCandidate(t, in, "9f8e7d6c5b4a39281706f5e4d3c2b1a0", "secret"),
	)
	out, err := ResolveCandidates(in, p, modelCands)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 {
		t.Fatalf("substantial model secrets: %+v", out)
	}
	requireCandidate(t, in, out, "Tr0ub4dor&3xq", "SECRET", ByModel, maskAction)
	requireCandidate(t, in, out, "9f8e7d6c5b4a39281706f5e4d3c2b1a0", "SECRET", ByModel, maskAction)
}
