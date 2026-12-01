package session

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/credentials"
)

func mutPair() credentials.AccountFile {
	return credentials.AccountFile{Version: 1, Accounts: []credentials.Account{{ID: "a", Provider: "openrouter", Auth: mutAPI("FIX1_SENTINEL_A")}, {ID: "b", Provider: "deepseek", Auth: mutAPI("FIX1_SENTINEL_B")}}, Retired: []string{}}
}

// Retain the lifecycle proof independently of the removed deletion API.
func TestAccountCompletionClaimOnce(t *testing.T) {
	for _, concurrent := range []bool{false, true} {
		t.Run(map[bool]string{false: "duplicate", true: "concurrent copies"}[concurrent], func(t *testing.T) {
			h := newMutHarness(t, mutPair(), mutOptions{})
			hash := strings.Repeat("a", 64)
			first, _, err := h.router.Begin(context.Background(), "e1", hash, hotRequest(t, "user"), hotTime)
			if err != nil {
				t.Fatal(err)
			}
			second, _, err := h.router.Begin(context.Background(), "e1", hash, hotRequest(t, "user"), hotTime)
			if err != nil {
				t.Fatal(err)
			}
			for _, ep := range []string{"e1", "e2"} {
				if _, err := h.router.Pin(context.Background(), ep, "b", ""); err != nil {
					t.Fatal(err)
				}
			}
			h.router.End(first, hotTime, nil, false)
			var wg sync.WaitGroup
			reason := "tool_calls"
			for i := 0; i < 16; i++ {
				copy := *first
				if concurrent {
					wg.Add(1)
					go func() { defer wg.Done(); h.router.End(&copy, hotTime.Add(time.Hour), &reason, false) }()
				} else {
					h.router.End(&copy, hotTime.Add(time.Hour), &reason, false)
				}
			}
			wg.Wait()
			if got := h.runtime.InflightRequestsLocked(); got != 1 {
				t.Fatal("duplicate End stole another logical registration", got)
			}
			obs := h.router.Observations()
			if len(obs) != 1 || obs[0].Inflight != 1 || obs[0].FinishReason != nil || obs[0].LastActivityMS != hotTime.UnixMilli() {
				t.Fatal("duplicate End changed observation", obs)
			}
			h.router.End(second, hotTime, nil, false)
			if got := h.runtime.InflightRequestsLocked(); got != 0 {
				t.Fatal("completion leaked logical registration", got)
			}
		})
	}
}

func TestAccountBeginFailuresDoNotRegister(t *testing.T) {
	for _, cut := range []string{"credential", "request-id", "start-turn"} {
		t.Run(cut, func(t *testing.T) {
			h := newMutHarness(t, mutPair(), mutOptions{})
			beforeBindings, beforeRequests := countSessionRows(t, h.db)
			switch cut {
			case "credential":
				h.router.resolve = func(context.Context, credentials.Ref) (string, error) {
					return "", &credentials.Error{Code: credentials.CodeMissing}
				}
			case "request-id":
				h.router.newID = func() (string, error) { return "", errors.New("request id cut") }
			case "start-turn":
				if _, err := h.db.Exec(`CREATE TRIGGER fix1_start_cut BEFORE INSERT ON request_records BEGIN SELECT RAISE(FAIL, 'synthetic start cut'); END`); err != nil {
					t.Fatal(err)
				}
			}
			sel, key, err := h.router.Begin(context.Background(), "e1", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
			if err == nil || sel != nil || key != "" {
				t.Fatal("failed Begin handed out registration/key")
			}
			if h.runtime.inflight["a"].Load() != 0 || len(h.router.Observations()) != 0 {
				t.Fatal("failed Begin leaked registration")
			}
			afterBindings, afterRequests := countSessionRows(t, h.db)
			if beforeBindings != afterBindings || beforeRequests != afterRequests {
				t.Fatal("failed Begin left partial durable registration")
			}
			for _, state := range h.router.states {
				if state.refs != 0 {
					t.Fatal("failed Begin leaked registry reference")
				}
			}
		})
	}
}
