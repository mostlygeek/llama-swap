package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestVLLMWrapper_Prepare(t *testing.T) {
	const (
		state   = "GET /is_sleeping"
		weights = "POST /wake_up?tags=weights"
		reload  = "POST /collective_rpc"
		kv      = "POST /wake_up?tags=kv_cache"
		health  = "GET /health"
		wake    = "POST /wake_up"
	)
	tests := []struct {
		name        string
		level       int
		sleepState  string
		failRequest string
		want        []string
		wantErr     bool
	}{
		{"level 1", 1, "", "", []string{health, wake, health}, false},
		{"level 1 already healthy", 1, "", wake, []string{health, wake, health}, false},
		{"level 2 asleep", 2, `{"is_sleeping":true}`, "", []string{state, weights, reload, kv, health}, false},
		{"level 2 awake", 2, `{"is_sleeping":false}`, "", []string{state, health}, false},
		{"sleep state unavailable", 2, "", state, []string{state}, true},
		{"sleep state missing", 2, `{}`, "", []string{state}, true},
		{"weights failed", 2, `{"is_sleeping":true}`, weights, []string{state, weights}, true},
		{"reload failed", 2, `{"is_sleeping":true}`, reload, []string{state, weights, reload}, true},
		{"KV cache failed", 2, `{"is_sleeping":true}`, kv, []string{state, weights, reload, kv}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var got []string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				req := r.Method + " " + r.URL.RequestURI()
				mu.Lock()
				got = append(got, req)
				mu.Unlock()
				if req == reload {
					var rpc map[string]string
					if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil || rpc["method"] != "reload_weights" {
						t.Errorf("expected reload_weights RPC, got %v (decode error: %v)", rpc, err)
					}
				}
				if req == tt.failRequest {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if req == state {
					io.WriteString(w, tt.sleepState)
				}
			}))
			err := prepareVLLM(ts.URL, "/health", tt.level, []string{"false"}, time.Second)
			ts.Close()
			if (err != nil) != tt.wantErr {
				t.Errorf("prepareVLLM() error = %v, want error = %t", err, tt.wantErr)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("requests = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWaitForHealthy(t *testing.T) {
	// Test successful health check
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("Unexpected path: %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"data":[]}`))
	}))
	defer ts.Close()

	if err := waitForHealthyWithPath(ts.URL, "/v1/models", 2*time.Second); err != nil {
		t.Fatalf("waitForHealthy failed: %v", err)
	}

	// Test timeout: server delays response longer than context timeout
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Delay 2 seconds
		time.Sleep(2 * time.Second)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"data":[]}`))
	}))
	defer ts2.Close()

	err := waitForHealthyWithPath(ts2.URL, "/v1/models", 1*time.Second)
	if err == nil {
		t.Errorf("waitForHealthy expected timeout error")
		return
	}
	if err != context.DeadlineExceeded {
		t.Errorf("waitForHealthy expected context deadline exceeded, got %v", err)
	}
}

func TestVLLMWrapper_SleepLevelQuery(t *testing.T) {
	for _, level := range []string{"1", "2"} {
		t.Run(level, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/sleep" || r.URL.Query().Get("level") != level {
					t.Errorf("got %s %s, want POST /sleep?level=%s", r.Method, r.URL.RequestURI(), level)
				}
			}))
			defer ts.Close()
			sleepCmd([]string{"--vllm-url", ts.URL, "--sleep-level", level})
		})
	}
}

// TestStartDaemon tests that startDaemon returns an error when the start command exits
// quickly and the daemon does not become healthy.
func TestStartDaemon(t *testing.T) {
	// Use a start command that exits immediately (true) and a health URL that will not respond.
	err := startDaemon([]string{"true"}, "http://127.0.0.1:12345/health", "/health", 10*time.Millisecond)
	if err == nil {
		t.Fatalf("startDaemon expected error but got nil")
	}
	if !strings.Contains(err.Error(), "daemon did not become healthy") {
		t.Errorf("error expected to contain 'daemon did not become healthy', got %v", err)
	}
}

// TestStartDaemonArgv verifies that multiple startArgs are passed as separate argv values.
func TestStartDaemonArgv(t *testing.T) {
	tmpDir := t.TempDir()
	argvFile := filepath.Join(tmpDir, "argv.txt")

	script := filepath.Join(tmpDir, "write-argv.sh")
	if err := os.WriteFile(script, []byte(
		"#!/bin/bash\nprintf '%s\n' \"$@\" > \""+argvFile+"\"\nexit 0\n",
	), 0755); err != nil {
		t.Fatalf("write helper script: %v", err)
	}

	offline := httptest.NewServer(http.NotFoundHandler())
	offline.Close()
	err := prepareVLLM(offline.URL, "/health", 2, []string{script, "arg1", "arg2", "arg3"}, 100*time.Millisecond)
	if err == nil {
		t.Fatal("expected error (health check fails)")
	}

	content, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatalf("read argv file: %v", err)
	}
	got := strings.Split(strings.TrimSpace(string(content)), "\n")
	want := []string{"arg1", "arg2", "arg3"}
	if len(got) != len(want) {
		t.Fatalf("argv length: got %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("argv[%d]: got %q, want %q", i, got[i], want[i])
		}
	}
}
