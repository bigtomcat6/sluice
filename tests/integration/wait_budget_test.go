package integration

import (
	"fmt"
	"time"
)

// waitBudget scales a fixed test wait, deadline, join guard or client timeout
// for the race detector's instrumentation overhead. The race build uses 5x;
// the ordinary build keeps the reviewed 1x budget. It must never be applied to
// a tested product timing, a latency assertion, a polling cadence or a fixture
// scenario delay: only to how long a test is willing to wait for real Core
// work to finish.
func waitBudget(d time.Duration) time.Duration { return d * waitBudgetScale }

// waitBusyTimeoutPragma is the fixture-side SQLite busy timeout for test
// connections that may contend with Core's own metadata writes. It derives
// from waitBudget so the reviewed 5s wait widens with the race budget like
// every other real-Core wait.
func waitBusyTimeoutPragma() string {
	return fmt.Sprintf("PRAGMA busy_timeout=%d", waitBudget(5*time.Second).Milliseconds())
}
