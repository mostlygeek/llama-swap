package sqlite

import (
	"context"
	"path/filepath"
	"testing"
)

type keyValueTestValue struct {
	Paused bool            `json:"paused"`
	Models map[string]bool `json:"models"`
}

func TestStore_KeyValueRoundTripAndPersistence(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "activity.db")
	st, err := New(path, "")
	if err != nil {
		t.Fatal(err)
	}

	var missing keyValueTestValue
	if found, err := st.KeyValue().Get(ctx, "missing", &missing); err != nil || found {
		t.Fatalf("missing Get found=%v err=%v", found, err)
	}
	want := keyValueTestValue{Paused: true, Models: map[string]bool{"m1": true}}
	if err := st.KeyValue().Set(ctx, "pause", want); err != nil {
		t.Fatal(err)
	}
	var got keyValueTestValue
	if found, err := st.KeyValue().Get(ctx, "pause", &got); err != nil || !found {
		t.Fatalf("Get found=%v err=%v", found, err)
	}
	if got.Paused != want.Paused || got.Models["m1"] != true {
		t.Fatalf("Get = %+v, want %+v", got, want)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st, err = New(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	got = keyValueTestValue{}
	if found, err := st.KeyValue().Get(ctx, "pause", &got); err != nil || !found {
		t.Fatalf("reopened Get found=%v err=%v", found, err)
	}
	if !got.Paused || !got.Models["m1"] {
		t.Fatalf("reopened Get = %+v", got)
	}
	if err := st.KeyValue().Delete(ctx, "pause"); err != nil {
		t.Fatal(err)
	}
	if found, err := st.KeyValue().Get(ctx, "pause", &got); err != nil || found {
		t.Fatalf("deleted Get found=%v err=%v", found, err)
	}
}
