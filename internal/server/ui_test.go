package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
)

func TestServer_AcceptsBrotli(t *testing.T) {
	cases := []struct {
		accept string
		want   bool
	}{
		{"", false},
		{"gzip", false},
		{"deflate", false},
		{"brotli", false},
		{"gzip, deflate, br", true},
		{"br;q=1.0, gzip;q=0.8", true},
	}
	for _, c := range cases {
		if got := acceptsBrotli(c.accept); got != c.want {
			t.Errorf("acceptsBrotli(%q) = %v, want %v", c.accept, got, c.want)
		}
	}
}

func uiTestFS() http.FileSystem {
	return http.FS(fstest.MapFS{
		"index.html":  {Data: []byte("<html>app</html>")},
		"app.js":      {Data: []byte("plain")},
		"app.js.br":   {Data: []byte("brotli")},
		"favicon.ico": {Data: []byte("icon")},
	})
}

func serveUIRequest(t *testing.T, path, acceptEncoding string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if acceptEncoding != "" {
		req.Header.Set("Accept-Encoding", acceptEncoding)
	}
	w := httptest.NewRecorder()
	serveUI(uiTestFS(), w, req)
	return w
}

func TestServer_ServeUI_File(t *testing.T) {
	w := serveUIRequest(t, "/ui/app.js", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if w.Body.String() != "plain" {
		t.Errorf("body = %q, want plain", w.Body.String())
	}
}

func TestServer_ServeUI_Brotli(t *testing.T) {
	w := serveUIRequest(t, "/ui/app.js", "gzip, br")
	if got := w.Header().Get("Content-Encoding"); got != "br" {
		t.Fatalf("Content-Encoding = %q, want br", got)
	}
	if w.Body.String() != "brotli" {
		t.Errorf("body = %q, want brotli", w.Body.String())
	}
}

func TestServer_ServeUI_GzipOnlyClientGetsPlain(t *testing.T) {
	w := serveUIRequest(t, "/ui/app.js", "gzip, deflate")
	if got := w.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, want empty", got)
	}
	if w.Body.String() != "plain" {
		t.Errorf("body = %q, want plain", w.Body.String())
	}
}

func TestServer_ServeUI_IndexAndRoot(t *testing.T) {
	for _, path := range []string{"/ui/", "/ui/index.html"} {
		w := serveUIRequest(t, path, "")
		if w.Code != http.StatusOK || w.Body.String() != "<html>app</html>" {
			t.Errorf("%s: status=%d body=%q", path, w.Code, w.Body.String())
		}
	}
}

func TestServer_ServeUI_SPAFallback(t *testing.T) {
	w := serveUIRequest(t, "/ui/models", "")
	if w.Code != http.StatusOK || w.Body.String() != "<html>app</html>" {
		t.Errorf("SPA fallback: status=%d body=%q", w.Code, w.Body.String())
	}
}

func TestServer_ServeUI_MissingFile(t *testing.T) {
	w := serveUIRequest(t, "/ui/missing.js", "")
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestServer_ServeUI_ContentSecurityPolicy(t *testing.T) {
	for _, path := range []string{"/ui/", "/ui/models", "/ui/app.js", "/ui/missing.js"} {
		w := serveUIRequest(t, path, "")
		if got := w.Header().Get("Content-Security-Policy"); got != uiContentSecurityPolicy {
			t.Errorf("%s: Content-Security-Policy = %q", path, got)
		}
	}
}
