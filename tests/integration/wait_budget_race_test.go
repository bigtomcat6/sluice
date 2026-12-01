//go:build race

package integration

// waitBudgetScale widens every fixed integration wait budget uniformly. Race
// instrumentation slows real Core startup, shutdown, persistence and body
// processing without changing what the tests assert.
const waitBudgetScale = 5
