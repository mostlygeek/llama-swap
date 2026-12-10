package server

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

const uiSessionCookie = "llama-swap-ui-session"
const uiSessionPath = "/api/ui/session"
const uiRequestHeader = "X-Llama-Swap-UI"

// Share the encryption key across config reloads. Each request still checks
// the key inside the cookie against the current auth hooks.
var uiSessionCipher = sync.OnceValue(func() cipher.AEAD {
	key := make([]byte, 32)
	rand.Read(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		panic(err)
	}
	return aead
})

func sameOriginUIRequest(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return true
	case "":
		source := r.Header.Get("Origin")
		if source == "" {
			source = r.Referer()
		}
		u, err := url.Parse(source)
		return err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host)
	default:
		return false
	}
}

func newUISessionHandler(authMW chain.Middleware) http.Handler {
	limits := newUISignInLimits()
	signIn := limitUISignIn(func(peer string) bool {
		return limits.allow(peer, time.Now())
	}, authMW(http.HandlerFunc(issueUISession)))
	check := authMW(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		switch r.Method {
		case http.MethodGet:
			// A probe verifies the browser session. Key submissions use POST.
			probe := r.Clone(r.Context())
			probe.Header.Del("Authorization")
			probe.Header.Del("X-API-Key")
			check.ServeHTTP(w, probe)
		case http.MethodPost:
			signIn.ServeHTTP(w, r)
		default:
			w.Header().Set("Allow", "GET, POST")
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
}

func limitUISignIn(allow func(peer string) bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, source := swaputil.ExtractAPIKeyWithSource(r)
		if !sameOriginUIRequest(r) || source != swaputil.KeySourceBearer {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if !allow(r.RemoteAddr) {
			w.Header().Set("Retry-After", "1")
			swaputil.SendResponse(w, r, http.StatusTooManyRequests, "too many sign-in attempts")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func issueUISession(w http.ResponseWriter, r *http.Request) {
	key := swaputil.ExtractAPIKey(r)
	value := base64.RawURLEncoding.EncodeToString(uiSessionCipher().Seal(nil, nil, []byte(key), nil))
	if len(value) > 3800 {
		swaputil.SendResponse(w, r, http.StatusBadRequest, "API key is too long for a browser session")
		return
	}

	cookiePath := "/"
	ref, _ := url.Parse(r.Referer())
	if ref != nil {
		if prefix, ok := strings.CutSuffix(ref.EscapedPath(), "/ui/"); ok {
			cookiePath = prefix + "/"
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     uiSessionCookie,
		Value:    value,
		Path:     cookiePath,
		HttpOnly: true,
		Secure:   r.TLS != nil || (ref != nil && ref.Scheme == "https") || strings.HasPrefix(r.Header.Get("Origin"), "https://"),
		SameSite: http.SameSiteStrictMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

// Return separate requests for auth hooks and downstream handlers so neither
// the session cookie nor its decoded API key can reach an upstream or capture.
func uiSessionAuthRequests(r *http.Request) (request, credentials *http.Request) {
	session, err := r.Cookie(uiSessionCookie)
	if err != nil {
		return r, r
	}
	clean := r.Clone(r.Context())
	clean.Header.Del("Cookie")
	for _, cookie := range r.Cookies() {
		if cookie.Name != uiSessionCookie {
			clean.AddCookie(cookie)
		}
	}

	if r.Header.Get("Authorization") != "" || r.Header.Get("X-API-Key") != "" ||
		!sameOriginUIRequest(r) {
		return clean, clean
	}
	value, err := base64.RawURLEncoding.DecodeString(session.Value)
	if err != nil {
		return clean, clean
	}
	key, err := uiSessionCipher().Open(nil, nil, value, nil)
	if err != nil {
		return clean, clean
	}
	check := clean.Clone(clean.Context())
	check.Header.Set("Authorization", "Bearer "+string(key))
	return clean, check
}
