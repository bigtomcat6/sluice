package control

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientActivityControlAuthAndBounds(t *testing.T) {
	calls := 0
	h := WithClientActivity(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), func() ClientActivityReport { calls++; return ClientActivityReport{Clients: []ClientActivity{}} })
	for _, tc := range []struct {
		method, path, body, token string
		want                      int
	}{{"GET", ClientActivityPath, "", testToken, 200}, {"GET", ClientActivityPath, "", "bad", 401}, {"POST", ClientActivityPath, "", testToken, 405}, {"GET", ClientActivityPath + "?x=1", "", testToken, 404}, {"GET", ClientActivityPath, "x", testToken, 400}} {
		req := httptest.NewRequest(tc.method, testBaseURL+tc.path, strings.NewReader(tc.body))
		req.RequestURI = req.URL.RequestURI()
		req.Header.Set("Authorization", "Bearer "+tc.token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatal(tc, rec.Code)
		}
	}
	if calls != 1 {
		t.Fatal(calls)
	}
}
