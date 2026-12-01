package ratelimit

import (
	"bytes"
	"net/http"
	"testing"
	"time"
)

func TestRateLimitIdentity(t *testing.T) {
	store := testStore(t, 16, time.Minute)
	target := Target{Revision: "rev-1", ProviderID: "provider", UpstreamModel: "wire-model"}
	now := time.Date(2026, 11, 14, 11, 0, 0, 0, time.UTC)
	for _, path := range []string{"/v1/chat/completions", "/v1/responses"} {
		t.Run(path, func(t *testing.T) {
			req := identityRequest(t, "https://api.openai.com"+path, "Bearer key-a", "", "")
			handle := store.Prepare(target, req)
			store.Observe(handle, liveObservation(now, now.Add(time.Minute)))
			if _, ok := store.Snapshot(target, req, now); !ok {
				t.Fatal("exact final request was not observable")
			}
		})
	}
	t.Run("equivalent 443", func(t *testing.T) {
		req := identityRequest(t, "https://api.openai.com:443/v1/chat/completions", "Bearer key-a", "", "")
		store.Observe(store.Prepare(target, req), liveObservation(now, now.Add(time.Minute)))
		if _, ok := store.Snapshot(target, req, now); !ok {
			t.Fatal("explicit 443 was not normalized")
		}
	})
	t.Run("same identity different request", func(t *testing.T) {
		first := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer key-a", "", "")
		second := identityRequest(t, "https://API.OPENAI.COM:443/v1/chat/completions", "Bearer key-a", "", "")
		store.Observe(store.Prepare(target, first), liveObservation(now, now.Add(time.Minute)))
		if _, ok := store.Snapshot(target, second, now); !ok {
			t.Fatal("equivalent actual identity was isolated")
		}
	})
	t.Run("template override", func(t *testing.T) {
		template := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer override-key", "", "")
		credential := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer credential-key", "", "")
		store.Observe(store.Prepare(target, template), liveObservation(now, now.Add(time.Minute)))
		if _, ok := store.Snapshot(target, credential, now); ok {
			t.Fatal("template Authorization was not the final identity")
		}
	})
	t.Run("organization and project isolation", func(t *testing.T) {
		base := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer key-a", "", "")
		org := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer key-a", "org-a", "")
		project := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer key-a", "", "project-a")
		both := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer key-a", "org-a", "project-a")
		other := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer key-a", "org-b", "project-a")
		store.Observe(store.Prepare(target, base), liveObservation(now, now.Add(time.Minute)))
		for name, req := range map[string]*http.Request{"org": org, "project": project, "both": both, "other": other} {
			if _, ok := store.Snapshot(target, req, now); ok {
				t.Fatalf("%s identity inherited the default scope", name)
			}
		}
	})
	t.Run("duplicate identity headers", func(t *testing.T) {
		req := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer key-a", "", "")
		req.Header["authorization"] = []string{"Bearer key-a"}
		if handle := store.Prepare(target, req); handle != (Handle{}) {
			t.Fatal("case-duplicate Authorization was accepted")
		}
		req = identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer key-a", "org-a", "")
		req.Header["openai-organization"] = []string{"org-b"}
		if handle := store.Prepare(target, req); handle != (Handle{}) {
			t.Fatal("case-duplicate organization was accepted")
		}
		req = identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer key-a", "", "")
		req.Header["authorization"] = nil
		if handle := store.Prepare(target, req); handle != (Handle{}) {
			t.Fatal("empty case-duplicate Authorization was accepted")
		}
	})
}

func TestRateLimitIdentityRejectsURL(t *testing.T) {
	store := testStore(t, 16, time.Minute)
	target := Target{Revision: "rev-1", ProviderID: "provider", UpstreamModel: "wire-model"}
	for _, tc := range []struct {
		name string
		url  string
		host string
	}{
		{"http", "http://api.openai.com/v1/chat/completions", ""},
		{"lookalike host", "https://evilapi.openai.com/v1/chat/completions", ""},
		{"suffix host", "https://api.openai.com.evil/v1/chat/completions", ""},
		{"subdomain", "https://sub.api.openai.com/v1/chat/completions", ""},
		{"trailing dot", "https://api.openai.com./v1/chat/completions", ""},
		{"wrong port", "https://api.openai.com:8443/v1/chat/completions", ""},
		{"userinfo", "https://user@api.openai.com/v1/chat/completions", ""},
		{"host conflict", "https://api.openai.com/v1/chat/completions", "evil.example"},
		{"encoded path", "https://api.openai.com/v1/%63hat/completions", ""},
		{"double slash", "https://api.openai.com//v1/chat/completions", ""},
		{"trailing slash", "https://api.openai.com/v1/chat/completions/", ""},
		{"query", "https://api.openai.com/v1/chat/completions?stream=false", ""},
		{"fragment", "https://api.openai.com/v1/chat/completions#x", ""},
		{"other path", "https://api.openai.com/v1/models", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := identityRequest(t, tc.url, "Bearer key-a", "", "")
			req.Host = tc.host
			if handle := store.Prepare(target, req); handle != (Handle{}) {
				t.Fatal("non-official URL was accepted")
			}
		})
	}
}

func identityRequest(t *testing.T, rawURL, authorization, organization, project string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, rawURL, bytes.NewReader(nil))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", authorization)
	if organization != "" {
		req.Header.Set("OpenAI-Organization", organization)
	}
	if project != "" {
		req.Header.Set("OpenAI-Project", project)
	}
	return req
}

func liveObservation(observedAt, resetAt time.Time) Observation {
	return Observation{
		ObservedAt:    observedAt,
		Requests:      Window{Limit: Number{Value: 10, Known: true}, Remaining: Number{Value: 9, Known: true}, ResetAt: resetAt},
		Tokens:        Window{Limit: Number{Value: 100, Known: true}, Remaining: Number{Value: 90, Known: true}, ResetAt: resetAt},
		ProjectTokens: Window{Limit: Number{Value: 1000, Known: true}, Remaining: Number{Value: 900, Known: true}, ResetAt: resetAt},
	}
}
