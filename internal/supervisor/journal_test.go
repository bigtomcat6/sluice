package supervisor

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

func newJournalTestStore(t *testing.T) (*JournalStore, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "runtime")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, platform.ManagerStateName)
	store, err := NewJournalStore(path)
	if err != nil {
		t.Fatal(err)
	}
	return store, path
}

func writeJournalRaw(t *testing.T, path, raw string) {
	t.Helper()
	if err := platform.WritePrivateFile(path, []byte(raw)); err != nil {
		t.Fatal(err)
	}
}

func readJournalRaw(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := platform.ReadPrivateFile(path, maxJournalBytes)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func restoreJournalSeams(t *testing.T) {
	t.Helper()
	createTemp, write, fileSync, rename, dirSync, remove, verifyDir, verifyFile :=
		journalCreateTemp, journalWrite, journalFileSync, journalRename, journalDirSync,
		journalRemove, journalVerifyDir, journalVerifyFile
	t.Cleanup(func() {
		journalCreateTemp, journalWrite, journalFileSync, journalRename, journalDirSync,
			journalRemove, journalVerifyDir, journalVerifyFile =
			createTemp, write, fileSync, rename, dirSync, remove, verifyDir, verifyFile
	})
}

func TestJournalRequiredSchema(t *testing.T) {
	base := `{"version":1,"revision":"0","job":null,"launch_target":null,"previous_version":null,"auto_policy":{"enabled":false},"skipped_candidates":[],"recent_commands":[],"manual_stop":null,"execution":null}`
	cases := map[string]string{
		"missing revision":       strings.Replace(base, `"revision":"0",`, ``, 1),
		"null revision":          strings.Replace(base, `"revision":"0"`, `"revision":null`, 1),
		"numeric revision":       strings.Replace(base, `"revision":"0"`, `"revision":0`, 1),
		"noncanonical revision":  strings.Replace(base, `"revision":"0"`, `"revision":"00"`, 1),
		"missing job":            strings.Replace(base, `"job":null,`, ``, 1),
		"wrong job type":         strings.Replace(base, `"job":null`, `"job":[]`, 1),
		"missing launch":         strings.Replace(base, `"launch_target":null,`, ``, 1),
		"wrong launch type":      strings.Replace(base, `"launch_target":null`, `"launch_target":[]`, 1),
		"missing previous":       strings.Replace(base, `"previous_version":null,`, ``, 1),
		"wrong previous type":    strings.Replace(base, `"previous_version":null`, `"previous_version":[]`, 1),
		"missing policy":         strings.Replace(base, `"auto_policy":{"enabled":false},`, ``, 1),
		"null policy":            strings.Replace(base, `"auto_policy":{"enabled":false}`, `"auto_policy":null`, 1),
		"policy missing enabled": strings.Replace(base, `"auto_policy":{"enabled":false}`, `"auto_policy":{}`, 1),
		"missing skipped":        strings.Replace(base, `"skipped_candidates":[],`, ``, 1),
		"null skipped":           strings.Replace(base, `"skipped_candidates":[]`, `"skipped_candidates":null`, 1),
		"missing recent":         strings.Replace(base, `"recent_commands":[],`, ``, 1),
		"null recent":            strings.Replace(base, `"recent_commands":[]`, `"recent_commands":null`, 1),
		"missing manual":         strings.Replace(base, `,"manual_stop":null`, ``, 1),
		"wrong manual type":      strings.Replace(base, `"manual_stop":null`, `"manual_stop":[]`, 1),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			store, path := newJournalTestStore(t)
			writeJournalRaw(t, path, raw)
			if _, err := store.Load(); err == nil {
				t.Fatalf("load accepted %s", raw)
			}
			next := testEmptyJournal()
			next.Revision = 1
			if err := store.Save(0, next); err == nil {
				t.Fatal("save overwrote an invalid schema")
			}
			if got := string(readJournalRaw(t, path)); got != raw {
				t.Fatalf("invalid bytes changed:\nwant %s\ngot  %s", raw, got)
			}
		})
	}
}

func syncCallCounter(failOn map[int]bool) func(string) error {
	return func(dir string) error {
		journalSyncCount++
		if failOn[journalSyncCount] {
			return errors.New("injected directory sync failure")
		}
		return journalSyncProduction(dir)
	}
}

var (
	journalSyncCount      int
	journalSyncProduction = func(dir string) error {
		handle, err := os.Open(dir)
		if err != nil {
			return err
		}
		defer handle.Close()
		return handle.Sync()
	}
)

func assertUncertainFresh(t *testing.T, path string) {
	t.Helper()
	fresh, err := NewJournalStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Load(); !errors.Is(err, ErrJournalUncertain) {
		t.Fatalf("fresh load = %v, want uncertain", err)
	}
}

func rawJournal(t *testing.T, journal Journal) []byte {
	t.Helper()
	raw, err := json.Marshal(journal)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func mutateJournal(t *testing.T, raw []byte, mutate func(map[string]any)) []byte {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	mutate(document)
	out, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestJournalNestedRequiredSchema(t *testing.T) {
	jobBase := rawJournal(t, testWaitingJournal())
	jobMutations := map[string]func(map[string]any){
		"job activation missing": func(doc map[string]any) { delete(doc["job"].(map[string]any), "activation") },
		"job activation null":    func(doc map[string]any) { doc["job"].(map[string]any)["activation"] = nil },
		"job activation reached missing": func(doc map[string]any) {
			delete(doc["job"].(map[string]any)["activation"].(map[string]any), "reached")
		},
		"job activation reached null": func(doc map[string]any) {
			doc["job"].(map[string]any)["activation"].(map[string]any)["reached"] = nil
		},
		"job activation operation missing": func(doc map[string]any) {
			delete(doc["job"].(map[string]any)["activation"].(map[string]any), "operation_id")
		},
		"job restore latch missing": func(doc map[string]any) { delete(doc["job"].(map[string]any), "restore_attempted") },
		"job restore latch null":    func(doc map[string]any) { doc["job"].(map[string]any)["restore_attempted"] = nil },
		"job target identity missing": func(doc map[string]any) {
			delete(doc["job"].(map[string]any), "target_identity")
		},
		"job target fingerprint missing": func(doc map[string]any) {
			delete(doc["job"].(map[string]any), "target_launch_fingerprint")
		},
		"job source missing": func(doc map[string]any) { delete(doc["job"].(map[string]any), "source") },
		"job target missing": func(doc map[string]any) { delete(doc["job"].(map[string]any), "target") },
	}

	manual := testWaitingJournal()
	manual.Job = nil
	manual, _ = mustReduce(t, manual, ManualStopEvent{
		OperationID: opA, ExpectedRevision: manual.Revision, Kind: lifecycle.MethodStop,
		Identity:        lifecycle.Identity{PID: 6000, StartedAt: 1700000001000},
		Command:         acceptedReceipt(opA, "manual"),
		LaunchTarget:    testWaitingJournal().LaunchTarget,
		PreviousVersion: testWaitingJournal().PreviousVersion,
	})
	manualBase := rawJournal(t, manual)
	manualMutations := map[string]func(map[string]any){
		"manual force marker missing": func(doc map[string]any) { delete(doc["manual_stop"].(map[string]any), "force_attempt") },
		"manual recovered missing":    func(doc map[string]any) { delete(doc["manual_stop"].(map[string]any), "recovered") },
		"manual recovered null":       func(doc map[string]any) { doc["manual_stop"].(map[string]any)["recovered"] = nil },
		"manual abort missing":        func(doc map[string]any) { delete(doc["manual_stop"].(map[string]any), "restart_aborted") },
		"manual abort null":           func(doc map[string]any) { doc["manual_stop"].(map[string]any)["restart_aborted"] = nil },
		"manual command missing":      func(doc map[string]any) { delete(doc["manual_stop"].(map[string]any), "command") },
		"manual command null":         func(doc map[string]any) { doc["manual_stop"].(map[string]any)["command"] = nil },
		"manual command revision missing": func(doc map[string]any) {
			delete(doc["manual_stop"].(map[string]any)["command"].(map[string]any), "accepted_revision")
		},
	}

	_, identity := testManualStopJournal(t, lifecycle.MethodStop, "manual")
	forceJournal, _ := testManualStopJournal(t, lifecycle.MethodStop, "manual")
	forceJournal, _ = mustReduce(t, forceJournal, ForceAcceptEvent{OperationID: opB, StopOperationID: opA, ExpectedRevision: forceJournal.Revision, ExpectedCore: identity, RequestDigest: digestFor("force")})
	forceBase := rawJournal(t, forceJournal)
	forceMutations := map[string]func(map[string]any){
		"force receipt missing": func(doc map[string]any) {
			delete(doc["manual_stop"].(map[string]any)["force_attempt"].(map[string]any), "receipt")
		},
		"force not_sent missing": func(doc map[string]any) {
			delete(doc["manual_stop"].(map[string]any)["force_attempt"].(map[string]any), "not_sent")
		},
		"force not_sent null": func(doc map[string]any) {
			doc["manual_stop"].(map[string]any)["force_attempt"].(map[string]any)["not_sent"] = nil
		},
		"force receipt result missing": func(doc map[string]any) {
			delete(doc["manual_stop"].(map[string]any)["force_attempt"].(map[string]any)["receipt"].(map[string]any), "result_code")
		},
	}

	recent := testEmptyJournal()
	recent, _ = mustReduce(t, recent, RecordCommandEvent{ExpectedRevision: 0, Receipt: lifecycle.CommandReceipt{ID: opC, RequestDigest: digestFor("recent"), AcceptedRevision: 1, State: lifecycle.CommandStateAccepted}})
	recentBase := rawJournal(t, recent)
	recentMutations := map[string]func(map[string]any){
		"recent accepted revision missing": func(doc map[string]any) {
			delete(doc["recent_commands"].([]any)[0].(map[string]any), "accepted_revision")
		},
	}

	groups := map[string]struct {
		base      []byte
		mutations map[string]func(map[string]any)
	}{
		"job":     {jobBase, jobMutations},
		"manual":  {manualBase, manualMutations},
		"force":   {forceBase, forceMutations},
		"receipt": {recentBase, recentMutations},
	}
	for name, group := range groups {
		t.Run(name+" base is valid", func(t *testing.T) {
			store, path := newJournalTestStore(t)
			writeJournalRaw(t, path, string(group.base))
			if _, err := store.Load(); err != nil {
				t.Fatalf("valid base rejected: %v", err)
			}
		})
		for mutation, mutate := range group.mutations {
			t.Run(name+" "+mutation, func(t *testing.T) {
				raw := mutateJournal(t, group.base, mutate)
				store, path := newJournalTestStore(t)
				writeJournalRaw(t, path, string(raw))
				if _, err := store.Load(); err == nil {
					t.Fatal("nested schema violation was accepted")
				}
				next := testEmptyJournal()
				next.Revision = 1
				if err := store.Save(0, next); err == nil {
					t.Fatal("save overwrote invalid nested schema")
				}
				if got := string(readJournalRaw(t, path)); got != string(raw) {
					t.Fatal("invalid nested bytes changed")
				}
			})
		}
	}
}
