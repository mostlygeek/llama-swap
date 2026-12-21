package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/store"
)

func TestStore_ActivityDiagnostics(t *testing.T) {
	ctx := context.Background()
	st, err := New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rowTime := time.Unix(7200, 0)
	entries := []store.ActivityLogEntry{
		{
			Timestamp: rowTime, Model: "m", Route: "peer", PeerID: "remote", Task: "chat", RespStatusCode: 200, DurationMs: 100,
			Tokens: store.TokenMetrics{
				InputTokens: 2000, CachedTokens: 1000, OutputTokens: 20, ReasoningTokens: 0,
				DraftTokens: 10, DraftAccTokens: 8, PromptPerSecond: 100, TokensPerSecond: 20,
			},
		},
		{
			Timestamp: rowTime, Model: "remote/m", Route: "peer", PeerID: "remote", Task: "chat", RespStatusCode: 200, DurationMs: 300,
			Tokens: store.TokenMetrics{
				InputTokens: 4000, CachedTokens: 3000, OutputTokens: 80, ReasoningTokens: 40,
				DraftTokens: 30, DraftAccTokens: 12, PromptPerSecond: 300, TokensPerSecond: 40,
			},
		},
		{
			Timestamp: rowTime, Model: "m", Route: "peer", PeerID: "remote", Task: "chat", RespStatusCode: 429, DurationMs: 500,
			Tokens: store.TokenMetrics{
				InputTokens: 400, CachedTokens: -1, OutputTokens: 200, ReasoningTokens: -1,
				DraftTokens: 100, DraftAccTokens: -1, PromptPerSecond: 1000, TokensPerSecond: 200,
			},
		},
		{
			Timestamp: rowTime, Model: "m", Route: "local", Task: "embedding", RespStatusCode: 500, DurationMs: 900,
		},
	}
	for _, entry := range entries {
		if _, err := st.Activity().Insert(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}

	data, err := st.Activity().Diagnostics(ctx, store.ActivityFilter{
		Start: rowTime, End: rowTime.Add(time.Hour), ModelScope: []string{"remote/m"},
	}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(data.Models) != 1 || data.Models[0].Model != "remote/m" {
		t.Fatalf("models = %+v", data.Models)
	}

	want := store.ActivityDiagnosticValues{
		Cache:     store.ActivityTokenRatio{Numerator: 4000, Denominator: 6000},
		Draft:     store.ActivityTokenRatio{Numerator: 20, Denominator: 40},
		Reasoning: store.ActivityTokenRatio{Numerator: 40, Denominator: 100},
	}
	for _, sample := range []store.ActivityDiagnosticValues{
		data.Buckets[0].ActivityDiagnosticValues, data.Models[0].ActivityDiagnosticValues,
	} {
		if sample.Latency == nil || *sample.Latency != (store.ActivityLatency{Samples: 3, P50MS: 300, P95MS: 480}) {
			t.Fatalf("latency = %+v", sample.Latency)
		}
		sample.Latency = nil
		if sample != want {
			t.Fatalf("ratios = %+v, want %+v", sample, want)
		}
	}
	if data.Buckets[1].Latency != nil || data.Buckets[1].Cache.Denominator != 0 {
		t.Fatalf("empty bucket = %+v", data.Buckets[1])
	}
	if first := data.PromptSizes[0]; first.Prefill != (store.ActivitySpeed{Samples: 2, P10: 120, P50: 200, P90: 280}) ||
		first.Decode != (store.ActivitySpeed{Samples: 2, P10: 22, P50: 30, P90: 38}) {
		t.Fatalf("first prompt size = %+v", first)
	}
	for _, group := range []store.ActivityStatusGroup{data.Routes[0], data.Tasks[0]} {
		if group.Requests != 3 || group.Errors[429] != 1 || len(group.Errors) != 1 {
			t.Fatalf("error breakdown = %+v", group)
		}
	}
}
