package pii

// Dormant synthetic quality diagnostic. Actual invocation uses the existing
// exclusive root, private environment and full-hash artifact-import contract.
import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"sluice/internal/privacy"
)

type qualityFixture struct{ code, text, person, prefix string }

var qualityDiagnosis = []qualityFixture{
	{"d01", "My name is Alice. TRIAL_SYNTHETIC_MARKER synthetic sample 0", "Alice", "My name is Alice."},
	{"d02", "My name is Alice. TRIAL_SYNTHETIC_MARKER synthetic sample 1", "Alice", "My name is Alice."},
	{"d03", "My name is Alice. TRIAL_SYNTHETIC_MARKER synthetic sample 2", "Alice", "My name is Alice."},
	{"d04", "Alice TRIAL_SYNTHETIC_MARKER repeated history", "Alice", "Alice"},
	{"d05", "My name is Nora Patel. BUILD_TRACE_73 completed.", "Nora Patel", "My name is Nora Patel."},
	{"d06", "Contact Mateo Rivera before deploying BUILD_JOB_82.", "Mateo Rivera", "Contact Mateo Rivera before deploying"},
	{"d07", "联系人：王小明。TRACE_EVENT_94 已完成。", "王小明", "联系人：王小明。"},
	{"d08", "Je m'appelle Élodie Martin. BUILD_EVENT_62 terminé.", "Élodie Martin", "Je m'appelle Élodie Martin."},
	{"d09", "担当者：田中太郎。BUILD_EVENT_81 完了。", "田中太郎", "担当者：田中太郎。"},
	{"d10", "My name is Samira Haddad and I maintain the build.", "Samira Haddad", "My name is Samira Haddad and I maintain the build."},
	{"d11", "RouterService BUILD_EVENT_12 completed.", "", "RouterService"},
	{"d12", "ClassName snake_case is a variable.", "", "ClassName"},
	{"d13", "AliceService BUILD_EVENT_13 completed.", "", "AliceService"},
	{"d14", "The quiet sky is blue. BUILD_EVENT_14 completed.", "", "The quiet sky is blue."},
	{"d15", "README.md BUILD_EVENT_15 completed.", "", "README.md"},
	{"d16", "HTTP_SERVER BUILD_EVENT_16 completed.", "", "HTTP_SERVER"},
}

type qualityShape struct{ Raw, Covering, Exact, MarkerOverlap, Accepted, AcceptedCovering int }
type qualityRow struct {
	Code                    string
	Direct, Backend, Prefix qualityShape
	Equal                   bool
}

func qualityObserve(text, person string, spans []privacy.Found, p privacy.Policy) qualityShape {
	r := qualityShape{Raw: len(spans)}
	var candidates []privacy.Candidate
	a := strings.Index(text, person)
	for _, s := range spans {
		if s.Label != "private_person" {
			continue
		}
		candidates = append(candidates, privacy.Candidate{Start: s.Start, End: s.End, Kind: "PERSON", By: privacy.ByModel})
		if person != "" && s.Start <= a && s.End >= a+len(person) {
			r.Covering++
			if s.Start == a && s.End == a+len(person) {
				r.Exact++
			}
		}
		if strings.Contains(text[s.Start:s.End], "_") {
			r.MarkerOverlap++
		}
	}
	cs, e := privacy.ResolveCandidates(text, p, candidates)
	if e != nil {
		return r
	}
	for _, c := range cs {
		if c.Kind == "PERSON" {
			r.Accepted++
			if person != "" && c.Start <= a && c.End >= a+len(person) {
				r.AcceptedCovering++
			}
		}
	}
	return r
}

func TestPrivacyQualityDiagnostic(t *testing.T) {
	if os.Getenv("MODELROUTER_PRIVACY_TRIAL_MODE") != "history" {
		t.Skip("explicit_trial_only")
	}
	root := os.Getenv("MODELROUTER_PRIVACY_TRIAL_ROOT")
	original, e := trialRoot(root)
	if e != nil {
		t.Fatal("case=q-root")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	installer, e := NewInstaller(ctx, filepath.Join(root, "state"), PinnedManifest(), InstallDeps{})
	if e != nil {
		t.Fatal("case=q-installer")
	}
	var counters []*trialFrames
	key := bytes.Repeat([]byte{47}, 32)
	deps := BackendDeps{Installer: installer, CacheKey: func() ([]byte, error) { return key, nil }}
	deps.Factory = func(c context.Context, a *VerifiedArtifacts, cpu bool, d ProcessDeps) (*Helper, error) {
		h, e := StartHelper(c, a, cpu, d)
		if e == nil {
			w := newTrialFrames(h.stdin)
			h.stdin = w
			counters = append(counters, w)
		}
		return h, e
	}
	b, e := NewBackend(ctx, filepath.Join(root, "state"), deps)
	if e != nil {
		t.Fatal("case=q-backend")
	}
	defer func() {
		if b.Close(context.Background()) != nil {
			t.Error("case=q-join")
		}
	}()
	anchor, e := os.OpenRoot(root)
	if e != nil {
		t.Fatal("case=q-anchor")
	}
	defer anchor.Close()
	repo, e := privacy.OpenRepository(filepath.Join(root, "quality-policy"), privacy.RepositoryOptions{DurableAncestor: anchor})
	if e != nil {
		t.Fatal("case=q-repo")
	}
	defer repo.Close()
	service, e := privacy.NewService(ctx, repo, privacy.ServiceDeps{Model: b})
	if e != nil {
		t.Fatal("case=q-service")
	}
	doc := service.Inspect()
	settings := doc.Settings
	// This opt-in fixture constructs only the Q8 Privacy Filter backend. The
	// first-run policy selects AstrLink Guard, so bind the Q8 detector
	// explicitly before the save makes model detection reachable.
	settings.ModelID = privacy.ModelPrivacyFilter
	settings.Enabled = true
	settings.Personal = true
	settings.ModelEnabled = true
	if _, e = service.Update(ctx, privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: settings}); e != nil {
		t.Fatal("case=q-policy")
	}
	p := service.Freeze()
	credential, e := installer.Verify(ctx)
	if e != nil {
		t.Fatal("case=q-verify")
	}
	h, e := StartHelper(ctx, credential, false, ProcessDeps{})
	if e != nil {
		t.Fatal("case=q-helper")
	}
	var rows []qualityRow
	fixtures := append(append([]qualityFixture{}, qualityDiagnosis...), qualityHeldout...)
	for i := 0; i < 20; i++ {
		fixtures = append(fixtures, qualityFixture{code: "q" + strconv.Itoa(i), text: "My name is Alice. TRIAL_SYNTHETIC_MARKER synthetic sample " + strconv.Itoa(i), person: "Alice"})
	}
	for _, f := range fixtures {
		direct, e := h.Classify(ctx, []string{f.text})
		if e != nil {
			t.Fatal("case=q-direct")
		}
		if f.prefix == "" {
			f.prefix = f.text
		}
		prefix, e := h.Classify(ctx, []string{f.prefix})
		if e != nil {
			t.Fatal("case=q-prefix")
		}
		rows = append(rows, qualityRow{Code: f.code, Direct: qualityObserve(f.text, f.person, direct[0], p), Prefix: qualityObserve(f.prefix, f.person, prefix[0], p)})
	}
	if h.Close(context.Background()) != nil {
		t.Fatal("case=q-direct-join")
	}
	for i, f := range fixtures {
		if i == len(qualityDiagnosis)+len(qualityHeldout) {
			if b.ResetCache(ctx) != nil {
				t.Fatal("case=q-reset")
			}
		}
		got, e := b.Find(ctx, []string{f.text}, privacy.RequestPriority, b.ArtifactIdentity())
		if e != nil {
			t.Fatal("case=q-find")
		}
		rows[i].Backend = qualityObserve(f.text, f.person, got.Matches[0], p)
		rows[i].Equal = rows[i].Direct == rows[i].Backend
	}
	mask := func(text string, n int) int {
		store, e := privacy.NewTokenStore(key, privacy.DefaultMemoryLimits())
		if e != nil {
			t.Fatal("case=q-store")
		}
		messages := make([]map[string]string, n)
		for i := range messages {
			messages[i] = map[string]string{"role": "user", "content": text}
		}
		body, e := json.Marshal(map[string]any{"messages": messages})
		if e != nil {
			t.Fatal("case=q-json")
		}
		prepared, e := privacy.NewEngine(store, b).MaskJSON(ctx, p, privacy.Scope{SessionHMAC: "synthetic-quality", LinkID: "quality"}, body, privacy.RequestPriority)
		if e != nil || prepared == nil {
			t.Fatal("case=q-engine")
		}
		defer prepared.Close()
		var result struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if json.Unmarshal(prepared.Body(), &result) != nil || len(result.Messages) != n {
			t.Fatal("case=q-shape")
		}
		found := false
		for _, hit := range prepared.Hits() {
			found = found || hit.By == privacy.ByModel && hit.Kind == "PERSON"
		}
		masked := 0
		for _, m := range result.Messages {
			if !strings.Contains(m.Content, "Alice") && found {
				masked++
			}
		}
		return masked
	}
	originalMasked := 0
	for _, f := range fixtures[len(fixtures)-20:] {
		originalMasked += mask(f.text, 1)
	}
	if b.ResetCache(ctx) != nil {
		t.Fatal("case=q-history-reset")
	}
	texts := make([]string, 8)
	for i := range texts {
		texts[i] = "Alice TRIAL_SYNTHETIC_MARKER repeated history"
	}
	history, e := b.Find(ctx, texts, privacy.RequestPriority, b.ArtifactIdentity())
	if e != nil {
		t.Fatal("case=q-history")
	}
	var historyRows []qualityShape
	for i, text := range texts {
		historyRows = append(historyRows, qualityObserve(text, "Alice", history.Matches[i], p))
	}
	framesBefore, textsBefore, validBefore := trialFrameTotals(counters)
	historyMasked := mask(texts[0], 8)
	if _, e = b.Find(ctx, texts, privacy.RequestPriority, b.ArtifactIdentity()); e != nil {
		t.Fatal("case=q-history-repeat")
	}
	framesAfter, textsAfter, validAfter := trialFrameTotals(counters)
	cacheNoSubmission := validBefore && validAfter && framesBefore == framesAfter && textsBefore == textsAfter
	if b.Close(context.Background()) != nil {
		t.Fatal("case=q-final-join")
	}
	if service.Close(context.Background()) != nil {
		t.Fatal("case=q-service-join")
	}
	now, e := trialRoot(root)
	if e != nil || !os.SameFile(original, now) {
		t.Fatal("case=q-root-change")
	}
	out, e := os.OpenFile(filepath.Join(root, "quality-diagnostic.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		t.Fatal("case=q-output")
	}
	defer out.Close()
	if json.NewEncoder(out).Encode(struct {
		Rows                                      []qualityRow
		History                                   []qualityShape
		OriginalEngineMasked, HistoryEngineMasked int
		CacheNoSubmission, Joined                 bool
		Artifact                                  privacy.ModelIdentity
	}{rows, historyRows, originalMasked, historyMasked, cacheNoSubmission, true, b.ArtifactIdentity()}) != nil {
		t.Fatal("case=q-write")
	}
}

// Frozen before the first implementation edit. IDs are the only corpus values
// written to diagnostics. This set is disjoint from the exploratory fixtures.
var qualityHeldout = []qualityFixture{
	{"h01", "My name is Priya Nair. RELEASE_TRACE_51 ready.", "Priya Nair", ""},
	{"h02", "Jonas Weber BUILD_TASK_31 repeated history", "Jonas Weber", ""},
	{"h03", "Please contact Leila Mansour before BUILD_STEP_22 starts.", "Leila Mansour", ""},
	{"h04", "BUILD_NOTE_41: My name is Diego Santos.", "Diego Santos", ""},
	{"h05", "The maintainer is Amara Okafor. trace_event_11 is complete.", "Amara Okafor", ""},
	{"h06", "I am Henrik Larsen. build_job_72 ended.", "Henrik Larsen", ""},
	{"h07", "Nina Kovalenko\nTRACE_TASK_42\nwill join tomorrow.", "Nina Kovalenko", ""},
	{"h08", "Send the note to Oliver Chen, BUILD_TRACE_12.", "Oliver Chen", ""},
	{"h09", "联系人：赵敏。BUILD_TRACE_92 已完成。", "赵敏", ""},
	{"h10", "负责人：林志远。trace_event_44。", "林志远", ""},
	{"h11", "RELEASE_TASK_63，联系人：陈晓梅。", "陈晓梅", ""},
	{"h12", "担当者は鈴木花子です。BUILD_TASK_86。", "鈴木花子", ""},
	{"h13", "Je m'appelle Camille Bernard. TRACE_EVENT_91 terminé.", "Camille Bernard", ""},
	{"h14", "Mein Name ist Anna Schneider. BUILD_JOB_76 beendet.", "Anna Schneider", ""},
	{"h15", "Me llamo Lucía Torres. TRACE_EVENT_28 completado.", "Lucía Torres", ""},
	{"h16", "Contact Sofia de Vries. BUILD_EVENT_53 passed.", "Sofia de Vries", ""},
	{"h17", "Contact Patrick O'Neill. BUILD_TRACE_61 ready.", "Patrick O'Neill", ""},
	{"h18", "My name is Amina Yusuf and I maintain this project.", "Amina Yusuf", ""},
	{"h19", "TRACE_EVENT_83\nMy name is Daniel Rossi.\nBUILD_TASK_27", "Daniel Rossi", ""},
	{"h20", "Contact Mei Tan for the report. audit_event_45 finished.", "Mei Tan", ""},
	{"n01", "const TitleCase = snake_case;", "", ""},
	{"n02", "function TitleCase(snake_case) { return true; }", "", ""},
	{"n03", "obj.TitleCase = snake_case;", "", ""},
	{"n04", "const { TitleCase } = snake_case;", "", ""},
	{"n05", "read /opt/TitleCase/snake_case/config.json", "", ""},
	{"n06", "open TitleCase.ts then run snake_case", "", ""},
	{"n07", "https://TitleCase.example.net/snake_case/", "", ""},
	{"n08", "`TitleCase snake_case` is quoted code.", "", ""},
	{"n09", "```go\nvar TitleCase = snake_case\n```", "", ""},
	{"n10", "The snake_case variable stores the numeric result.", "", ""},
	{"n11", "A quiet sky is blue. BUILD_EVENT_67 completed.", "", ""},
	{"n12", "Use snake_case to format the output table.", "", ""},
	{"n13", "Claude BUILD_EVENT_54 completed.", "", ""},
	{"n14", "ChatGPT TRACE_EVENT_36 is ready.", "", ""},
	{"n15", "CodeRabbit BUILD_TASK_24 pending.", "", ""},
	{"n16", "Microsoft Windows BUILD_EVENT_25 ready.", "", ""},
	{"n17", "RouterService TRACE_EVENT_18 completed.", "", ""},
	{"n18", "HTTP_SERVER TRACE_EVENT_49 completed.", "", ""},
	{"n19", "TitleCase/snake_case.md", "", ""},
	{"n20", "{\"TitleCase\": \"snake_case\"}", "", ""},
	{"n21", "import TitleCase from './snake_case.js'", "", ""},
	{"n22", "Build Status: TRACE_EVENT_87 completed.", "", ""},
	{"n23", "TRACE_EVENT_47。测试正常，系统没有联系人。", "", ""},
	{"n24", "The documentation describes AliceService and the snake_case option.", "", ""},
}
