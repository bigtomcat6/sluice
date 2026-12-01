package configured

import "testing"

func TestDataResourceRawURI(t *testing.T) {
	for _, tc := range []struct{ uri, id, resource, code string }{
		{"/v1/models", "", "models", ""}, {"/v1/chat/completions", "", "chat", ""},
		{"/plan/v1/models", "", "", "not_found"}, {"/code/v1/chat/completions", "", "", "not_found"},
		{"/plan/v1", "", "", "not_found"}, {"/plan/v1/unknown", "", "", "not_found"}, {"/unknown/v1/models", "", "", "not_found"},
		{"/plan/v1/models?", "", "", "invalid_path"}, {"/plan/v1/models#", "", "", "invalid_path"}, {"/plan/v1/models/", "", "", "invalid_path"},
		{"/plan//v1/models", "", "", "invalid_path"}, {"/plan/./v1/models", "", "", "invalid_path"}, {"/plan/../code/v1/models", "", "", "invalid_path"},
		{"/plan/v1/%6dodels", "", "", "invalid_path"}, {"http://evil.invalid/plan/v1/models", "", "", "invalid_path"}, {"//evil.invalid/plan/v1/models", "", "", "invalid_path"},
		{"/plan\\v1/models", "", "", "invalid_path"}, {"/plän/v1/models", "", "", "invalid_path"}, {"/plan/v1/models\n", "", "", "invalid_path"},
	} {
		rc, e := DataResource(tc.uri)
		if tc.code != "" {
			if e == nil || e.Error() != tc.code {
				t.Fatal("path error category", tc.code, e)
			}
		} else if e != nil || rc.EndpointID != tc.id || rc.Resource != tc.resource {
			t.Fatal("wrong resource")
		}
	}
}
