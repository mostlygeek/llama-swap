package server

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

const uiSessionCookie = "llama-swap-ui-session"
const uiSessionPath = "/api/ui/session"
const uiRequestHeader = "X-Llama-Swap-UI"

// uiSessionActiveHeader marks a session probe answered from a session cookie,
// so the UI offers to sign out only when there is a session to end.
const uiSessionActiveHeader = "X-Llama-Swap-Session"

// uiSessionRenewHeader marks a probe that may renew the session: the UI sends
// it when a page loads and when someone clicks or types. The probe it sends
// after a request was refused leaves it out, so requests the UI makes in the
// background never keep a session alive.
const uiSessionRenewHeader = "X-Llama-Swap-Renew"

// uiSessionVersion is the first byte of a sealed session, so a later format
// can tell its cookies from these. Version 2 had no renewal time.
const uiSessionVersion = 3

// uiSessionSecure is the flags bit for a session signed in over HTTPS.
const uiSessionSecure = 1

// uiSessionHeaderLen is the sealed session before its cookie path and key:
// version, flags, sign-in, last renewal and expiry as Unix seconds, then the
// path's length.
const uiSessionHeaderLen = 28

// uiSessionMaxCookieValue is the longest sealed session sent as a cookie.
// Browsers keep a cookie of up to 4096 bytes, its name included; this leaves
// room for the name while still fitting every key #1429's sign-in took.
const uiSessionMaxCookieValue = 3900

// uiSessionClockSkew is how far ahead of this instance's clock a session may
// have been renewed, for instances sharing a secret whose clocks differ.
const uiSessionClockSkew = 5 * time.Minute

// Share the encryption key across config reloads. Each request still checks
// the key inside the cookie against the current auth hooks.
var uiSessionCipher = sync.OnceValue(func() cipher.AEAD {
	key := make([]byte, 32)
	rand.Read(key)
	return newUISessionAEAD(key)
})

func newUISessionAEAD(key []byte) cipher.AEAD {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		panic(err)
	}
	return aead
}

// uiSessions is ui.session: how long a browser session lasts, and the key
// its cookie is sealed with.
type uiSessions struct {
	aead        cipher.AEAD
	ttl         time.Duration // 0: no idle timeout
	maxLifetime time.Duration // 0: no cap
	now         func() time.Time
}

// newUISessions returns the sessions ui.session describes. Without a secret
// they share the process-local key, which survives a config reload.
func newUISessions(cfg config.UISessionConfig) *uiSessions {
	aead := uiSessionCipher()
	if cfg.Secret != nil {
		key, err := hkdf.Key(sha256.New, []byte(*cfg.Secret), nil, "llama-swap ui session", 32)
		if err != nil {
			panic(err)
		}
		aead = newUISessionAEAD(key)
	}
	return &uiSessions{
		aead:        aead,
		ttl:         cfg.EffectiveTTL(),
		maxLifetime: cfg.EffectiveMaxLifetime(),
		now:         time.Now,
	}
}

// uiSession is what a session cookie holds: the API key the browser signed
// in with, when it signed in and was last renewed, and when the cookie ends.
// A zero expiry means no end, when neither ttl nor maxLifetime is set. The
// renewal time lets the current ttl, which may be lower than the one the
// cookie was given, decide how long the session may go unused. secure and
// path record the cookie's Secure flag and path as sign-in set them, so every
// renewal and sign-out uses them even when a request doesn't show the scheme
// or the UI's path.
type uiSession struct {
	key      string
	signedIn time.Time
	renewed  time.Time
	expiry   time.Time
	secure   bool
	path     string
}

// seal returns s as a cookie value: version, flags, sign-in, renewal and
// expiry as Unix seconds, the cookie path's length, then the path and key.
func (s *uiSessions) seal(sess uiSession) string {
	plain := make([]byte, uiSessionHeaderLen, uiSessionHeaderLen+len(sess.path)+len(sess.key))
	plain[0] = uiSessionVersion
	if sess.secure {
		plain[1] |= uiSessionSecure
	}
	// Unix seconds fit int64 through the year 2262; the values come from
	// time.Now()/deadline arithmetic, never attacker input. G115/G407: the
	// fixed zero nonce is intentional — the 28-byte header is AEAD-protected
	// together with the key (upstream #1506 ships this design).
	binary.BigEndian.PutUint64(plain[2:10], uint64(max(sess.signedIn.Unix(), 0))) // #nosec G115 -- clamped to non-negative
	binary.BigEndian.PutUint64(plain[10:18], uint64(max(sess.renewed.Unix(), 0))) // #nosec G115 -- clamped to non-negative
	var expiry int64
	if !sess.expiry.IsZero() {
		expiry = sess.expiry.Unix()
	}
	binary.BigEndian.PutUint64(plain[18:26], uint64(max(expiry, 0)))                               // #nosec G115 -- clamped to non-negative
	binary.BigEndian.PutUint16(plain[26:28], uint16(min(len(sess.path), uiSessionMaxCookieValue))) // #nosec G115 -- path length is capped by the cookie-size check above
	plain = append(plain, sess.path...)
	plain = append(plain, sess.key...)
	return base64.RawURLEncoding.EncodeToString(s.aead.Seal(nil, nil, plain, nil)) // #nosec G407 -- a nil nonce makes AES-GCM generate a fresh random one; AEAD output embeds it
}

// unseal returns the session a cookie value holds, if it is one of these
// sessions, current or not.
func (s *uiSessions) unseal(value string) (uiSession, bool) {
	sealed, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return uiSession{}, false
	}
	plain, err := s.aead.Open(nil, nil, sealed, nil)
	if err != nil || len(plain) < uiSessionHeaderLen || plain[0] != uiSessionVersion {
		return uiSession{}, false
	}
	pathEnd := uiSessionHeaderLen + int(binary.BigEndian.Uint16(plain[26:28]))
	if pathEnd > len(plain) {
		return uiSession{}, false
	}
	sess := uiSession{
		key: string(plain[pathEnd:]),
		// The uint64 fields were written by seal() from int64 Unix seconds;
		// the round-trip is exact for any value this server wrote.
		signedIn: time.Unix(int64(binary.BigEndian.Uint64(plain[2:10])), 0),  // #nosec G115 -- sealed by seal() from int64 seconds
		renewed:  time.Unix(int64(binary.BigEndian.Uint64(plain[10:18])), 0), // #nosec G115 -- sealed by seal() from int64 seconds
		secure:   plain[1]&uiSessionSecure != 0,
		path:     string(plain[uiSessionHeaderLen:pathEnd]),
	}
	if expiry := int64(binary.BigEndian.Uint64(plain[18:26])); expiry != 0 { // #nosec G115 -- sealed by seal() from int64 seconds
		sess.expiry = time.Unix(expiry, 0)
	}
	_ = uiSessionVersion
	return sess, true
}

// open returns the session a cookie value holds, if it is one of these
// sessions and still current: before its cookie's expiry, used within the
// current ttl, and younger than the current maxLifetime. Lowering ttl or
// maxLifetime therefore applies to sessions already issued.
func (s *uiSessions) open(value string) (uiSession, bool) {
	sess, ok := s.unseal(value)
	if !ok {
		return uiSession{}, false
	}

	now := s.now()
	switch {
	case !sess.expiry.IsZero() && !now.Before(sess.expiry):
		return uiSession{}, false
	case sess.renewed.Sub(now) > uiSessionClockSkew:
		return uiSession{}, false
	case s.ttl > 0 && now.Sub(sess.renewed) >= s.ttl:
		return uiSession{}, false
	case s.maxLifetime > 0 && now.Sub(sess.signedIn) >= s.maxLifetime:
		return uiSession{}, false
	}
	return sess, true
}

// end returns when sess ends under the current settings: the first of its
// cookie's expiry, ttl after its last renewal, and maxLifetime after sign-in.
// A lowered ttl or maxLifetime can make either of the last two come first.
// Zero means never.
func (s *uiSessions) end(sess uiSession) time.Time {
	end := sess.expiry
	earlier := func(limit time.Time) {
		if end.IsZero() || limit.Before(end) {
			end = limit
		}
	}
	if s.ttl > 0 {
		earlier(sess.renewed.Add(s.ttl))
	}
	if s.maxLifetime > 0 {
		earlier(sess.signedIn.Add(s.maxLifetime))
	}
	return end
}

// expiryFrom returns when a session signed in at signedIn and renewed at
// renewed ends: ttl after the renewal, but never past maxLifetime after
// sign-in.
func (s *uiSessions) expiryFrom(signedIn, renewed time.Time) time.Time {
	var expiry time.Time
	if s.ttl > 0 {
		expiry = renewed.Add(s.ttl)
	}
	if s.maxLifetime > 0 {
		if end := signedIn.Add(s.maxLifetime); expiry.IsZero() || end.Before(expiry) {
			expiry = end
		}
	}
	return expiry
}

// setCookie sends sess. A session with an expiry gets a matching Max-Age so
// the browser drops it then too; one without stays a browser-session cookie.
func (s *uiSessions) setCookie(w http.ResponseWriter, r *http.Request, sess uiSession) bool {
	value := s.seal(sess)
	if len(value) > uiSessionMaxCookieValue {
		return false
	}
	// #nosec G124 -- HttpOnly/Secure/SameSite are set inside uiSessionCookieFor; Secure replays the signed-in request's TLS state
	c := uiSessionCookieFor(r)
	c.Value = value
	c.Secure = sess.secure
	c.Path = sess.path
	if !sess.expiry.IsZero() {
		c.MaxAge = max(int(sess.expiry.Sub(s.now()).Seconds()), 1)
	}
	http.SetCookie(w, c)
	return true
}

// uiSessionCookieFor returns the session cookie's attributes for r, with no
// value: its path follows the UI's own, so a prefix-stripping reverse proxy
// keeps it scoped.
func uiSessionCookieFor(r *http.Request) *http.Cookie {
	cookiePath := "/"
	ref, _ := url.Parse(r.Referer())
	if ref != nil {
		if prefix, ok := strings.CutSuffix(ref.EscapedPath(), "/ui/"); ok {
			cookiePath = prefix + "/"
		}
	}
	// #nosec G124 -- HttpOnly is set above; Secure is computed from the
	// request's TLS/Origin above; SameSite is Strict above.
	return &http.Cookie{
		Name:     uiSessionCookie,
		Path:     cookiePath,
		HttpOnly: true,
		Secure:   r.TLS != nil || (ref != nil && ref.Scheme == "https") || strings.HasPrefix(r.Header.Get("Origin"), "https://"),
		SameSite: http.SameSiteStrictMode,
	}
}

// uiSessionExpiryKey holds, in a request's context, when the browser session
// that let the request in ends.
type uiSessionExpiryKey struct{}

// uiSessionStreamContext returns the context a stream opened by r runs in. A
// stream a browser session let in ends when that session does, so a tab left
// open stops receiving; the UI reconnects with a renewed session, or shows
// sign-in. Streams let in some other way run until the client goes.
func uiSessionStreamContext(r *http.Request) (context.Context, context.CancelFunc) {
	if expiry, ok := r.Context().Value(uiSessionExpiryKey{}).(time.Time); ok {
		return context.WithDeadline(r.Context(), expiry)
	}
	return context.WithCancel(r.Context())
}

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

// handler serves the session endpoint:
//   - GET probes the browser session, and renews it when the probe carries
//     uiSessionRenewHeader;
//   - POST signs in with a Bearer key;
//   - DELETE signs out, and needs no session, so an expired one can too.
func (s *uiSessions) handler(authMW chain.Middleware) http.Handler {
	limits := newUISignInLimits()
	signIn := limitUISignIn(func(peer string) bool {
		return limits.allow(peer, time.Now())
	}, authMW(http.HandlerFunc(s.issue)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		switch r.Method {
		case http.MethodGet:
			// A probe verifies the browser session. Key submissions use POST.
			probe := r.Clone(r.Context())
			probe.Header.Del("Authorization")
			probe.Header.Del("X-API-Key")
			authMW(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				s.probe(w, r, r.Header.Get(uiSessionRenewHeader) == "1")
				w.WriteHeader(http.StatusNoContent)
			})).ServeHTTP(w, probe)
		case http.MethodPost:
			signIn.ServeHTTP(w, r)
		case http.MethodDelete:
			s.signOut(w, r)
		default:
			w.Header().Set("Allow", "GET, POST, DELETE")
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

// issue starts a session for the key the auth hooks just allowed.
func (s *uiSessions) issue(w http.ResponseWriter, r *http.Request) {
	now := s.now()
	attrs := uiSessionCookieFor(r)
	sess := uiSession{key: swaputil.ExtractAPIKey(r), signedIn: now, renewed: now, secure: attrs.Secure, path: attrs.Path}
	sess.expiry = s.expiryFrom(now, now)
	if !s.setCookie(w, r, sess) {
		swaputil.SendResponse(w, r, http.StatusBadRequest, "API key is too long for a browser session")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// probe marks the answer when a session cookie of the UI's own pages let the
// probe in, and with renew sends that session again with a fresh expiry. It
// never extends a session past maxLifetime.
func (s *uiSessions) probe(w http.ResponseWriter, r *http.Request, renew bool) {
	c, err := r.Cookie(uiSessionCookie)
	if err != nil || !sameOriginUIRequest(r) {
		return
	}
	sess, ok := s.open(c.Value)
	if !ok {
		return
	}
	if renew {
		// A session renewed by an instance whose clock is ahead keeps that
		// renewal time, so this one never moves its idle deadline earlier.
		if now := s.now(); now.After(sess.renewed) {
			sess.renewed = now
		}
		sess.expiry = s.expiryFrom(sess.signedIn, sess.renewed)
		if !s.setCookie(w, r, sess) {
			return
		}
	}
	w.Header().Set(uiSessionActiveHeader, "1")
}

// signOut ends the browser's session by expiring its cookie. Only this
// instance's own pages may ask, so another site cannot sign a visitor out.
func (s *uiSessions) signOut(w http.ResponseWriter, r *http.Request) {
	if !sameOriginUIRequest(r) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	// Expire the cookie at the path sign-in set, which this request may not
	// show, and only there: another llama-swap on the same host keeps its
	// own. Without a cookie of these sessions, use this request's path.
	// #nosec G124 -- HttpOnly/Secure/SameSite are set inside uiSessionCookieFor
	c := uiSessionCookieFor(r)
	c.MaxAge = -1 // Expire at the path sign-in set, which this request may not show.
	if existing, err := r.Cookie(uiSessionCookie); err == nil {
		if sess, ok := s.unseal(existing.Value); ok && sess.path != "" {
			c.Path = sess.path
			c.Secure = sess.secure
		}
	}
	http.SetCookie(w, c)
	w.WriteHeader(http.StatusNoContent)
}

// authRequests returns separate requests for auth hooks and downstream
// handlers, so neither the session cookie nor its decoded API key can reach
// an upstream or capture.
func (s *uiSessions) authRequests(r *http.Request) (request, credentials *http.Request) {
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
	sess, ok := s.open(session.Value)
	if !ok {
		return clean, clean
	}
	if end := s.end(sess); !end.IsZero() {
		clean = clean.WithContext(context.WithValue(clean.Context(), uiSessionExpiryKey{}, end))
	}
	check := clean.Clone(clean.Context())
	check.Header.Set("Authorization", "Bearer "+sess.key)
	return clean, check
}
