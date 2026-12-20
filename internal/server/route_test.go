package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
)

func TestServer_RouteChecksModelGrant(t *testing.T) {
	local := newStubRouter([]string{"local-a", "local-b"}, "local")
	peer := newStubRouter([]string{"peer/x", "peer/y/z"}, "peer")
	s := newTestServerWithConfig(config.Config{}, local, peer)

	withGrants := func(gs ...grant.Grant) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		id := &auth.Identity{}
		for _, g := range gs {
			id.Grants().Set(g)
		}
		return r.WithContext(auth.NewContext(r.Context(), id))
	}

	cases := []struct {
		name  string
		r     *http.Request
		model string
		want  int
		body  string
	}{
		{"full access reaches local", withGrants(grant.FullAccess...), "local-a", http.StatusOK, "local"},
		{"full access reaches peer", withGrants(grant.FullAccess...), "peer/x", http.StatusOK, "peer"},
		{"exact local grant", withGrants(grant.Model("local-a")), "local-a", http.StatusOK, "local"},
		{"other local model", withGrants(grant.Model("local-a")), "local-b", http.StatusForbidden, ""},
		{"peer namespace", withGrants(grant.Model("peer/*")), "peer/x", http.StatusOK, "peer"},
		{"* stops at /", withGrants(grant.Model("peer/*")), "peer/y/z", http.StatusForbidden, ""},
		{"** crosses /", withGrants(grant.Model("peer/**")), "peer/y/z", http.StatusOK, "peer"},
		{"no grants", withGrants(), "local-a", http.StatusForbidden, ""},
		{"no identity", httptest.NewRequest(http.MethodGet, "/", nil), "local-a", http.StatusForbidden, ""},
		{"granted but unknown", withGrants(grant.FullAccess...), "missing", http.StatusNotFound, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			s.route(w, c.r, c.model)
			if w.Code != c.want {
				t.Fatalf("status = %d, want %d: %s", w.Code, c.want, w.Body.String())
			}
			if c.body != "" && w.Body.String() != c.body {
				t.Errorf("body = %q, want %q", w.Body.String(), c.body)
			}
		})
	}
}

// TestServer_RouteChecksPeerFullName checks a peer model's grant against
// its fully qualified name, whichever name the request used.
func TestServer_RouteChecksPeerFullName(t *testing.T) {
	cfg := config.Config{Peers: config.PeerDictionaryConfig{
		"gpu": {Proxy: "http://gpu.example", Models: []string{"qwen"}},
	}}
	peer := newStubRouter([]string{"qwen", "gpu/qwen"}, "peer")
	s := newTestServerWithConfig(cfg, newStubRouter(nil, ""), peer)

	cases := []struct {
		pattern, model string
		want           int
	}{
		{"gpu/*", "qwen", http.StatusOK},
		{"gpu/*", "gpu/qwen", http.StatusOK},
		{"*", "qwen", http.StatusForbidden},
		{"*", "gpu/qwen", http.StatusForbidden},
		{"qwen", "qwen", http.StatusForbidden},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		id := &auth.Identity{}
		id.Grants().Set(grant.Model(c.pattern))
		r = r.WithContext(auth.NewContext(r.Context(), id))
		w := httptest.NewRecorder()
		s.route(w, r, c.model)
		if w.Code != c.want {
			t.Errorf("grant %q, ask %q: status = %d, want %d", c.pattern, c.model, w.Code, c.want)
		}
	}
}

// TestServer_RoutersOnlyCalledFromRoute keeps the grant.Model check in one
// place: a handler that used a router's ServeHTTP, serveLocal or
// serveLocalPassthrough itself would skip it.
func TestServer_RoutersOnlyCalledFromRoute(t *testing.T) {
	allowed := map[string]bool{
		"local.ServeHTTP in serveLocal":             true, // reached only through routeVia
		"local.ServeHTTP in StartPreload":           true, // internal, no auth.Identity
		"peer.ServeHTTP in routeVia":                true,
		"serveLocal in route":                       true,
		"serveLocal in serveLocalPassthrough":       true, // reached only through routeVia
		"serveLocalPassthrough in routePassthrough": true,
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	seen := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				// serveLocal and serveLocalPassthrough are matched as
				// method values too, as route passes them to routeVia.
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				var key string
				switch sel.Sel.Name {
				case "serveLocal", "serveLocalPassthrough":
					key = sel.Sel.Name + " in " + fn.Name.Name
				case "ServeHTTP":
					field, ok := sel.X.(*ast.SelectorExpr)
					if !ok || (field.Sel.Name != "local" && field.Sel.Name != "peer") {
						return true
					}
					key = field.Sel.Name + ".ServeHTTP in " + fn.Name.Name
				default:
					return true
				}
				seen[key] = true
				if !allowed[key] {
					t.Errorf("%s: %s; send model requests through Server.route", fset.Position(sel.Pos()), key)
				}
				return true
			})
		}
	}
	// Each allowed call must still be found, or this test matches nothing.
	for key := range allowed {
		if !seen[key] {
			t.Errorf("expected call %s not found; update this test", key)
		}
	}
}
