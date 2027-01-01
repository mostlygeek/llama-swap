package sqlite

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/store"
)

type activityDiagnosticSample struct {
	input, cache, output, reasoning, drafted, accepted int64
	duration                                           float64
}

type activityDiagnosticTotals struct {
	store.ActivityDiagnosticValues
	durations []float64
}

func (a *activityDiagnosticTotals) add(s activityDiagnosticSample) {
	addRatio := func(ratio *store.ActivityTokenRatio, part, total int64) {
		if total > 0 && part >= 0 && part <= total {
			ratio.Numerator += part
			ratio.Denominator += total
		}
	}
	addRatio(&a.Cache, s.cache, s.input)
	addRatio(&a.Draft, s.accepted, s.drafted)
	addRatio(&a.Reasoning, s.reasoning, s.output)
	if s.duration > 0 {
		a.durations = append(a.durations, s.duration)
	}
}

func (a *activityDiagnosticTotals) values() store.ActivityDiagnosticValues {
	a.Latency = store.SummarizeActivityLatency(a.durations)
	return a.ActivityDiagnosticValues
}

func (r *activityRepository) Diagnostics(ctx context.Context, filter store.ActivityFilter, bucket time.Duration) (store.ActivityDiagnostics, error) {
	seconds := int64(bucket / time.Second)
	start, end := filter.Start.Unix(), filter.End.Unix()
	if seconds < 1 || filter.Start.IsZero() || filter.End.IsZero() || end < start {
		return store.ActivityDiagnostics{}, fmt.Errorf("invalid activity diagnostics window")
	}
	starts := activityBucketStarts(start, end, seconds, filter.BucketZone)
	totals := make([]activityDiagnosticTotals, len(starts))
	byModel := make(map[string]*activityDiagnosticTotals)
	routes := make(map[string]*store.ActivityStatusGroup)
	tasks := make(map[string]*store.ActivityStatusGroup)
	sizes := []store.ActivityPromptSize{
		{MinTokens: 0}, {MinTokens: 1024}, {MinTokens: 4096}, {MinTokens: 16384}, {MinTokens: 65536},
	}
	speeds := make([]struct{ prefill, decode []float64 }, len(sizes))

	where, args := activityWhere(filter)
	rows, err := r.read.QueryContext(ctx, `
		SELECT ts_created, (`+activityModelID+`), route, peer_id, task, resp_status_code,
		       input_tokens, cache_tokens, output_tokens, reasoning_tokens, draft_tokens,
		       draft_acc_tokens, duration_ms, prompt_per_second, tokens_per_second
		FROM activity`+where, args...)
	if err != nil {
		return store.ActivityDiagnostics{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var sample activityDiagnosticSample
		var timestamp int64
		var model, route, peer, task string
		var status int
		var prefill, decode float64
		if err := rows.Scan(&timestamp, &model, &route, &peer, &task, &status,
			&sample.input, &sample.cache, &sample.output, &sample.reasoning, &sample.drafted,
			&sample.accepted, &sample.duration, &prefill, &decode); err != nil {
			return store.ActivityDiagnostics{}, err
		}
		totals[activityBucketIndex(starts, timestamp)].add(sample)
		modelTotals := byModel[model]
		if modelTotals == nil {
			modelTotals = &activityDiagnosticTotals{}
			byModel[model] = modelTotals
		}
		modelTotals.add(sample)

		if sample.input > 0 && sample.cache >= 0 && sample.cache <= sample.input {
			uncached := sample.input - sample.cache
			for i := len(sizes) - 1; i >= 0; i-- {
				if uncached >= sizes[i].MinTokens {
					if prefill > 0 {
						speeds[i].prefill = append(speeds[i].prefill, prefill)
					}
					if decode > 0 {
						speeds[i].decode = append(speeds[i].decode, decode)
					}
					break
				}
			}
		}

		if peer != "" {
			route = "Peer · " + peer
		} else if route == "local" {
			route = "Local"
		} else if route == "peer" {
			route = "Peer"
		}
		addActivityStatus(routes, route, status)
		addActivityStatus(tasks, strings.TrimSpace(task), status)
	}
	if err := rows.Err(); err != nil {
		return store.ActivityDiagnostics{}, err
	}
	for i := range sizes {
		sizes[i].Prefill = store.SummarizeActivitySpeed(speeds[i].prefill)
		sizes[i].Decode = store.SummarizeActivitySpeed(speeds[i].decode)
	}

	result := store.ActivityDiagnostics{
		Start: start, End: end, BucketSeconds: seconds, PromptSizes: sizes,
		Buckets: make([]store.ActivityDiagnosticBucket, len(totals)),
		Models:  make([]store.ActivityModelDiagnostics, 0, len(byModel)),
		Routes:  sortedActivityStatuses(routes), Tasks: sortedActivityStatuses(tasks),
	}
	for i := range totals {
		result.Buckets[i] = store.ActivityDiagnosticBucket{
			Start: starts[i], ActivityDiagnosticValues: totals[i].values(),
		}
	}
	for model, aggregate := range byModel {
		result.Models = append(result.Models, store.ActivityModelDiagnostics{Model: model, ActivityDiagnosticValues: aggregate.values()})
	}
	slices.SortFunc(result.Models, func(a, b store.ActivityModelDiagnostics) int { return strings.Compare(a.Model, b.Model) })
	if result.RecordedTasks, err = r.activityRecordedTasks(ctx, filter.ModelScope); err != nil {
		return store.ActivityDiagnostics{}, err
	}
	result.RecordedModels, err = r.activityRecordedModels(ctx)
	return result, err
}

func addActivityStatus(groups map[string]*store.ActivityStatusGroup, label string, status int) {
	if label == "" {
		label = "Unknown"
	}
	group := groups[label]
	if group == nil {
		group = &store.ActivityStatusGroup{Label: label, Errors: make(map[int]int64)}
		groups[label] = group
	}
	group.Requests++
	if status >= 400 {
		group.Errors[status]++
	}
}

func sortedActivityStatuses(groups map[string]*store.ActivityStatusGroup) []store.ActivityStatusGroup {
	out := make([]store.ActivityStatusGroup, 0, len(groups))
	for _, group := range groups {
		out = append(out, *group)
	}
	slices.SortFunc(out, func(a, b store.ActivityStatusGroup) int { return strings.Compare(a.Label, b.Label) })
	return out
}
