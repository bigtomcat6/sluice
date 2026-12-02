package app

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/modelcatalog"
)

type catalogMetadataTransport struct {
	mu    sync.Mutex
	calls int
}

func (t *catalogMetadataTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.String() != modelcatalog.MetadataURL {
		return nil, fmt.Errorf("unexpected catalog request %s", r.URL)
	}
	t.mu.Lock()
	t.calls++
	t.mu.Unlock()
	body := `{"p":{"name":"P","api":"https://p.invalid/v1","models":{"m":{"id":"m","limit":{"context":8192,"output":1024}}}}}`
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func (t *catalogMetadataTransport) callCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.calls
}

// TestCatalogStartupCheckRunsOnceWhenAlreadyActive covers the ordinary path:
// the lifecyle is active before the startup hook, so the one-time check starts
// immediately and never repeats.
// allowCatalogStartupForTest clears the package-wide offline gate for one
// non-parallel lifecycle fixture and restores it on cleanup.
func allowCatalogStartupForTest(t *testing.T) {
	t.Helper()
	previous := disableStartupCatalogRefreshForTest
	disableStartupCatalogRefreshForTest = false
	t.Cleanup(func() { disableStartupCatalogRefreshForTest = previous })
}

func TestCatalogStartupCheckRunsOnceWhenAlreadyActive(t *testing.T) {
	allowCatalogStartupForTest(t)
	tr := &catalogMetadataTransport{}
	f := startLifecycleCore(t, lifecycleCoreOptions{catalogAutoRefresh: true, catalogTransport: tr})
	deadline := time.Now().Add(5 * time.Second)
	for tr.callCount() == 0 {
		if time.Now().After(deadline) {
			entries, _ := os.ReadDir(filepath.Join(f.state, "catalog"))
			t.Fatalf("startup catalog check did not run on the active path: flag=%v env=%q entries=%v", disableStartupCatalogRefreshForTest, os.Getenv("ROUTER_TEST_INSTANCE"), entries)
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	if calls := tr.callCount(); calls != 1 {
		t.Fatalf("startup catalog check ran %d times", calls)
	}
}

// TestCatalogStartupCheckWaitsForActivation covers --await-activation: the
// startup hook must not run against the not-yet-active lifecycle, then run
// exactly once from the activation callback.
func TestCatalogStartupCheckWaitsForActivation(t *testing.T) {
	allowCatalogStartupForTest(t)
	await := lifecycle.OperationID(operationID('c'))
	tr := &catalogMetadataTransport{}
	f := startLifecycleCore(t, lifecycleCoreOptions{await: await, catalogAutoRefresh: true, catalogTransport: tr})
	time.Sleep(250 * time.Millisecond)
	if calls := tr.callCount(); calls != 0 {
		t.Fatalf("startup catalog check ran before activation: %d", calls)
	}
	if status, raw := f.request(http.MethodPost, f.controlAddr, "/api/v3/core/activate", fmt.Sprintf(`{"operation_id":%q}`, await), f.control, f.identityHeader()); status != 202 {
		t.Fatalf("activation: %d %s", status, raw)
	}
	deadline := time.Now().Add(5 * time.Second)
	for tr.callCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("startup catalog check did not run after activation")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	if calls := tr.callCount(); calls != 1 {
		t.Fatalf("startup catalog check ran %d times after activation", calls)
	}
}
