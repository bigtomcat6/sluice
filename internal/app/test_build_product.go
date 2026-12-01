//go:build !routertest

package app

// testBuild is false for the production build. It is surfaced in `sluice version`
// so packaging and release checks can refuse a test build (scripts/build and the
// packaging tasks consume test_build=true). This file deliberately compiles only
// without the routertest tag.
const testBuild = false
