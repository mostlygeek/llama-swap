package server

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/mostlygeek/llama-swap/internal/tailcat"
)

// CreateAuthMiddleware returns middleware that runs the auth hooks in order.
// The first hook to allow the request lets it through, carrying that hook's
// Identity, grants included. A request no hook allows gets a 401, and a hook error a 500.
//
// Each hook gets its own Identity, so what a hook that didn't allow the
// request recorded, grants included, never reaches the handlers.
//
// After a hook allows a request with a Basic credential, the cross-site
// check below still applies: the browser may have attached that credential
// to a request another site started.
//
// Then every grant hook runs and adds the grants of what matched, before the
// Identity is sealed. Grant hooks never let in a request the chain refused.
//
// sessions reads the UI's session cookie; nil means ui.session's defaults.
func CreateAuthMiddleware(hooks []auth.Hook, grantHooks []auth.GrantHook, sessions *uiSessions, logger *logmon.Monitor) chain.Middleware {
	if sessions == nil {
		sessions = newUISessions(config.UISessionConfig{})
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r, credentials := sessions.authRequests(r)
			tailcatNode, _ := tailcat.NodeKeyFromContext(r.Context())
			for _, h := range hooks {
				id := &auth.Identity{}
				id.SetTailcatNode(tailcatNode)
				d, err := h.Auth(credentials, id)
				if err != nil {
					logger.Errorf("auth.%s failed on %s %s: %v", h.Name(), r.Method, r.URL.Path, err)
					swaputil.SendResponse(w, r, http.StatusInternalServerError, "internal error: auth check failed")
					return
				}
				if d != auth.Allow {
					logger.Debugf("auth.%s: %s %s %s", h.Name(), d, r.Method, r.URL.Path)
					continue
				}
				logger.Debugf("auth.%s: allow %s %s (credential: %s, subject: %q, tailcat: %q, grants: %s)", h.Name(), r.Method, r.URL.Path, id.Credential(), id.Subject(), id.TailcatNode(), id.Grants())
				if id.Credential() == auth.CredentialBasic && isCrossSiteBasicAuth(r) {
					swaputil.SendResponse(w, r, http.StatusForbidden, "forbidden: cross-site request with browser credentials")
					return
				}
				for _, p := range grantHooks {
					bag, err := p.Grants(r, id)
					if err != nil {
						logger.Errorf("%s failed on %s %s: %v", p.Name(), r.Method, r.URL.Path, err)
						swaputil.SendResponse(w, r, http.StatusInternalServerError, "internal error: grant check failed")
						return
					}
					if bag != nil {
						logger.Debugf("%s: match %s %s (adds: %s)", p.Name(), r.Method, r.URL.Path, bag)
						id.Grants().Merge(bag)
					}
				}
				r = r.WithContext(auth.NewContext(r.Context(), id))
				auth.StripUngrantedHeaderFlags(r)
				next.ServeHTTP(w, r)
				return
			}

			logger.Infof("unauthorized: %s %s from %s", r.Method, r.URL.Path, r.RemoteAddr)
			challenge := `Basic realm="llama-swap"`
			if r.Header.Get(uiRequestHeader) == "1" || r.URL.Path == uiSessionPath ||
				r.Header.Get("Sec-Fetch-Mode") != "" ||
				(r.Header.Get("Origin") != "" && swaputil.IsWebSocketUpgrade(r)) {
				challenge = `Bearer realm="llama-swap"`
			}
			w.Header().Set("WWW-Authenticate", challenge)
			swaputil.SendResponse(w, r, http.StatusUnauthorized, "unauthorized: invalid or missing API key")
		})
	}
}

// isCrossSiteBasicAuth reports a request that carries Basic credentials and
// that another site started (GHSA-g4gp-qf3f-4x4w). After a user logs in through
// the browser's Basic-auth prompt, the browser attaches those credentials to
// every request to this host, including image loads and form posts started by
// any other web page. CORS keeps that page from reading responses, but the
// request still runs (unload, pause, a generation).
//
// Bearer and x-api-key credentials cannot be attached by another page without
// a CORS preflight, so they are not affected, nor are non-browser clients,
// which send neither Sec-Fetch-Site nor Origin.
func isCrossSiteBasicAuth(r *http.Request) bool {
	scheme, _, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "basic") {
		return false
	}

	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return false
	case "cross-site", "same-site":
		// A link from another site to the UI is fine; it only renders pages.
		if r.Method == http.MethodGet && r.Header.Get("Sec-Fetch-Mode") == "navigate" &&
			(r.URL.Path == "/ui" || strings.HasPrefix(r.URL.Path, "/ui/")) {
			return false
		}
		return true
	}

	// Browsers without Fetch Metadata: compare Origin with Host on requests
	// that change state.
	origin := r.Header.Get("Origin")
	if origin == "" || r.Method == http.MethodGet || r.Method == http.MethodHead {
		return false
	}
	u, err := url.Parse(origin)
	return err != nil || !strings.EqualFold(u.Host, r.Host)
}

// CreateRequestContextMiddleware returns middleware that extracts model and
// auth info from the request into the context. Requests where no model can be
// identified are rejected with a 404, and bodies over the size cap with a 413.
//
// JSON and multipart bodies without a Content-Length are first read here, so
// this is where their size cap is usually hit.
func CreateRequestContextMiddleware(cfg config.Config) chain.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r = markInflightStart(r)
			data, err := swaputil.FetchContext(r, cfg)
			if err != nil {
				// JSON and multipart bodies without a Content-Length are read
				// here for the model lookup, so this is where their size cap
				// is usually hit: answer 413, not 404.
				if bodyErr := bodyTooLargeFrom(err); bodyErr != nil {
					swaputil.SendResponse(w, r, bodyErr.status, bodyErr.message)
					return
				}
				swaputil.SendError(w, r, swaputil.ErrNoModelInContext)
				return
			}
			_ = data
			next.ServeHTTP(w, r)
		})
	}
}
