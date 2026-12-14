package outbound_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const (
	kindOutbound = "outbound"
	kindWrapper  = "wrapper"
	kindBase     = "base"
	kindLocal    = "local"
)

type inventoryEntry struct {
	kind   string
	reason string
	sites  []inventorySite
}

// inventorySite identifies one reviewed HTTP client construction by its
// owning top-level function and the 0-based source-order ordinal inside that
// function. A new construction in a known file either adds an unregistered
// site ID or shifts an ordinal; both fail until it is reviewed here. This
// stops a new vendor client from piggybacking on an older file-wide count.
type inventorySite struct {
	id       string
	captures []string
}

// inventoryEntry records one non-test source file that constructs an HTTP
// client, or a reviewed seam that is not a vendor client.
//
// kind "outbound": external client. The file must wrap its client with
// outbound.Transport and every site must have its own test scene in a
// *_identity_wire_test.go in the owning package. It must drive the owning
// function, capture a real request with outboundtest.CaptureWire, and assert
// the captured vendor identity with outboundtest.AssertVendorWire. A scene
// must not be reused, even by two sites in the same function.
//
// kind "wrapper": the outbound boundary itself, whose default-transport
// fallback is expected. kind "base": builds a base transport that another
// file wraps with outbound.Transport. kind "local": talks to this machine only
// and must not carry router identity to the outside. Every non-outbound entry
// must state why it is not a separate external vendor and lists its sites
// without capture scenes.
var outboundClientInventory = map[string]inventoryEntry{
	"internal/outbound/outbound.go": {kind: kindWrapper, reason: "the identity boundary itself; its nil-base fallback to http.DefaultTransport is intentional", sites: []inventorySite{
		{id: "Transport#0"},
	}},

	"internal/app/dispatch.go": {kind: kindOutbound, sites: []inventorySite{
		{id: "newRoutingDispatcher#0", captures: []string{"TestOutboundIdentityDispatchWire"}},
	}},
	"internal/app/doctor.go": {kind: kindOutbound, sites: []inventorySite{
		{id: "probeRoute#0", captures: []string{"TestDoctorProbeVendorWireIdentityDefaultTransport"}},
		{id: "probeRoute#1", captures: []string{"TestDoctorProbeVendorWireIdentity"}},
	}},
	"internal/modelcatalog/service.go": {kind: kindOutbound, sites: []inventorySite{
		{id: "NewService#0", captures: []string{"TestCatalogVendorWireIdentityDefaultTransport"}},
		{id: "newCatalogClient#0", captures: []string{"TestCatalogVendorWireIdentity"}},
	}},
	"internal/imagecapability/refresher.go": {kind: kindOutbound, sites: []inventorySite{
		{id: "NewRefresher#0", captures: []string{"TestRefresherVendorWireIdentityDefaultTransport"}},
		{id: "NewRefresher#1", captures: []string{"TestRefresherVendorWireIdentity"}},
	}},
	"internal/quota/service.go": {kind: kindOutbound, sites: []inventorySite{
		{id: "quotaClient#0", captures: []string{"TestQuotaVendorWireIdentity"}},
		{id: "directBase#0", captures: []string{"TestQuotaVendorWireIdentityDirectTransport"}},
	}},
	"internal/opendesign/client.go": {kind: kindOutbound, sites: []inventorySite{
		{id: "controlTransport#0", captures: []string{"TestControlPlaneVendorWireIdentityClonedDefault"}},
		{id: "controlTransport#1", captures: []string{"TestControlPlaneVendorWireIdentityNonHTTPDefault"}},
		{id: "httpClient#0", captures: []string{"TestControlPlaneVendorWireIdentity"}},
	}},
	"internal/privacy/pii/fetch.go": {kind: kindOutbound, sites: []inventorySite{
		{id: "downloadClient#0", captures: []string{"TestArtifactFetchVendorWireIdentity"}},
	}},

	"internal/app/run.go": {kind: kindBase, reason: "Core composition base transports plus one loopback control read; vendor clients wrap their own transport with outbound.Transport", sites: []inventorySite{
		{id: "productionCLIDeps#0"},
		{id: "runWithDeps#0"},
		{id: "requestControl#0"},
	}},
	"internal/app/serve.go": {kind: kindBase, reason: "base transports handed to refresher and catalog clients; each owning client applies outbound.Transport", sites: []inventorySite{
		{id: "run#0"},
		{id: "run#1"},
	}},
	"internal/app/control_client.go": {kind: kindLocal, reason: "loopback control API client; never a vendor request", sites: []inventorySite{
		{id: "postSelection#0"},
	}},
	"internal/app/stop.go": {kind: kindLocal, reason: "loopback shutdown request to this Core", sites: []inventorySite{
		{id: "postCoreShutdown#0"},
	}},
	"internal/supervisor/core_client.go": {kind: kindLocal, reason: "local supervisor-to-Core control channel", sites: []inventorySite{
		{id: "NewCoreClient#0"},
		{id: "NewCoreClient#1"},
	}},
	"internal/supervisor/engine.go": {kind: kindLocal, reason: "local supervisor engine control and health channel", sites: []inventorySite{
		{id: "probeLocalDataHealth#0"},
		{id: "probeLocalDataHealth#1"},
	}},
	"internal/app/rename_migration_stop.go": {kind: kindLocal, reason: "loopback migration stop requests to this Core", sites: []inventorySite{
		{id: "fetchLegacyLifecycle#0"},
		{id: "postLegacyStopIfIdle#0"},
	}},
}

// TestOutboundClientInventory guards the reviewed list of every client
// construction in non-test source under internal and cmd. A new file, a new
// construction site in a known file, or a dropped site fails here, forcing
// each new external client to be reviewed, wrapped with outbound.Transport,
// and covered by a concrete vendor-wire capture scene.
func TestOutboundClientInventory(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, problem := range auditOutboundClientInventory(root, outboundClientInventory) {
		t.Error(problem)
	}
}

// auditOutboundClientInventory cross-checks reviewed sites against the source
// tree and their package capture scenes. The static check prevents scene reuse
// and checks reachable calls, not runtime provenance. The tests themselves
// select the reviewed construction paths and verify the requests they send.
func auditOutboundClientInventory(root string, inventory map[string]inventoryEntry) []string {
	var problems []string
	actual := map[string][]string{}
	for _, dir := range []string{"internal", "cmd"} {
		walkErr := filepath.WalkDir(filepath.Join(root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, raw, 0)
			if err != nil {
				return err
			}
			sites := clientConstructionSites(file)
			if len(sites) > 0 {
				relative, err := filepath.Rel(root, path)
				if err != nil {
					return err
				}
				actual[filepath.ToSlash(relative)] = sites
			}
			return nil
		})
		if walkErr != nil {
			problems = append(problems, fmt.Sprintf("scan %s: %v", dir, walkErr))
		}
	}
	for file, sites := range actual {
		entry, registered := inventory[file]
		if !registered {
			problems = append(problems, fmt.Sprintf("%s constructs an HTTP client %d times at %s but is not registered; 新增对外客户端须套 outbound.Transport、补 vendor-wire capture 测试后再登记", file, len(sites), strings.Join(sites, ", ")))
			continue
		}
		listed := map[string]bool{}
		for _, site := range entry.sites {
			listed[site.id] = true
		}
		for _, site := range sites {
			if !listed[site] {
				problems = append(problems, fmt.Sprintf("%s has unregistered HTTP construction site %s; add it to the inventory with a real capture scene (registered: %s)", file, site, siteIDs(entry.sites)))
			}
		}
		current := map[string]bool{}
		for _, site := range sites {
			current[site] = true
		}
		for _, site := range entry.sites {
			if !current[site.id] {
				problems = append(problems, fmt.Sprintf("%s lists construction site %s that no longer exists; update the inventory", file, site.id))
			}
		}
	}
	indexes := map[string]*testPackageIndex{}
	sceneSites := map[[2]string]string{} // (test file, test function) -> production site
	for file, entry := range inventory {
		if _, found := actual[file]; !found {
			problems = append(problems, fmt.Sprintf("%s is registered with %d client construction sites but has none left; update the inventory", file, len(entry.sites)))
			continue
		}
		switch entry.kind {
		case kindWrapper, kindBase, kindLocal:
			if strings.TrimSpace(entry.reason) == "" {
				problems = append(problems, fmt.Sprintf("%s is classified %q without a reason; state why it is not a separate external vendor", file, entry.kind))
			}
			for _, site := range entry.sites {
				if len(site.captures) > 0 {
					problems = append(problems, fmt.Sprintf("%s site %s is classified %q but lists vendor-wire capture scenes", file, site.id, entry.kind))
				}
			}
			continue
		case kindOutbound:
		default:
			problems = append(problems, fmt.Sprintf("%s has unknown inventory kind %q", file, entry.kind))
			continue
		}
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", file, err))
			continue
		}
		if !strings.Contains(string(raw), "outbound.Transport(") {
			problems = append(problems, fmt.Sprintf("%s is registered as external but never wraps with outbound.Transport; 新增对外客户端须套 outbound.Transport、补 vendor-wire capture 测试后再登记", file))
		}
		if len(entry.sites) == 0 {
			problems = append(problems, fmt.Sprintf("%s has no reviewed construction sites; add an outboundtest.AssertVendorWire scene in a *_identity_wire_test.go in %s", file, filepath.Dir(file)))
			continue
		}
		dir := filepath.Join(root, filepath.Dir(filepath.FromSlash(file)))
		index := indexes[dir]
		if index == nil {
			var loadErr error
			index, loadErr = loadTestPackageIndex(dir)
			if loadErr != nil {
				problems = append(problems, fmt.Sprintf("%s: load capture scenes: %v", file, loadErr))
				continue
			}
			indexes[dir] = index
		}
		for _, site := range entry.sites {
			if len(site.captures) == 0 {
				problems = append(problems, fmt.Sprintf("%s site %s has no vendor-wire capture scene; add an outboundtest.AssertVendorWire scene in a *_identity_wire_test.go in %s", file, site.id, filepath.Dir(file)))
				continue
			}
			owner := strings.SplitN(site.id, "#", 2)[0]
			for _, scene := range site.captures {
				fn := index.functions[scene]
				if fn == nil {
					problems = append(problems, fmt.Sprintf("%s site %s has no concrete capture scene %s in %s; add an outboundtest.AssertVendorWire scene in a *_identity_wire_test.go", file, site.id, scene, filepath.Dir(file)))
					continue
				}
				if !fn.test || !strings.HasSuffix(filepath.Base(fn.file), "_identity_wire_test.go") {
					problems = append(problems, fmt.Sprintf("%s site %s capture scene %s must be a test function in a *_identity_wire_test.go", file, site.id, scene))
					continue
				}
				if !index.reaches(scene, owner) {
					problems = append(problems, fmt.Sprintf("%s site %s capture scene %s never calls the owning constructor %s; a copied scene from another production path is not coverage", file, site.id, scene, owner))
					continue
				}
				if !index.reaches(scene, "outboundtest.AssertVendorWire") {
					problems = append(problems, fmt.Sprintf("%s site %s capture scene %s never calls an outboundtest identity assertion; assert the captured vendor wire, not only the request", file, site.id, scene))
					continue
				}
				if !index.reaches(scene, "outboundtest.CaptureWire") {
					problems = append(problems, fmt.Sprintf("%s site %s capture scene %s asserts identity but never captures a wire request with outboundtest.CaptureWire; a fabricated WireRequest is not evidence", file, site.id, scene))
					continue
				}
				key := [2]string{fn.file, scene}
				location := file + ":" + site.id
				if previous, ok := sceneSites[key]; ok && previous != location {
					problems = append(problems, fmt.Sprintf("%s and %s both claim %s; each site needs its own capture scene", previous, location, scene))
					continue
				}
				sceneSites[key] = location
			}
		}
	}
	sort.Strings(problems)
	return problems
}

// clientConstructionSites returns one stable site ID per HTTP client
// construction in a production file. The ID is "<owning function>#<ordinal>",
// where the ordinal counts matches inside that function in source order.
func clientConstructionSites(file *ast.File) []string {
	var sites []string
	add := func(owner string, node ast.Node) {
		ordinal := 0
		ast.Inspect(node, func(child ast.Node) bool {
			if isClientConstruction(child) {
				sites = append(sites, fmt.Sprintf("%s#%d", owner, ordinal))
				ordinal++
			}
			return true
		})
	}
	for _, declaration := range file.Decls {
		switch decl := declaration.(type) {
		case *ast.FuncDecl:
			if decl.Body != nil {
				add(decl.Name.Name, decl.Body)
			}
		case *ast.GenDecl:
			add("<package>", decl)
		}
	}
	return sites
}

func isClientConstruction(node ast.Node) bool {
	if node == nil {
		return false
	}
	switch value := node.(type) {
	case *ast.CompositeLit:
		if name, ok := httpSelectorName(value.Type); ok {
			return name == "Client" || name == "Transport"
		}
	case *ast.SelectorExpr:
		if name, ok := httpSelectorName(value); ok {
			return name == "DefaultTransport" || name == "DefaultClient"
		}
	case *ast.CallExpr:
		if name, ok := httpSelectorName(value.Fun); ok {
			switch name {
			case "Get", "Post", "Head", "PostForm":
				return true
			}
		}
	}
	return false
}

func httpSelectorName(expr ast.Expr) (string, bool) {
	selector, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	pkg, ok := selector.X.(*ast.Ident)
	if !ok || pkg.Name != "http" {
		return "", false
	}
	return selector.Sel.Name, true
}

func siteIDs(sites []inventorySite) string {
	ids := make([]string, 0, len(sites))
	for _, site := range sites {
		ids = append(ids, site.id)
	}
	sort.Strings(ids)
	return strings.Join(ids, ", ")
}

type testPackageIndex struct {
	functions map[string]*testFunction
}

type testFunction struct {
	file  string
	test  bool
	calls map[string]bool
}

func loadTestPackageIndex(dir string) (*testPackageIndex, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	index := &testPackageIndex{functions: map[string]*testFunction{}}
	fset := token.NewFileSet()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return nil, err
		}
		for _, declaration := range file.Decls {
			decl, ok := declaration.(*ast.FuncDecl)
			if !ok || decl.Body == nil {
				continue
			}
			calls := map[string]bool{}
			ast.Inspect(decl.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				recordCall(call, calls)
				return true
			})
			name := decl.Name.Name
			fn := index.functions[name]
			if fn == nil {
				fn = &testFunction{calls: map[string]bool{}}
				index.functions[name] = fn
			}
			isTest := decl.Recv == nil && strings.HasPrefix(name, "Test") && hasTestingT(decl.Type)
			if fn.file == "" || (isTest && !fn.test) {
				fn.file = path
				fn.test = isTest
			}
			for call := range calls {
				fn.calls[call] = true
			}
		}
	}
	return index, nil
}

func recordCall(call *ast.CallExpr, calls map[string]bool) {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		calls[fun.Name] = true
	case *ast.SelectorExpr:
		if qualifier, ok := fun.X.(*ast.Ident); ok {
			calls[qualifier.Name+"."+fun.Sel.Name] = true
		}
		// A method call such as c.httpClient() resolves by method name.
		calls[fun.Sel.Name] = true
	}
}

func hasTestingT(signature *ast.FuncType) bool {
	if signature.Params == nil {
		return false
	}
	for _, field := range signature.Params.List {
		star, ok := field.Type.(*ast.StarExpr)
		if !ok {
			continue
		}
		selector, ok := star.X.(*ast.SelectorExpr)
		if !ok {
			continue
		}
		if pkg, ok := selector.X.(*ast.Ident); ok && pkg.Name == "testing" && selector.Sel.Name == "T" {
			return true
		}
	}
	return false
}

// reaches follows calls by name through package functions and test helpers,
// but not through a different top-level test scene.
func (index *testPackageIndex) reaches(scene, target string) bool {
	type pending struct {
		name  string
		depth int
	}
	queue := []pending{{name: scene}}
	visited := map[string]bool{}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		if visited[next.name] || next.depth > 64 {
			continue
		}
		visited[next.name] = true
		fn := index.functions[next.name]
		if fn == nil {
			continue
		}
		for call := range fn.calls {
			if call == target {
				return true
			}
			if local := index.functions[call]; local != nil && !local.test {
				queue = append(queue, pending{name: call, depth: next.depth + 1})
			}
		}
	}
	return false
}

// TestOutboundClientInventoryRejectsUncapturedNewClient proves the source
// inventory closes the intended holes: a newly added site must be registered
// with its own real capture scene, a scene must drive the owning constructor,
// and an identity assertion on a fabricated WireRequest is not coverage. It
// also pins the explicit classification requirement for local and base seams.
func TestOutboundClientInventoryRejectsUncapturedNewClient(t *testing.T) {
	const rel = "internal/syntheticvendor/client.go"
	const production = `package syntheticvendor

import (
	"net/http"

	"sluice/internal/outbound"
)

func newWiredClient(base http.RoundTripper) *http.Client {
	return &http.Client{Transport: outbound.Transport(base)}
}
`
	const testWithAssertion = `package syntheticvendor

import (
	"net/http"
	"testing"

	"sluice/internal/outbound/outboundtest"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSyntheticVendorVendorWire(t *testing.T) {
	var wire outboundtest.WireRequest
	client := newWiredClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		wire = outboundtest.CaptureWire(t, r)
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	}))
	resp, err := client.Get("https://relay-a.example.invalid/models")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	outboundtest.AssertVendorWire(t, wire)
}
`
	writeSyntheticFile := func(t *testing.T, root, name, content string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	newRoot := func(t *testing.T) string {
		t.Helper()
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "cmd"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeSyntheticFile(t, root, rel, production)
		return root
	}

	t.Run("unregistered client fails", func(t *testing.T) {
		problems := auditOutboundClientInventory(newRoot(t), nil)
		if !containsProblem(problems, "is not registered") {
			t.Fatalf("audit did not reject an unregistered client: %v", problems)
		}
	})

	t.Run("registered without capture fails", func(t *testing.T) {
		inventory := map[string]inventoryEntry{rel: {kind: kindOutbound, sites: []inventorySite{{id: "newWiredClient#0"}}}}
		problems := auditOutboundClientInventory(newRoot(t), inventory)
		if !containsProblem(problems, "has no vendor-wire capture scene") {
			t.Fatalf("audit did not reject a client without a capture scene: %v", problems)
		}
	})

	t.Run("capture without identity assertion fails", func(t *testing.T) {
		root := newRoot(t)
		writeSyntheticFile(t, root, "internal/syntheticvendor/placeholder_identity_wire_test.go", `package syntheticvendor

import (
	"net/http"
	"testing"

	"sluice/internal/outbound/outboundtest"
)

func TestSyntheticVendorPlaceholder(t *testing.T) {
	_ = newWiredClient(nil)
	_ = outboundtest.CaptureWire(t, &http.Request{})
}
`)
		inventory := map[string]inventoryEntry{rel: {kind: kindOutbound, sites: []inventorySite{{id: "newWiredClient#0", captures: []string{"TestSyntheticVendorPlaceholder"}}}}}
		problems := auditOutboundClientInventory(root, inventory)
		if !containsProblem(problems, "never calls an outboundtest identity assertion") {
			t.Fatalf("audit did not reject a capture without an identity assertion: %v", problems)
		}
	})

	t.Run("fabricated assertion cannot borrow a sibling capture", func(t *testing.T) {
		root := newRoot(t)
		writeSyntheticFile(t, root, "internal/syntheticvendor/client_identity_wire_test.go", testWithAssertion+`
func TestSyntheticVendorFabricated(t *testing.T) {
	_ = newWiredClient(nil)
	outboundtest.AssertVendorWire(t, outboundtest.WireRequest{})
}
`)
		inventory := map[string]inventoryEntry{rel: {kind: kindOutbound, sites: []inventorySite{{id: "newWiredClient#0", captures: []string{"TestSyntheticVendorFabricated"}}}}}
		problems := auditOutboundClientInventory(root, inventory)
		if !containsProblem(problems, "never captures a wire request") {
			t.Fatalf("audit accepted a fabricated WireRequest as capture evidence: %v", problems)
		}
	})

	t.Run("capture with identity assertion passes", func(t *testing.T) {
		root := newRoot(t)
		writeSyntheticFile(t, root, "internal/syntheticvendor/client_identity_wire_test.go", testWithAssertion)
		inventory := map[string]inventoryEntry{rel: {kind: kindOutbound, sites: []inventorySite{{id: "newWiredClient#0", captures: []string{"TestSyntheticVendorVendorWire"}}}}}
		if problems := auditOutboundClientInventory(root, inventory); len(problems) != 0 {
			t.Fatalf("valid capture inventory failed: %v", problems)
		}
	})

	t.Run("second site in same function needs its own id", func(t *testing.T) {
		root := newRoot(t)
		writeSyntheticFile(t, root, "internal/syntheticvendor/client_identity_wire_test.go", testWithAssertion)
		writeSyntheticFile(t, root, rel, `package syntheticvendor

import (
	"net/http"

	"sluice/internal/outbound"
)

func newWiredClient(base http.RoundTripper) *http.Client {
	_ = &http.Client{}
	return &http.Client{Transport: outbound.Transport(base)}
}
`)
		inventory := map[string]inventoryEntry{rel: {kind: kindOutbound, sites: []inventorySite{{id: "newWiredClient#0", captures: []string{"TestSyntheticVendorVendorWire"}}}}}
		problems := auditOutboundClientInventory(root, inventory)
		if !containsProblem(problems, "unregistered HTTP construction site newWiredClient#1") {
			t.Fatalf("audit did not require a distinct site ID for a second construction in one function: %v", problems)
		}
	})

	t.Run("second site in same function cannot reuse existing scene", func(t *testing.T) {
		root := newRoot(t)
		writeSyntheticFile(t, root, "internal/syntheticvendor/client_identity_wire_test.go", testWithAssertion)
		writeSyntheticFile(t, root, rel, strings.Replace(production,
			"\treturn &http.Client{Transport: outbound.Transport(base)}",
			"\tif base != nil {\n\t\treturn &http.Client{Transport: outbound.Transport(base)}\n\t}\n\treturn &http.Client{Transport: outbound.Transport(nil)}", 1))
		inventory := map[string]inventoryEntry{rel: {kind: kindOutbound, sites: []inventorySite{
			{id: "newWiredClient#0", captures: []string{"TestSyntheticVendorVendorWire"}},
			{id: "newWiredClient#1", captures: []string{"TestSyntheticVendorVendorWire"}},
		}}}
		problems := auditOutboundClientInventory(root, inventory)
		if !containsProblem(problems, "needs its own capture scene") {
			t.Fatalf("audit let two sites in the same function share one scene: %v", problems)
		}
	})

	t.Run("new site in known file cannot reuse existing scene", func(t *testing.T) {
		root := newRoot(t)
		writeSyntheticFile(t, root, "internal/syntheticvendor/client_identity_wire_test.go", testWithAssertion)
		inventory := map[string]inventoryEntry{rel: {kind: kindOutbound, sites: []inventorySite{{id: "newWiredClient#0", captures: []string{"TestSyntheticVendorVendorWire"}}}}}
		if problems := auditOutboundClientInventory(root, inventory); len(problems) != 0 {
			t.Fatalf("baseline inventory failed: %v", problems)
		}

		const withSecondSite = production + `
func newOtherClient(base http.RoundTripper) *http.Client {
	return &http.Client{Transport: outbound.Transport(base)}
}
`
		writeSyntheticFile(t, root, rel, withSecondSite)
		inventory[rel] = inventoryEntry{kind: kindOutbound, sites: []inventorySite{
			{id: "newWiredClient#0", captures: []string{"TestSyntheticVendorVendorWire"}},
			{id: "newOtherClient#0", captures: []string{"TestSyntheticVendorVendorWire"}},
		}}
		problems := auditOutboundClientInventory(root, inventory)
		if !containsProblem(problems, "never calls the owning constructor newOtherClient") {
			t.Fatalf("audit let a new site reuse an unrelated capture scene: %v", problems)
		}
	})

	t.Run("local and base seams need a reason", func(t *testing.T) {
		root := newRoot(t)
		inventory := map[string]inventoryEntry{rel: {kind: kindLocal, sites: []inventorySite{{id: "newWiredClient#0"}}}}
		problems := auditOutboundClientInventory(root, inventory)
		if !containsProblem(problems, "without a reason") {
			t.Fatalf("audit did not require a classification reason: %v", problems)
		}
	})
}

func containsProblem(problems []string, fragment string) bool {
	for _, problem := range problems {
		if strings.Contains(problem, fragment) {
			return true
		}
	}
	return false
}
