package server

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/tidwall/gjson"
)

func TestServer_ApplyFilters(t *testing.T) {
	t.Run("useModelName rewrite", func(t *testing.T) {
		out, err := applyFilters([]byte(`{"model":"alias","temp":1}`), "alias", "real-model", config.Filters{})
		if err != nil {
			t.Fatalf("applyFilters: %v", err)
		}
		if got := gjson.GetBytes(out, "model").String(); got != "real-model" {
			t.Errorf("model = %q, want real-model", got)
		}
	})

	t.Run("strip and set params", func(t *testing.T) {
		f := config.Filters{
			StripParams: "temperature",
			SetParams:   map[string]any{"top_p": 0.9},
		}
		out, err := applyFilters([]byte(`{"model":"m","temperature":0.7}`), "m", "", f)
		if err != nil {
			t.Fatalf("applyFilters: %v", err)
		}
		if gjson.GetBytes(out, "temperature").Exists() {
			t.Error("temperature should be stripped")
		}
		if got := gjson.GetBytes(out, "top_p").Float(); got != 0.9 {
			t.Errorf("top_p = %v, want 0.9", got)
		}
	})

	t.Run("set-if-undefined applied when request lacks the key", func(t *testing.T) {
		f := config.Filters{
			SetParams: map[string]any{"max_tokens?": 32768},
		}
		out, err := applyFilters([]byte(`{"model":"m"}`), "m", "", f)
		if err != nil {
			t.Fatalf("applyFilters: %v", err)
		}
		if got := gjson.GetBytes(out, "max_tokens").Int(); got != 32768 {
			t.Errorf("max_tokens = %v, want 32768", got)
		}
	})

	t.Run("request value wins over set-if-undefined", func(t *testing.T) {
		f := config.Filters{
			SetParams: map[string]any{"max_tokens?": 32768},
		}
		out, err := applyFilters([]byte(`{"model":"m","max_tokens":64}`), "m", "", f)
		if err != nil {
			t.Fatalf("applyFilters: %v", err)
		}
		if got := gjson.GetBytes(out, "max_tokens").Int(); got != 64 {
			t.Errorf("max_tokens = %v, want 64", got)
		}
	})

	t.Run("request null, zero and false count as sent", func(t *testing.T) {
		f := config.Filters{
			SetParams: map[string]any{
				"max_tokens?": 32768,
				"stream?":     true,
				"stop?":       "</s>",
			},
		}
		out, err := applyFilters([]byte(`{"model":"m","max_tokens":0,"stream":false,"stop":null}`), "m", "", f)
		if err != nil {
			t.Fatalf("applyFilters: %v", err)
		}
		if got := gjson.GetBytes(out, "max_tokens").Int(); got != 0 {
			t.Errorf("max_tokens = %v, want 0", got)
		}
		if got := gjson.GetBytes(out, "stream").Bool(); got != false {
			t.Errorf("stream = %v, want false", got)
		}
		if got := gjson.GetBytes(out, "stop"); got.Type != gjson.Null {
			t.Errorf("stop = %v, want null", got)
		}
	})

	t.Run("stripped param counts as not sent", func(t *testing.T) {
		f := config.Filters{
			StripParams: "temperature",
			SetParams:   map[string]any{"temperature?": 0.2},
		}
		out, err := applyFilters([]byte(`{"model":"m","temperature":0.7}`), "m", "", f)
		if err != nil {
			t.Fatalf("applyFilters: %v", err)
		}
		if got := gjson.GetBytes(out, "temperature").Float(); got != 0.2 {
			t.Errorf("temperature = %v, want 0.2", got)
		}
	})

	t.Run("set-if-undefined keys are paths, consistent with the write target", func(t *testing.T) {
		f := config.Filters{
			SetParams: map[string]any{"chat_template_kwargs.enable_thinking?": true},
		}

		// Nested value present: the check finds it at the path the write
		// would target, so the configured value yields.
		out, err := applyFilters([]byte(`{"model":"m","chat_template_kwargs":{"enable_thinking":false}}`), "m", "", f)
		if err != nil {
			t.Fatalf("applyFilters: %v", err)
		}
		if got := gjson.GetBytes(out, "chat_template_kwargs.enable_thinking").Bool(); got != false {
			t.Errorf("enable_thinking = %v, want false (request value kept)", got)
		}

		// Absent: the configured value writes the nested location, exactly
		// where a hard setParams key would write.
		out, err = applyFilters([]byte(`{"model":"m"}`), "m", "", f)
		if err != nil {
			t.Fatalf("applyFilters: %v", err)
		}
		if got := gjson.GetBytes(out, "chat_template_kwargs.enable_thinking").Bool(); got != true {
			t.Errorf("enable_thinking = %v, want true (set-if-undefined applied)", got)
		}
	})

	t.Run("set-if-undefined setParamsByID is a no-op when setParams already set the key", func(t *testing.T) {
		// Filters apply like a pipe: stripParams | setParams | setParamsByID.
		// A "?" key only fills what is undefined at its stage, so a value an
		// earlier stage set counts as defined.
		f := config.Filters{
			SetParams:     map[string]any{"top_p": 0.5},
			SetParamsByID: map[string]map[string]any{"alias": {"top_p?": 0.1}},
		}

		for _, body := range []string{`{"model":"alias"}`, `{"model":"alias","top_p":0.9}`} {
			out, err := applyFilters([]byte(body), "alias", "", f)
			if err != nil {
				t.Fatalf("applyFilters(%s): %v", body, err)
			}
			if got := gjson.GetBytes(out, "top_p").Float(); got != 0.5 {
				t.Errorf("top_p = %v, want 0.5 (setParams value, body %s)", got, body)
			}
		}
	})

	t.Run("pipe order: stripParams then setParams then setParamsByID", func(t *testing.T) {
		// The example from issue #1052: strip removes the client value,
		// setParams forces 1000, and both "?" entries are no-ops because
		// setParams has already set the key.
		f := config.Filters{
			StripParams: "max_tokens",
			SetParams:   map[string]any{"max_tokens": 1000},
			SetParamsByID: map[string]map[string]any{
				"my-model":      {"max_tokens?": 500},
				"my-model:high": {"max_tokens?": 2000},
			},
		}

		for _, requested := range []string{"my-model", "my-model:high"} {
			out, err := applyFilters([]byte(`{"model":"m","max_tokens":999}`), requested, "", f)
			if err != nil {
				t.Fatalf("applyFilters(%s): %v", requested, err)
			}
			if got := gjson.GetBytes(out, "max_tokens").Int(); got != 1000 {
				t.Errorf("max_tokens = %v, want 1000 (requested %s)", got, requested)
			}
		}
	})

	t.Run("setParamsByID overrides setParams", func(t *testing.T) {
		f := config.Filters{
			SetParams:     map[string]any{"top_p": 0.5},
			SetParamsByID: map[string]map[string]any{"alias": {"top_p": 0.1}},
		}
		out, err := applyFilters([]byte(`{"model":"alias"}`), "alias", "", f)
		if err != nil {
			t.Fatalf("applyFilters: %v", err)
		}
		if got := gjson.GetBytes(out, "top_p").Float(); got != 0.1 {
			t.Errorf("top_p = %v, want 0.1", got)
		}
	})
}

func TestServer_ResolveFilters_QualifiedPeer(t *testing.T) {
	want := config.Filters{StripParams: "temperature"}
	cfg := config.Config{Peers: config.PeerDictionaryConfig{
		"remote": {
			Models:  []string{"org/model"},
			Filters: want,
		},
	}}

	useModelName, got, ok := resolveFilters(cfg, "remote/org/model")
	if !ok {
		t.Fatal("qualified peer filters were not resolved")
	}
	if useModelName != "" {
		t.Fatalf("useModelName = %q, want empty for peer", useModelName)
	}
	if got.StripParams != want.StripParams {
		t.Fatalf("StripParams = %q, want %q", got.StripParams, want.StripParams)
	}
}

func TestServer_FormFilterMiddleware(t *testing.T) {
	cfg := config.Config{Models: map[string]config.ModelConfig{
		"whisper": {UseModelName: "whisper-large-v3"},
	}}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("model", "whisper")
	fw, _ := mw.CreateFormFile("file", "a.wav")
	fw.Write([]byte("xx"))
	mw.Close()

	r := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())

	var gotModel, gotFilename, gotFileBody string
	var gotContext swaputil.ReqContextData
	final := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(swaputil.MaxMultiPartSize); err != nil {
			t.Errorf("ParseMultipartForm: %v", err)
			return
		}
		gotModel = r.MultipartForm.Value["model"][0]
		fileHeader := r.MultipartForm.File["file"][0]
		gotFilename = fileHeader.Filename
		file, err := fileHeader.Open()
		if err != nil {
			t.Errorf("open file: %v", err)
			return
		}
		data, err := io.ReadAll(file)
		file.Close()
		if err != nil {
			t.Errorf("read file: %v", err)
			return
		}
		gotFileBody = string(data)
		gotContext, _ = swaputil.ReadContext(r.Context())
	})
	CreateFormFilterMiddleware(cfg)(final).ServeHTTP(httptest.NewRecorder(), r)

	if gotModel != "whisper-large-v3" {
		t.Errorf("model rewritten to %q, want whisper-large-v3", gotModel)
	}
	if gotFilename != "a.wav" {
		t.Errorf("filename = %q, want a.wav", gotFilename)
	}
	if gotFileBody != "xx" {
		t.Errorf("file body = %q, want xx", gotFileBody)
	}
	if gotContext.Model != "whisper" || gotContext.ModelID != "whisper" {
		t.Errorf("request context = %+v, want original whisper model", gotContext)
	}
}

// A bodyless request must never be given a body of its own (#1352).
func TestServer_FilterMiddleware_SkipsBodylessRequests(t *testing.T) {
	cfg := config.Config{Models: map[string]config.ModelConfig{
		"whisper": {UseModelName: "whisper-large-v3"},
	}}

	var reached bool
	var gotBody, gotQuery string
	var gotContentLength int64
	var gotContentLengthHeader string
	final := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			return
		}
		reached = true
		gotBody = string(body)
		gotQuery = r.URL.RawQuery
		gotContentLength = r.ContentLength
		gotContentLengthHeader = r.Header.Get("Content-Length")
	})

	requests := []struct {
		name    string
		method  string
		path    string
		query   string
		headers map[string]string
	}{
		{
			name:   "realtime websocket upgrade",
			method: http.MethodGet,
			path:   "/v1/realtime",
			query:  "model=whisper&intent=transcription",
			headers: map[string]string{
				"Content-Type": "application/json",
				"Upgrade":      "websocket",
				"Connection":   "Upgrade",
			},
		},
		{
			name:    "query model GET",
			method:  http.MethodGet,
			path:    "/props",
			query:   "model=whisper",
			headers: map[string]string{"Content-Type": "application/json"},
		},
		{
			name:   "realtime upgrade, multipart content type",
			method: http.MethodGet,
			path:   "/v1/realtime",
			query:  "model=whisper",
			headers: map[string]string{
				"Content-Type": "multipart/form-data; boundary=x",
				"Upgrade":      "websocket",
				"Connection":   "Upgrade",
			},
		},
		{
			name:    "query model GET, multipart content type",
			method:  http.MethodGet,
			path:    "/v1/audio/voices",
			query:   "model=whisper",
			headers: map[string]string{"Content-Type": "multipart/form-data; boundary=x"},
		},
		{
			name:   "POST websocket upgrade",
			method: http.MethodPost,
			path:   "/v1/realtime",
			query:  "model=whisper",
			headers: map[string]string{
				"Content-Type": "application/json",
				"Upgrade":      "websocket",
				"Connection":   "Upgrade",
			},
		},
	}

	middlewares := []struct {
		name string
		mw   chain.Middleware
	}{
		{"json filters", CreateFilterMiddleware(cfg)},
		{"form filters", CreateFormFilterMiddleware(cfg)},
	}

	for _, tc := range requests {
		for _, m := range middlewares {
			t.Run(tc.name+", "+m.name, func(t *testing.T) {
				r := httptest.NewRequest(tc.method, tc.path+"?"+tc.query, nil)
				for k, v := range tc.headers {
					r.Header.Set(k, v)
				}
				reached, gotBody, gotQuery = false, "", ""
				gotContentLength, gotContentLengthHeader = -1, ""
				rec := httptest.NewRecorder()
				m.mw(final).ServeHTTP(rec, r)

				if !reached || rec.Code != http.StatusOK {
					t.Errorf("request did not reach the next handler: reached=%v status=%d",
						reached, rec.Code)
				}
				if gotBody != "" {
					t.Errorf("body = %q, want it passed through empty", gotBody)
				}
				if gotQuery != tc.query {
					t.Errorf("query = %q, want it passed through as %q", gotQuery, tc.query)
				}
				if gotContentLength != 0 {
					t.Errorf("ContentLength = %d, want 0", gotContentLength)
				}
				if gotContentLengthHeader != "" {
					t.Errorf("Content-Length header = %q, want it unset", gotContentLengthHeader)
				}
			})
		}
	}
}

// A POST with a JSON body is still rewritten.
func TestServer_FilterMiddleware_RewritesPostJSON(t *testing.T) {
	cfg := config.Config{Models: map[string]config.ModelConfig{
		"whisper": {UseModelName: "whisper-large-v3"},
	}}

	var gotBody string
	final := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			return
		}
		gotBody = string(body)
	})

	r := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions",
		bytes.NewReader([]byte(`{"model":"whisper"}`)))
	r.Header.Set("Content-Type", "application/json")
	CreateFilterMiddleware(cfg)(final).ServeHTTP(httptest.NewRecorder(), r)

	if got := gjson.GetBytes([]byte(gotBody), "model").String(); got != "whisper-large-v3" {
		t.Errorf("model = %q, want whisper-large-v3 (body %q)", got, gotBody)
	}
}

func TestServer_RewrittenUploadLength(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || gjson.GetBytes(body, "model").String() != "real" {
			t.Errorf("unexpected upload %q, err=%v", body, err)
		}
		if r.URL.Query().Has("trailer") {
			if r.Trailer.Get("X-Trace") != "complete" {
				t.Error("lost request trailer")
			}
		} else if len(r.TransferEncoding) != 0 || r.ContentLength != int64(len(body)) {
			t.Errorf("transfer=%v length=%d, want %d", r.TransferEncoding, r.ContentLength, len(body))
			w.WriteHeader(http.StatusLengthRequired)
		}
	}))
	defer backend.Close()
	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Models: map[string]config.ModelConfig{"m": {UseModelName: "real"}}}
	proxy := httptest.NewServer(CreateFilterMiddleware(cfg)(httputil.NewSingleHostReverseProxy(target)))
	defer proxy.Close()
	for _, suffix := range []string{"", "?trailer"} {
		body := io.NopCloser(bytes.NewBufferString(`{"model":"m"}`))
		req, err := http.NewRequest(http.MethodPost, proxy.URL+"/v1/completions"+suffix, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if suffix != "" {
			req.Trailer = http.Header{"X-Trace": {"complete"}}
		}
		resp, err := proxy.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("status=%d", resp.StatusCode)
		}
	}
}

func TestServer_FilterMiddleware_ReusesUnchangedJSON(t *testing.T) {
	model := config.ModelConfig{}
	model.Filters.SetParamsByID = map[string]map[string]any{"override": {"temperature": 0.3}}
	cfg := config.Config{Models: map[string]config.ModelConfig{"plain": model, "override": model}}
	for _, test := range []struct {
		name, model string
		chunked     bool
	}{
		{"unchanged", "plain", false},
		{"chunked", "plain", true},
		{"matching override", "override", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := []byte(`{"model":"` + test.model + `","prompt":"hello"}`)
			r := httptest.NewRequest(http.MethodPost, "/v1/completions", bytes.NewReader(input))
			r.Header.Set("Content-Type", "application/json")
			if test.chunked {
				r.ContentLength = -1
				r.TransferEncoding = []string{"chunked"}
				r.Header.Set("Transfer-Encoding", "chunked")
			}
			if _, err := swaputil.FetchContext(r, cfg); err != nil {
				t.Fatal(err)
			}
			buffered := r.Body
			var called bool
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				if test.model == "plain" && !test.chunked && r.Body != buffered {
					t.Error("copied a body with no applicable filter")
				}
				b, err := io.ReadAll(r.Body)
				if err != nil || r.ContentLength != int64(len(b)) || r.Header.Get("Transfer-Encoding") != "" ||
					r.Header.Get("Content-Length") != strconv.Itoa(len(b)) {
					t.Fatalf("length=%d, bytes=%d, err=%v", r.ContentLength, len(b), err)
				}
				if test.model == "override" {
					if gjson.GetBytes(b, "temperature").Float() != 0.3 {
						t.Errorf("missing override: %s", b)
					}
				} else if !bytes.Equal(input, b) {
					t.Errorf("unexpected body: %s", b)
				}
			})
			CreateFilterMiddleware(cfg)(next).ServeHTTP(httptest.NewRecorder(), r)
			if !called {
				t.Fatal("request not forwarded")
			}
		})
	}
}
