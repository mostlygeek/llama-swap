package main

import (
	"encoding/base64"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func newSdcppMux(duration time.Duration, fail bool) *http.ServeMux {
	ready := make(chan struct{})
	close(ready)
	mux := http.NewServeMux()
	newSdcppStore(duration, fail).register(mux, ready)
	return mux
}

func createSdcpp(t *testing.T, mux http.Handler, body string) (path string) {
	t.Helper()
	w := call(mux, "POST", "/sdcpp/v1/vid_gen", body)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	synctest.Wait()
	return gjson.Get(w.Body.String(), "poll_url").String()
}

func TestFakeModel_SdcppLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mux := newSdcppMux(10*time.Second, false)
		path := createSdcpp(t, mux, `{"prompt":"p","preview":"proj","video_frames":22,"sample_params":{"sample_steps":9}}`)
		queued := createSdcpp(t, mux, `{"prompt":"p"}`)
		get := func(path, field string) gjson.Result {
			return gjson.Get(call(mux, "GET", path, "").Body.String(), field)
		}
		assert.Equal(t, "queued", get(queued, "status").String())

		time.Sleep(5 * time.Second)
		assert.Equal(t, "generating", get(path, "status").String())
		assert.Equal(t, "sampling", get(path, "progress.stage").String())
		assert.EqualValues(t, 5, get(path, "progress.completed").Int())
		assert.EqualValues(t, 9, get(path, "progress.total").Int())
		preview, err := base64.StdEncoding.DecodeString(get(path, "preview.b64_json").String())
		require.NoError(t, err)
		assert.Equal(t, "image/png", http.DetectContentType(preview))

		time.Sleep(4500 * time.Millisecond)
		assert.Equal(t, "vae_decode", get(path, "progress.stage").String())
		time.Sleep(time.Second)
		synctest.Wait()
		assert.Equal(t, "completed", get(path, "status").String())
		assert.Equal(t, base64.StdEncoding.EncodeToString(videoContent), get(path, "result.b64_json").String())
		assert.EqualValues(t, 22, get(path, "result.frame_count").Int())

		w := call(mux, "POST", queued+"/cancel", "")
		assert.True(t, gjson.Get(w.Body.String(), "cancel_requested").Bool())
		synctest.Wait()
		assert.Equal(t, "cancelled", get(queued, "status").String())
		assert.Equal(t, http.StatusOK, call(mux, "POST", path+"/cancel", "").Code)
		assert.Equal(t, "completed", get(path, "status").String())
	})
}

func TestFakeModel_SdcppFail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mux := newSdcppMux(time.Second, true)
		path := createSdcpp(t, mux, `{"prompt":"p"}`)
		time.Sleep(2 * time.Second)
		got := call(mux, "GET", path, "").Body.String()
		assert.Equal(t, "failed", gjson.Get(got, "status").String())
		assert.Equal(t, "generation_failed", gjson.Get(got, "error.code").String())
	})
}

func TestFakeModel_SdcppRefuses(t *testing.T) {
	mux := newSdcppMux(0, false)
	for _, body := range []string{
		`{"model":"m","prompt":"p"}`, `{"output_format":"gif"}`, `{"preview":"x"}`, `{"video_frames":"5"}`, `[]`, `{`,
	} {
		assert.Equal(t, http.StatusBadRequest, call(mux, "POST", "/sdcpp/v1/vid_gen", body).Code, body)
	}
	assert.Equal(t, http.StatusNotFound, call(mux, "GET", "/sdcpp/v1/jobs/nope", "").Code)
	assert.True(t, gjson.Get(call(mux, "GET", "/sdcpp/v1/capabilities", "").Body.String(), "samplers.#").Int() > 0)
}

func TestFakeModel_ShortenJSON(t *testing.T) {
	long := base64.StdEncoding.EncodeToString(make([]byte, 300))
	got := shortenJSON([]byte(`{"prompt":"p","ref_images":["` + long + `"]}`))
	assert.Equal(t, `{"prompt":"p","ref_images":["`+long[:40]+`... (400 bytes)"]}`, got)
}

func TestFakeModel_SdcppImage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mux := newSdcppMux(time.Second, false)
		w := call(mux, "POST", "/sdcpp/v1/img_gen", `{"prompt":"a cat","batch_count":2,"output_format":"png"}`)
		require.Equal(t, http.StatusAccepted, w.Code)
		path := gjson.Get(w.Body.String(), "poll_url").String()
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		body := call(mux, "GET", path, "").Body.String()
		require.Equal(t, "img_gen", gjson.Get(body, "kind").String())
		require.Equal(t, "completed", gjson.Get(body, "status").String())
		require.Equal(t, int64(2), gjson.Get(body, "result.images.#").Int())
		require.Equal(t, int64(1), gjson.Get(body, "result.images.1.index").Int())
		b, err := base64.StdEncoding.DecodeString(gjson.Get(body, "result.images.1.b64_json").String())
		require.NoError(t, err)
		require.Equal(t, "image/png", http.DetectContentType(b))
	})
}
