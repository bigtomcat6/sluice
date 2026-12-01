//go:build routertest

package app

// testBuild is true for the routertest build. It is surfaced in `sluice version`
// as test_build=true so synthetic test evidence is never mistaken for a
// production identity.
const testBuild = true
