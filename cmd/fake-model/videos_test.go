package main

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func newVideoMux(duration time.Duration, fail bool) *http.ServeMux {
	ready := make(chan struct{})
	close(ready)
	mux := http.NewServeMux()
	newVideoStore(duration, fail).register(mux, ready)
	return mux
}

func call(mux http.Handler, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	return w
}

// assertLikeCapture checks that got has only fields the real server sent, with
// the same JSON types.
func assertLikeCapture(t *testing.T, fixture string, got []byte) {
	t.Helper()
	raw, err := os.ReadFile("testdata/videos/" + fixture)
	require.NoError(t, err)
	var want, have map[string]any
	require.NoError(t, json.Unmarshal(raw, &want))
	require.NoError(t, json.Unmarshal(got, &have))
	for key, value := range have {
		if assert.Contains(t, want, key, fixture) {
			assert.IsType(t, want[key], value, "%s: %s", fixture, key)
		}
	}
}

func TestFakeModel_VideoLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mux := newVideoMux(10*time.Second, false)

		created := call(mux, "POST", "/v1/videos", `{"model":"m","prompt":"a red ball","seconds":"1","size":"64x64"}`)
		require.Equal(t, http.StatusOK, created.Code)
		assertLikeCapture(t, "create.json", created.Body.Bytes())
		assert.Equal(t, videoQueued, gjson.Get(created.Body.String(), "status").String())
		path := "/v1/videos/" + gjson.Get(created.Body.String(), "id").String()

		time.Sleep(5 * time.Second)
		synctest.Wait()
		running := call(mux, "GET", path, "")
		assertLikeCapture(t, "in_progress.json", running.Body.Bytes())
		assert.Equal(t, videoInProgress, gjson.Get(running.Body.String(), "status").String())
		assert.EqualValues(t, 50, gjson.Get(running.Body.String(), "progress").Int())

		early := call(mux, "GET", path+"/content", "")
		assert.Equal(t, http.StatusBadRequest, early.Code)
		assertLikeCapture(t, "content_not_ready.json", early.Body.Bytes())

		time.Sleep(6 * time.Second)
		synctest.Wait()
		done := call(mux, "GET", path, "")
		assertLikeCapture(t, "completed.json", done.Body.Bytes())
		assert.Equal(t, videoCompleted, gjson.Get(done.Body.String(), "status").String())

		content := call(mux, "GET", path+"/content", "")
		assert.Equal(t, "video/mp4", content.Header().Get("Content-Type"))
		assert.Equal(t, videoContent, content.Body.Bytes())

		deleted := call(mux, "DELETE", path, "")
		assertLikeCapture(t, "deleted.json", deleted.Body.Bytes())
		missing := call(mux, "GET", path, "")
		assert.Equal(t, http.StatusNotFound, missing.Code)
		assertLikeCapture(t, "not_found.json", missing.Body.Bytes())
	})
}

func TestFakeModel_VideoQueueAndCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mux := newVideoMux(10*time.Second, false)
		id := func() string {
			w := call(mux, "POST", "/v1/videos", `{"prompt":"p"}`)
			synctest.Wait()
			return gjson.Get(w.Body.String(), "id").String()
		}
		status := func(id string) string {
			return gjson.Get(call(mux, "GET", "/v1/videos/"+id, "").Body.String(), "status").String()
		}
		first, second := id(), id()
		assert.Equal(t, videoInProgress, status(first))
		assert.Equal(t, videoQueued, status(second))
		assert.EqualValues(t, 2, gjson.Get(call(mux, "GET", "/v1/videos", "").Body.String(), "data.#").Int())

		call(mux, "DELETE", "/v1/videos/"+first, "")
		synctest.Wait()
		assert.Equal(t, videoInProgress, status(second), "cancelling makes room for the next job")
		time.Sleep(11 * time.Second)
	})
}

func TestFakeModel_VideoFail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mux := newVideoMux(time.Second, true)
		w := call(mux, "POST", "/v1/videos", `{"prompt":"p"}`)
		time.Sleep(2 * time.Second)
		got := call(mux, "GET", "/v1/videos/"+gjson.Get(w.Body.String(), "id").String(), "").Body.String()
		assert.Equal(t, videoFailed, gjson.Get(got, "status").String())
		assert.NotEmpty(t, gjson.Get(got, "error.message").String())
	})
}

func TestFakeModel_VideoRequestBody(t *testing.T) {
	mux := newVideoMux(0, false)
	missing := call(mux, "POST", "/v1/videos", `{"model":"m"}`)
	assert.Equal(t, http.StatusBadRequest, missing.Code)
	assertLikeCapture(t, "missing_prompt.json", missing.Body.Bytes())

	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	require.NoError(t, form.WriteField("prompt", "from a form"))
	require.NoError(t, form.Close())
	r := httptest.NewRequest("POST", "/v1/videos", &body)
	r.Header.Set("Content-Type", form.FormDataContentType())
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	assert.Equal(t, "from a form", gjson.Get(w.Body.String(), "prompt").String())
}
