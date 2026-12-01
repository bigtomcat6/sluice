//go:build !routertest

package catalog

// load returns the frozen public catalog. The product build deliberately does
// not compile the test override, so ROUTER_TEST_CATALOG has no effect here.
func load() ([]Template, error) {
	return Builtins(), nil
}
