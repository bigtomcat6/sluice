//go:build !race

package integration

// waitBudgetScale is the ordinary integration build: every fixed wait keeps
// its reviewed wall-clock budget.
const waitBudgetScale = 1
