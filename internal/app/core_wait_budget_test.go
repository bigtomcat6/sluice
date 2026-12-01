package app

import "time"

// coreWaitBudgetRaceScale matches tests/integration's waitBudgetScale: the race
// build widens a real-Core wait five times, the ordinary build keeps it as is.
const coreWaitBudgetRaceScale = 5

// coreWaitBudget scales how long a test waits for a freshly started Core to
// open and migrate its state, start its workers and answer the first request.
// Under the race detector that startup runs several times slower, and the
// nightly race entry runs several instrumented internal packages at once, so a
// fresh-state startup can pass the ordinary bound with nothing wrong. Apply it
// only to how long a test is willing to wait for Core, never to a product
// timeout, a latency assertion or a polling cadence.
func coreWaitBudget(d time.Duration) time.Duration {
	if raceEnabled {
		return d * coreWaitBudgetRaceScale
	}
	return d
}
