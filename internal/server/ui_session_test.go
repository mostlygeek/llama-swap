package server

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
)

// uiSessionServer is a server with one API key and ui.session from yaml,
// whose session clock the test sets.
func uiSessionServer(t *testing.T, session string) (*Server, *time.Time) {
	t.Helper()
	cfg, err := config.LoadConfigFromReader(strings.NewReader("apiKeys: [the-key]\n" + session))
	if err != nil {
		t.Fatalf("LoadConfigFromReader: %v", err)
	}
	s := newTestServerWithConfig(cfg, newStubRouter(nil, ""), newStubRouter(nil, ""))
	now := time.Unix(1_800_000_000, 0)
	s.uiSessions.now = func() time.Time { return now }
	return s, &now
}

// uiRequest sends a request as the UI does, from its own page under /prefix/.
func uiRequest(s *Server, method, path, site string, cookie *http.Cookie, key string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	r.Header.Set("Sec-Fetch-Site", site)
	r.Header.Set("Sec-Fetch-Mode", "cors")
	r.Header.Set("Referer", "https://swap.example/prefix/ui/")
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

// uiProbe sends the UI's session probe. renew marks it as one that may renew
// the session, as the UI's page loads, clicks and key presses do.
func uiProbe(s *Server, cookie *http.Cookie, renew bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, uiSessionPath, nil)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.Header.Set("Sec-Fetch-Mode", "cors")
	r.Header.Set("Referer", "https://swap.example/prefix/ui/")
	if renew {
		r.Header.Set(uiSessionRenewHeader, "1")
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func signInCookie(t *testing.T, s *Server) *http.Cookie {
	t.Helper()
	w := uiRequest(s, http.MethodPost, uiSessionPath, "same-origin", nil, "the-key")
	if w.Code != http.StatusNoContent || len(w.Result().Cookies()) != 1 {
		t.Fatalf("sign-in: status = %d, cookies = %v", w.Code, w.Result().Cookies())
	}
	return w.Result().Cookies()[0]
}

// TestServer_UISessionLifetime pins ttl and maxLifetime: a session ends once
// unused for ttl, a probe renews it, and no renewal carries it past
// maxLifetime from sign-in.
func TestServer_UISessionLifetime(t *testing.T) {
	s, now := uiSessionServer(t, "ui:\n  session:\n    ttl: 1h\n    maxLifetime: 2h\n")
	start := *now
	signedIn := signInCookie(t, s)
	if signedIn.MaxAge != int(time.Hour.Seconds()) {
		t.Errorf("sign-in cookie Max-Age = %d, want the 1h ttl", signedIn.MaxAge)
	}

	*now = start.Add(30 * time.Minute)
	w := uiProbe(s, signedIn, true)
	if w.Code != http.StatusNoContent || w.Header().Get(uiSessionActiveHeader) != "1" || len(w.Result().Cookies()) != 1 {
		t.Fatalf("probe: status = %d, session header %q, cookies %v; want 204 renewing the session",
			w.Code, w.Header().Get(uiSessionActiveHeader), w.Result().Cookies())
	}
	renewed := w.Result().Cookies()[0]

	*now = start.Add(80 * time.Minute)
	if w := uiRequest(s, http.MethodGet, "/api/version", "same-origin", signedIn, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("the first cookie, unused for over the ttl: status = %d, want 401", w.Code)
	}
	if w := uiRequest(s, http.MethodGet, "/api/version", "same-origin", renewed, ""); w.Code != http.StatusOK {
		t.Errorf("the renewed cookie: status = %d, want 200", w.Code)
	}

	// Kept in use, renewed close to maxLifetime, it still ends at it.
	w = uiProbe(s, renewed, true)
	if len(w.Result().Cookies()) != 1 {
		t.Fatalf("probe at 80m renewed nothing")
	}
	renewed = w.Result().Cookies()[0]
	*now = start.Add(110 * time.Minute)
	w = uiProbe(s, renewed, true)
	if len(w.Result().Cookies()) != 1 {
		t.Fatalf("probe at 110m renewed nothing")
	}
	capped := w.Result().Cookies()[0]
	if capped.MaxAge != int((10 * time.Minute).Seconds()) {
		t.Errorf("renewal near maxLifetime: Max-Age = %d, want the 10m left", capped.MaxAge)
	}
	*now = start.Add(2 * time.Hour)
	if w := uiRequest(s, http.MethodGet, "/api/version", "same-origin", capped, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("at maxLifetime: status = %d, want 401", w.Code)
	}
}

// TestServer_UISessionRenewOnlyFromItsPages pins that a probe from another
// site, or one let in by something other than a session cookie, renews
// nothing.
func TestServer_UISessionRenewOnlyFromItsPages(t *testing.T) {
	s, _ := uiSessionServer(t, "")
	cookie := signInCookie(t, s)
	r := httptest.NewRequest(http.MethodGet, uiSessionPath, nil)
	r.Header.Set("Sec-Fetch-Site", "same-site")
	r.Header.Set(uiSessionRenewHeader, "1")
	r.AddCookie(cookie)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if len(w.Result().Cookies()) != 0 {
		t.Errorf("a probe from another site renewed the session")
	}
	if w := uiRequest(s, http.MethodGet, uiSessionPath, "same-origin", nil, "the-key"); len(w.Result().Cookies()) != 0 || w.Header().Get(uiSessionActiveHeader) != "" {
		t.Errorf("a probe without a session cookie set one, or reported a session")
	}
}

// TestServer_UISessionDefaults pins the defaults: a 7-day ttl, and a session
// cookie with no expiry once both ttl and maxLifetime are 0.
func TestServer_UISessionDefaults(t *testing.T) {
	s, _ := uiSessionServer(t, "")
	if c := signInCookie(t, s); c.MaxAge != int(config.DefaultUISessionTTL.Seconds()) {
		t.Errorf("default Max-Age = %d, want %d", c.MaxAge, int(config.DefaultUISessionTTL.Seconds()))
	}

	forever, now := uiSessionServer(t, "ui:\n  session:\n    ttl: 0s\n    maxLifetime: 0s\n")
	c := signInCookie(t, forever)
	if c.MaxAge != 0 {
		t.Errorf("no ttl or cap: Max-Age = %d, want a browser-session cookie", c.MaxAge)
	}
	*now = now.Add(365 * 24 * time.Hour)
	if w := uiRequest(forever, http.MethodGet, "/api/version", "same-origin", c, ""); w.Code != http.StatusOK {
		t.Errorf("no ttl or cap, a year on: status = %d, want 200", w.Code)
	}
}

// TestServer_UISessionLoweredTTL pins that lowering ttl applies to a cookie
// issued under the longer one: it ends once unused for the new ttl, and stays
// ended, even while the expiry it was given is still far off.
func TestServer_UISessionLoweredTTL(t *testing.T) {
	long, longNow := uiSessionServer(t, "ui:\n  session:\n    secret: 0123456789abcdef0123456789abcdef\n")
	start := *longNow
	cookie := signInCookie(t, long)
	short, shortNow := uiSessionServer(t, "ui:\n  session:\n    secret: 0123456789abcdef0123456789abcdef\n    ttl: 1h\n")
	for _, c := range []struct {
		after time.Duration
		want  int
	}{
		{59 * time.Minute, http.StatusOK},
		{2 * time.Hour, http.StatusUnauthorized},
		{167 * time.Hour, http.StatusUnauthorized},
	} {
		*shortNow = start.Add(c.after)
		if w := uiRequest(short, http.MethodGet, "/api/version", "same-origin", cookie, ""); w.Code != c.want {
			t.Errorf("a 7-day session %s after its last use, ttl lowered to 1h: status = %d, want %d", c.after, w.Code, c.want)
		}
	}
}

// TestServer_UISessionSecret pins that instances sharing a secret share a
// sign-in, and that a different secret does not read the cookie.
func TestServer_UISessionSecret(t *testing.T) {
	const secret = "ui:\n  session:\n    secret: 0123456789abcdef0123456789abcdef\n"
	first, _ := uiSessionServer(t, secret)
	cookie := signInCookie(t, first)
	second, _ := uiSessionServer(t, secret)
	if w := uiRequest(second, http.MethodGet, "/api/version", "same-origin", cookie, ""); w.Code != http.StatusOK {
		t.Errorf("another instance with the same secret: status = %d, want 200", w.Code)
	}
	other, _ := uiSessionServer(t, "ui:\n  session:\n    secret: fedcba9876543210fedcba9876543210\n")
	if w := uiRequest(other, http.MethodGet, "/api/version", "same-origin", cookie, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("an instance with another secret: status = %d, want 401", w.Code)
	}
}

// TestServer_UISessionSignOut pins DELETE: it expires the cookie at the path
// it was set on, needs no session, and is refused from another site.
func TestServer_UISessionSignOut(t *testing.T) {
	s, _ := uiSessionServer(t, "")
	w := uiRequest(s, http.MethodDelete, uiSessionPath, "same-origin", nil, "")
	cookies := w.Result().Cookies()
	if w.Code != http.StatusNoContent || len(cookies) != 1 || cookies[0].Name != uiSessionCookie ||
		cookies[0].MaxAge >= 0 || cookies[0].Path != "/prefix/" {
		t.Fatalf("sign-out: status = %d, cookies = %v; want 204 expiring the cookie at /prefix/", w.Code, cookies)
	}
	if w := uiRequest(s, http.MethodDelete, uiSessionPath, "cross-site", nil, ""); w.Code != http.StatusForbidden || len(w.Result().Cookies()) != 0 {
		t.Errorf("sign-out from another site: status = %d, cookies %v; want 403 and none", w.Code, w.Result().Cookies())
	}
}

// TestServer_UISessionSecretStaysOnServer pins that the UI config sent to
// browsers leaves ui.session out.
func TestServer_UISessionSecretStaysOnServer(t *testing.T) {
	s, _ := uiSessionServer(t, "ui:\n  session:\n    secret: 0123456789abcdef0123456789abcdef\n")
	j, err := json.Marshal(s.cfg.UI)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(j), "0123456789abcdef") || strings.Contains(strings.ToLower(string(j)), "session\":{") {
		t.Errorf("UI config JSON carries ui.session: %s", j)
	}
}

// TestServer_UISessionRenewOnlyWhenAsked pins that only a probe marked with
// uiSessionRenewHeader renews, while every probe reports the session: the
// UI's probe after a refused request must not keep an idle session alive.
func TestServer_UISessionRenewOnlyWhenAsked(t *testing.T) {
	s, _ := uiSessionServer(t, "")
	cookie := signInCookie(t, s)
	w := uiProbe(s, cookie, false)
	if w.Code != http.StatusNoContent || w.Header().Get(uiSessionActiveHeader) != "1" || len(w.Result().Cookies()) != 0 {
		t.Errorf("unmarked probe: status = %d, session header %q, cookies %v; want 204 reporting the session without renewing it",
			w.Code, w.Header().Get(uiSessionActiveHeader), w.Result().Cookies())
	}
	r := httptest.NewRequest(http.MethodGet, uiSessionPath, nil)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.Header.Set(uiSessionRenewHeader, "true")
	r.AddCookie(cookie)
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if len(w.Result().Cookies()) != 0 {
		t.Errorf("a probe marked %q, not \"1\", renewed the session", "true")
	}
	w = uiProbe(s, cookie, true)
	if w.Code != http.StatusNoContent || w.Header().Get(uiSessionActiveHeader) != "1" || len(w.Result().Cookies()) != 1 {
		t.Errorf("marked probe: status = %d, session header %q, cookies %v; want 204 renewing the session",
			w.Code, w.Header().Get(uiSessionActiveHeader), w.Result().Cookies())
	}
}

// TestServer_UISessionKeepsSecure pins that a renewal keeps the Secure flag
// sign-in set, though the renewing request shows no scheme: behind a TLS
// proxy with Referrer-Policy: no-referrer, a same-origin GET carries neither
// a Referer nor an Origin.
func TestServer_UISessionKeepsSecure(t *testing.T) {
	s, _ := uiSessionServer(t, "")
	for _, https := range []bool{true, false} {
		in := httptest.NewRequest(http.MethodPost, uiSessionPath, nil)
		in.Header.Set("Sec-Fetch-Site", "same-origin")
		in.Header.Set("Authorization", "Bearer the-key")
		if https {
			in.Header.Set("Origin", "https://swap.example")
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, in)
		if len(w.Result().Cookies()) != 1 || w.Result().Cookies()[0].Secure != https {
			t.Fatalf("sign-in, https %v: cookies %v", https, w.Result().Cookies())
		}

		renew := httptest.NewRequest(http.MethodGet, uiSessionPath, nil)
		renew.Header.Set("Sec-Fetch-Site", "same-origin")
		renew.Header.Set(uiSessionRenewHeader, "1")
		if !https {
			renew.Header.Set("Referer", "https://swap.example/ui/")
		}
		renew.AddCookie(w.Result().Cookies()[0])
		w = httptest.NewRecorder()
		s.ServeHTTP(w, renew)
		if len(w.Result().Cookies()) != 1 || w.Result().Cookies()[0].Secure != https {
			t.Errorf("renewal of a session signed in with https %v: cookies %v; want Secure %v", https, w.Result().Cookies(), https)
		}
	}
}

// TestServer_UISessionStreamEndsWithSession pins that an event or log stream
// a session opened ends when that session does, while one opened with an API
// key runs on.
func TestServer_UISessionStreamEndsWithSession(t *testing.T) {
	s, now := uiSessionServer(t, "ui:\n  session:\n    ttl: 5m\n")
	// Sign in so the session ends 2.5s from now on the real clock; sealed to
	// whole seconds, that is 1.5s to 2.5s, well after the first check.
	*now = time.Now().Add(-5*time.Minute + 2500*time.Millisecond)
	cookie := signInCookie(t, s)
	s.uiSessions.now = time.Now
	// The cookie holds whole seconds, so the session ends here exactly.
	deadline := time.Unix(now.Unix(), 0).Add(5 * time.Minute)

	type stream struct {
		name   string
		done   chan struct{}
		closed time.Time
		rec    *httptest.ResponseRecorder
		stop   context.CancelFunc
	}
	open := func(path string, cookie *http.Cookie, key string) *stream {
		ctx, stop := context.WithCancel(context.Background())
		r := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set("Referer", "https://swap.example/prefix/ui/")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		if key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		st := &stream{name: path, done: make(chan struct{}), rec: httptest.NewRecorder(), stop: stop}
		go func() {
			defer close(st.done)
			s.ServeHTTP(st.rec, r)
			st.closed = time.Now()
		}()
		return st
	}

	var sessions, keyed []*stream
	for _, path := range []string{"/api/events", "/logs/stream"} {
		sessions = append(sessions, open(path, cookie, ""))
		keyed = append(keyed, open(path, nil, "the-key"))
	}
	defer func() {
		for _, st := range append(sessions, keyed...) {
			st.stop()
			<-st.done
		}
	}()

	time.Sleep(300 * time.Millisecond)
	for _, st := range sessions {
		select {
		case <-st.done:
			t.Fatalf("%s: the session's stream ended before the session did (status %d)", st.name, st.rec.Code)
		default:
		}
	}
	for _, st := range sessions {
		select {
		case <-st.done:
			if st.rec.Code != http.StatusOK {
				t.Errorf("%s: status %d, want a 200 stream", st.name, st.rec.Code)
			}
			if early, late := deadline.Sub(st.closed), st.closed.Sub(deadline); early > 100*time.Millisecond || late > time.Second {
				t.Errorf("%s: closed at %s, want at the session's end %s", st.name, st.closed.Format(time.StampMilli), deadline.Format(time.StampMilli))
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s: the session's stream still runs after the session ended", st.name)
		}
	}
	for _, st := range keyed {
		select {
		case <-st.done:
			t.Errorf("%s: a stream opened with an API key ended with someone else's session", st.name)
		default:
		}
	}
}

// TestServer_UISessionStreamEndsAtLoweredLimits pins that a stream ends at
// the current ttl or maxLifetime even when the cookie that opened it was
// issued with no expiry or a later one, so lowering either also bounds open
// streams.
func TestServer_UISessionStreamEndsAtLoweredLimits(t *testing.T) {
	const secret = "    secret: 0123456789abcdef0123456789abcdef\n"
	for name, c := range map[string]struct{ issuedUnder, now string }{
		"cap, no expiry":    {"ttl: 0s\n    maxLifetime: 0s", "ttl: 0s\n    maxLifetime: 5m"},
		"cap, later expiry": {"ttl: 0s\n    maxLifetime: 720h", "ttl: 0s\n    maxLifetime: 5m"},
		"ttl, later expiry": {"ttl: 168h\n    maxLifetime: 0s", "ttl: 5m\n    maxLifetime: 0s"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			issuer, issuerNow := uiSessionServer(t, "ui:\n  session:\n    "+c.issuedUnder+"\n"+secret)
			// Signed in so the lowered 5m limit ends the session 2.5s from now.
			*issuerNow = time.Now().Add(-5*time.Minute + 2500*time.Millisecond)
			cookie := signInCookie(t, issuer)
			// The cookie holds whole seconds, so the lowered limit falls here.
			deadline := time.Unix(issuerNow.Unix(), 0).Add(5 * time.Minute)

			capped, _ := uiSessionServer(t, "ui:\n  session:\n    "+c.now+"\n"+secret)
			capped.uiSessions.now = time.Now

			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			r := httptest.NewRequest(http.MethodGet, "/api/events", nil).WithContext(ctx)
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			r.Header.Set("Referer", "https://swap.example/prefix/ui/")
			r.AddCookie(cookie)
			rec := httptest.NewRecorder()
			done := make(chan struct{})
			var closed time.Time
			go func() {
				defer close(done)
				capped.ServeHTTP(rec, r)
				closed = time.Now()
			}()

			select {
			case <-done:
				t.Fatalf("the stream ended before the cap (status %d)", rec.Code)
			case <-time.After(300 * time.Millisecond):
			}
			select {
			case <-done:
				if rec.Code != http.StatusOK {
					t.Errorf("status %d, want a 200 stream", rec.Code)
				}
				if early, late := deadline.Sub(closed), closed.Sub(deadline); early > 100*time.Millisecond || late > time.Second {
					t.Errorf("closed at %s, want at the lowered limit %s", closed.Format(time.StampMilli), deadline.Format(time.StampMilli))
				}
			case <-time.After(6 * time.Second):
				t.Errorf("the stream ran past the lowered limit")
				stop()
				<-done
			}
		})
	}
}

// TestServer_UISessionLoweredMaxLifetime pins that lowering maxLifetime ends
// sessions older than the new cap, and that a newly set ttl ends a session
// issued with no expiry once it goes unused that long.
func TestServer_UISessionLoweredMaxLifetime(t *testing.T) {
	const secret = "    secret: 0123456789abcdef0123456789abcdef\n"
	long, longNow := uiSessionServer(t, "ui:\n  session:\n    ttl: 0s\n"+secret)
	start := *longNow
	cookie := signInCookie(t, long)

	short, shortNow := uiSessionServer(t, "ui:\n  session:\n    ttl: 0s\n    maxLifetime: 1h\n"+secret)
	*shortNow = start.Add(59 * time.Minute)
	if w := uiRequest(short, http.MethodGet, "/api/version", "same-origin", cookie, ""); w.Code != http.StatusOK {
		t.Errorf("under the lowered cap: status = %d, want 200", w.Code)
	}
	*shortNow = start.Add(time.Hour)
	if w := uiRequest(short, http.MethodGet, "/api/version", "same-origin", cookie, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("at the lowered cap: status = %d, want 401", w.Code)
	}

	forever, foreverNow := uiSessionServer(t, "ui:\n  session:\n    ttl: 0s\n    maxLifetime: 0s\n"+secret)
	signedIn := *foreverNow
	noExpiry := signInCookie(t, forever)
	withTTL, withTTLNow := uiSessionServer(t, "ui:\n  session:\n    ttl: 1h\n    maxLifetime: 0s\n"+secret)
	*withTTLNow = signedIn.Add(59 * time.Minute)
	if w := uiRequest(withTTL, http.MethodGet, "/api/version", "same-origin", noExpiry, ""); w.Code != http.StatusOK {
		t.Errorf("a session with no expiry, used within a newly set ttl: status = %d, want 200", w.Code)
	}
	*withTTLNow = signedIn.Add(time.Hour)
	if w := uiRequest(withTTL, http.MethodGet, "/api/version", "same-origin", noExpiry, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("a session with no expiry, unused for a newly set ttl: status = %d, want 401", w.Code)
	}
}

// TestServer_UISessionBoundaries pins the exact second a session ends, at
// its ttl and at its cap, and the clock skew allowed between instances that
// share a secret.
func TestServer_UISessionBoundaries(t *testing.T) {
	version := func(s *Server, c *http.Cookie) int {
		return uiRequest(s, http.MethodGet, "/api/version", "same-origin", c, "").Code
	}
	for _, session := range []string{"ttl: 1h\n    maxLifetime: 0s", "ttl: 0s\n    maxLifetime: 1h"} {
		s, now := uiSessionServer(t, "ui:\n  session:\n    "+session+"\n")
		start := *now
		c := signInCookie(t, s)
		*now = start.Add(time.Hour - time.Second)
		if code := version(s, c); code != http.StatusOK {
			t.Errorf("%s, a second before the end: status = %d, want 200", session, code)
		}
		*now = start.Add(time.Hour)
		if code := version(s, c); code != http.StatusUnauthorized {
			t.Errorf("%s, at the end: status = %d, want 401", session, code)
		}
	}

	const shared = "ui:\n  session:\n    ttl: 1h\n    secret: 0123456789abcdef0123456789abcdef\n"
	ahead, aheadNow := uiSessionServer(t, shared)
	behind, behindNow := uiSessionServer(t, shared)
	start := *behindNow
	for _, c := range []struct {
		skew time.Duration
		want int
	}{
		{5 * time.Minute, http.StatusOK},
		{5*time.Minute + time.Second, http.StatusUnauthorized},
	} {
		*aheadNow = start.Add(c.skew)
		if code := version(behind, signInCookie(t, ahead)); code != c.want {
			t.Errorf("signed in on a clock %s ahead: status = %d, want %d", c.skew, code, c.want)
		}
	}
}

// TestServer_UISessionVersion pins that a cookie sealed in another format,
// such as version 2 before the renewal time, is refused.
func TestServer_UISessionVersion(t *testing.T) {
	s, now := uiSessionServer(t, "")
	seal := func(version byte) *http.Cookie {
		plain := []byte{version, 0}
		plain = binary.BigEndian.AppendUint64(plain, uint64(now.Unix()))
		plain = binary.BigEndian.AppendUint64(plain, uint64(now.Unix()))
		plain = binary.BigEndian.AppendUint64(plain, uint64(now.Add(time.Hour).Unix()))
		plain = binary.BigEndian.AppendUint16(plain, 1)
		plain = append(plain, "/the-key"...)
		return &http.Cookie{Name: uiSessionCookie, Value: base64.RawURLEncoding.EncodeToString(s.uiSessions.aead.Seal(nil, nil, plain, nil))}
	}
	for _, v := range []byte{1, 2, 4} {
		if w := uiRequest(s, http.MethodGet, "/api/version", "same-origin", seal(v), ""); w.Code != http.StatusUnauthorized {
			t.Errorf("version %d cookie: status = %d, want 401", v, w.Code)
		}
	}
	if w := uiRequest(s, http.MethodGet, "/api/version", "same-origin", seal(uiSessionVersion), ""); w.Code != http.StatusOK {
		t.Errorf("a current-version cookie built the same way: status = %d, want 200", w.Code)
	}
}

// TestServer_UISessionKeepsPath pins that renewal and sign-out use the path
// sign-in set, though a later request carries no Referer to derive it from,
// as after a proxy starts sending Referrer-Policy: no-referrer.
func TestServer_UISessionKeepsPath(t *testing.T) {
	s, _ := uiSessionServer(t, "")
	signedIn := signInCookie(t, s) // from the UI under /prefix/
	if signedIn.Path != "/prefix/" {
		t.Fatalf("sign-in cookie path = %q, want /prefix/", signedIn.Path)
	}
	bare := func(method string, renew bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, uiSessionPath, nil)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		if renew {
			r.Header.Set(uiSessionRenewHeader, "1")
		}
		r.AddCookie(signedIn)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	if c := bare(http.MethodGet, true).Result().Cookies(); len(c) != 1 || c[0].Path != "/prefix/" {
		t.Errorf("renewal without a Referer: cookies %v, want one at /prefix/", c)
	}
	expired := map[string]bool{}
	for _, c := range bare(http.MethodDelete, false).Result().Cookies() {
		if c.Name == uiSessionCookie && c.MaxAge < 0 {
			expired[c.Path] = true
		}
	}
	if !expired["/prefix/"] || expired["/"] {
		t.Errorf("sign-out without a Referer expired %v, want only the cookie at /prefix/, not another llama-swap's at /", expired)
	}
}

// TestServer_UISessionCookieSizeLimit pins the longest key a browser session
// takes from the UI under /prefix/: uiSessionMaxCookieValue less the sealed
// header, the path and the cipher's nonce and tag. Every key #1429's sign-in
// took, up to 2822 bytes, still fits.
func TestServer_UISessionCookieSizeLimit(t *testing.T) {
	const longest = 2861 // 3900 base64 characters hold 2925 bytes; 2925 - 28 - 28 - 8
	for _, c := range []struct {
		keyLen int
		want   int
	}{
		{2822, http.StatusNoContent},
		{longest, http.StatusNoContent},
		{longest + 1, http.StatusBadRequest},
	} {
		key := strings.Repeat("k", c.keyLen)
		cfg, err := config.LoadConfigFromReader(strings.NewReader("apiKeys: [" + key + "]\n"))
		if err != nil {
			t.Fatalf("LoadConfigFromReader: %v", err)
		}
		s := newTestServerWithConfig(cfg, newStubRouter(nil, ""), newStubRouter(nil, ""))
		if w := uiRequest(s, http.MethodPost, uiSessionPath, "same-origin", nil, key); w.Code != c.want {
			t.Errorf("a %d-byte key: sign-in status = %d, want %d", c.keyLen, w.Code, c.want)
		}
	}
}

// TestServer_UISessionRenewalOnSlowClock pins that an instance whose clock is
// behind keeps a renewal time set by one ahead of it, so renewing there never
// moves the session's idle deadline earlier for the instance ahead.
func TestServer_UISessionRenewalOnSlowClock(t *testing.T) {
	const shared = "ui:\n  session:\n    ttl: 5m\n    secret: 0123456789abcdef0123456789abcdef\n"
	fast, fastNow := uiSessionServer(t, shared)
	slow, _ := uiSessionServer(t, shared)
	start := *fastNow
	*fastNow = start.Add(3 * time.Minute)
	cookie := signInCookie(t, fast)

	w := uiProbe(slow, cookie, true)
	if len(w.Result().Cookies()) != 1 {
		t.Fatalf("renewal on the slow instance set no cookie")
	}
	renewed := w.Result().Cookies()[0]
	if renewed.MaxAge != int((8 * time.Minute).Seconds()) {
		t.Errorf("renewal on a clock 3m behind: Max-Age = %d, want 480, the fast instance's renewal plus ttl", renewed.MaxAge)
	}
	*fastNow = start.Add(7 * time.Minute)
	if code := uiRequest(fast, http.MethodGet, "/api/version", "same-origin", renewed, "").Code; code != http.StatusOK {
		t.Errorf("4m after its last renewal, on the fast instance: status = %d, want 200", code)
	}
}
