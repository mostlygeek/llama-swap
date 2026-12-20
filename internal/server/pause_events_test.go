package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/lock"
	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// heldRepo holds its first read open after taking the value, so a change can
// be made while that value is still on its way to the client.
type heldRepo struct {
	store.KeyValueRepository
	gets    atomic.Int32
	held    chan struct{}
	release chan struct{}
	third   chan struct{}
}

func (r *heldRepo) Get(ctx context.Context, key string, value any) (bool, error) {
	found, err := r.KeyValueRepository.Get(ctx, key, value)
	switch r.gets.Add(1) {
	case 1:
		close(r.held)
		<-r.release
	case 3:
		close(r.third)
	}
	return found, err
}

// TestServer_APIEvents_PauseStateNotOvertaken checks a lock set while the
// initial payload is being built is the last state the client receives.
func TestServer_APIEvents_PauseStateNotOvertaken(t *testing.T) {
	s, _ := newModelPauseTestServer(t)
	repo := &heldRepo{
		KeyValueRepository: s.store.KeyValue(),
		held:               make(chan struct{}),
		release:            make(chan struct{}),
		third:              make(chan struct{}),
	}
	s.locks = lock.New(repo)

	srv := httptest.NewServer(s)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/events", nil)
	require.NoError(t, err)

	go func() {
		<-repo.held
		assert.NoError(t, s.locks.Lock("m1", func() {}))
		// The third read is the event's. It only happens before the release
		// when the event can overtake the initial payload.
		select {
		case <-repo.third:
			time.Sleep(50 * time.Millisecond)
		case <-time.After(200 * time.Millisecond):
		}
		close(repo.release)
	}()

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	var states []lock.Snapshot
	scanner := bufio.NewScanner(resp.Body)
	for len(states) < 2 && scanner.Scan() {
		data, ok := strings.CutPrefix(scanner.Text(), "data:")
		if !ok {
			continue
		}
		var msg messageEnvelope
		require.NoError(t, json.Unmarshal([]byte(data), &msg))
		if msg.Type != msgTypePause {
			continue
		}
		var state lock.Snapshot
		require.NoError(t, json.Unmarshal([]byte(msg.Data), &state))
		states = append(states, state)
	}
	require.Len(t, states, 2)
	assert.Empty(t, states[0].Models)
	assert.Equal(t, map[string]bool{"m1": true}, states[1].Models)
}
