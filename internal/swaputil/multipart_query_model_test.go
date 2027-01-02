package swaputil

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReplaceRequestModel_MultipartModelInQuery(t *testing.T) {
	for _, tc := range []struct {
		name      string
		bodyModel *string
	}{
		{name: "query only"},
		{name: "empty body field", bodyModel: ptrTo("")},
		{name: "separate body field", bodyModel: ptrTo("public")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			if tc.bodyModel != nil {
				if err := writer.WriteField("model", *tc.bodyModel); err != nil {
					t.Fatal(err)
				}
			}
			file, err := writer.CreateFormFile("file", "audio.wav")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.Write([]byte("RIFFdata")); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}

			r := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions?model=public&language=en", &body)
			r.Header.Set("Content-Type", writer.FormDataContentType())
			initial, err := ExtractModel(r)
			if err != nil || initial != "public" {
				t.Fatalf("initial model = %q, err = %v; want public", initial, err)
			}

			const target = "author/target model"
			updated, err := ReplaceRequestModel(r, initial, target)
			if err != nil {
				t.Fatalf("ReplaceRequestModel: %v", err)
			}
			got, err := ExtractModel(updated)
			if err != nil {
				t.Fatalf("ExtractModel: %v", err)
			}
			if got != target {
				t.Fatalf("model after replace = %q, want %q", got, target)
			}
			if got := updated.URL.Query().Get("model"); got != target {
				t.Errorf("query model = %q, want %q", got, target)
			}
			if got := updated.URL.Query().Get("language"); got != "en" {
				t.Errorf("language = %q, want en", got)
			}

			rewritten, err := io.ReadAll(updated.Body)
			if err != nil {
				t.Fatal(err)
			}
			if updated.ContentLength != int64(len(rewritten)) {
				t.Errorf("ContentLength = %d, want %d", updated.ContentLength, len(rewritten))
			}
			updated.Body = io.NopCloser(bytes.NewReader(rewritten))
			if err := updated.ParseMultipartForm(MaxMultiPartSize); err != nil {
				t.Fatal(err)
			}
			defer updated.MultipartForm.RemoveAll()
			wantBody := ""
			if tc.bodyModel != nil {
				wantBody = target
			}
			if got := updated.PostForm.Get("model"); got != wantBody {
				t.Errorf("multipart model = %q, want %q", got, wantBody)
			}
			uploaded, _, err := updated.FormFile("file")
			if err != nil {
				t.Fatal(err)
			}
			defer uploaded.Close()
			content, err := io.ReadAll(uploaded)
			if err != nil {
				t.Fatal(err)
			}
			if string(content) != "RIFFdata" {
				t.Errorf("file = %q, want RIFFdata", content)
			}
		})
	}
}

func ptrTo(s string) *string { return &s }
