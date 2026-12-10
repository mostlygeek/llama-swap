package server

import (
	"net/http"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// routeTable registers routes on a mux so that each one either needs exactly
// one access grant or is explicitly public. routes() registers everything
// through it, and TestServer_RouteAccess checks the result, so a new route
// can't be added without deciding who may reach it.
type routeTable struct {
	mux    *http.ServeMux
	auth   chain.Middleware
	logger *logmon.Monitor
	access map[string]string
}

func newRouteTable(mux *http.ServeMux, authMW chain.Middleware, logger *logmon.Monitor) *routeTable {
	return &routeTable{mux: mux, auth: authMW, logger: logger, access: map[string]string{}}
}

// handle registers h behind the auth chain. A request the chain allows still
// gets a 403 unless it was granted need.
func (t *routeTable) handle(pattern string, need grant.Grant, h http.Handler) {
	t.handleGuarded(pattern, need, func(guard chain.Middleware) http.Handler { return guard(h) })
}

// handleGuarded is handle for a route that does work before auth, such as
// rate limiting. build must put guard in front of everything that needs need.
func (t *routeTable) handleGuarded(pattern string, need grant.Grant, build func(guard chain.Middleware) http.Handler) {
	t.access[pattern] = need.Name()
	t.mux.Handle(pattern, build(func(next http.Handler) http.Handler {
		return t.auth(requireGrant(need, t.logger, next))
	}))
}

func (t *routeTable) handleFunc(pattern string, need grant.Grant, h http.HandlerFunc) {
	t.handle(pattern, need, h)
}

// publicFunc registers h without auth.
func (t *routeTable) publicFunc(pattern string, h http.HandlerFunc) {
	t.access[pattern] = ""
	t.mux.Handle(pattern, h)
}

func requireGrant(need grant.Grant, logger *logmon.Monitor, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !auth.Has(r, need) {
			logger.Infof("forbidden: %s %s: %s not granted", r.Method, r.URL.Path, need.Name())
			swaputil.SendResponse(w, r, http.StatusForbidden, "forbidden: "+need.Name()+" not granted")
			return
		}
		next.ServeHTTP(w, r)
	})
}
