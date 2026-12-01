package control

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProcessStatusControlBoundary(t *testing.T) {
	coreBytes := int64(96 << 20)
	calls := 0
	handler := WithProcessStatus(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), func() ProcessStatus {
		calls++
		return ProcessStatus{
			Core:    ProcessMemory{Running: true, RSSBytes: &coreBytes},
			Privacy: ProcessMemory{Running: false, RSSBytes: nil},
		}
	})

	request := func(method, path, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.Host = testHost
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	w := request(http.MethodGet, ProcessStatusPath, testToken)
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("status = %d headers=%v", w.Code, w.Header())
	}
	var status ProcessStatus
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal("decode process status")
	}
	if !status.Core.Running || status.Core.RSSBytes == nil || *status.Core.RSSBytes != coreBytes || status.Privacy.Running || status.Privacy.RSSBytes != nil {
		t.Fatalf("status = %+v", status)
	}
	if calls != 1 {
		t.Fatalf("reader calls = %d", calls)
	}
	if w.Body.String() == "" || json.Valid(w.Body.Bytes()) == false {
		t.Fatal("invalid body")
	}

	for _, tc := range []struct {
		method string
		path   string
		token  string
		status int
	}{
		{http.MethodGet, ProcessStatusPath + "?x=1", testToken, http.StatusNotFound},
		{http.MethodGet, ProcessStatusPath + "/", testToken, http.StatusNotFound},
		{http.MethodPost, ProcessStatusPath, testToken, http.StatusMethodNotAllowed},
		{http.MethodGet, ProcessStatusPath, "", http.StatusUnauthorized},
		{http.MethodGet, ProcessStatusPath, "wrong", http.StatusUnauthorized},
	} {
		w := request(tc.method, tc.path, tc.token)
		if w.Code != tc.status {
			t.Fatalf("%s %s token=%q status = %d, want %d", tc.method, tc.path, tc.token, w.Code, tc.status)
		}
	}
}

func TestProcessStatusUnsupportedWithoutReader(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, ProcessStatusPath, nil)
	r.Host = testHost
	r.Header.Set("Authorization", "Bearer "+testToken)
	w := httptest.NewRecorder()
	NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost).ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d", w.Code)
	}
}
