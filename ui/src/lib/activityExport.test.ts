import { describe, it, expect } from "vitest";
import type { ActivityLogEntry } from "./types";
import { formatAbsoluteTime } from "./format";
import {
  activityCellText,
  buildActivityMarkdown,
  formatDrafted,
  summarizeActivity,
  summaryMarkdown,
  toMarkdownTable,
} from "./activityExport";

function entry(overrides: Partial<ActivityLogEntry> = {}): ActivityLogEntry {
  return {
    id: 1,
    src: "ip:127.0.0.1:1234",
    timestamp: new Date(2026, 5, 25, 12, 34, 56).toISOString(),
    model: "qwen3",
    req_path: "/v1/chat/completions",
    resp_content_type: "application/json",
    resp_status_code: 200,
    duration_ms: 1000,
    has_capture: false,
    ...overrides,
    tokens: {
      cache_tokens: 0,
      draft_tokens: 0,
      draft_acc_tokens: 0,
      draft_rounds: -1,
      draft_mean_length: -1,
      draft_acc_mean_length: -1,
      input_tokens: 0,
      output_tokens: 0,
      prompt_ms: -1,
      decode_ms: -1,
      queue_ms: -1,
      cache_restore_ms: -1,
      prompt_per_second: -1,
      tokens_per_second: -1,
      ...(overrides.tokens ?? {}),
    },
  };
}

describe("formatDrafted", () => {
  it("reports the acceptance rate", () => {
    expect(formatDrafted(10, 7)).toBe("70.0% (7/10)");
  });

  it("renders a dash when nothing was drafted", () => {
    expect(formatDrafted(0, 0)).toBe("-");
  });
});

describe("activity source export", () => {
  it("renders the trusted source column", () => {
    expect(activityCellText(entry({ src: "tc:nodekey:abc" }), "src")).toBe("tc:nodekey:abc");
    expect(activityCellText(entry({ src: "" }), "src")).toBe("-");
  });
});

describe("summarizeActivity", () => {
  it("does not subtract unreported counters from other requests", () => {
    const known = entry();
    Object.assign(known.tokens, {
      cache_tokens: 3, input_tokens: 8, output_tokens: 5, draft_tokens: 4, draft_acc_tokens: 2,
    });
    const unknown = entry();
    Object.assign(unknown.tokens, {
      cache_tokens: -1, input_tokens: -1, output_tokens: -1, draft_tokens: -1, draft_acc_tokens: -1,
    });
    expect(summarizeActivity([known, unknown])).toMatchObject({
      cacheTokens: 3, inputTokens: 8, outputTokens: 5, draftTokens: 4, draftAccTokens: 2,
    });
  });

  it("returns zeroed totals and unknown speeds for no rows", () => {
    expect(summarizeActivity([])).toEqual({
      durationMs: 0,
      cacheTokens: 0,
      inputTokens: 0,
      outputTokens: 0,
      draftTokens: 0,
      draftAccTokens: 0,
      draftRounds: 0,
      draftTokensWithRounds: 0,
      draftAccTokensWithRounds: 0,
      promptMs: -1,
      decodeMs: -1,
      queueMs: -1,
      cacheRestoreMs: -1,
      promptPerSecond: -1,
      tokensPerSecond: -1,
      startedAt: "",
      endedAt: "",
    });
  });

  it("tracks the oldest and newest row regardless of their order", () => {
    const oldest = new Date(2026, 7, 16, 9, 0, 0).toISOString();
    const newest = new Date(2026, 7, 16, 9, 45, 0).toISOString();
    const summary = summarizeActivity([
      entry({ timestamp: new Date(2026, 7, 16, 9, 30, 0).toISOString() }),
      entry({ timestamp: newest }),
      entry({ timestamp: oldest }),
    ]);

    expect(summary.startedAt).toBe(oldest);
    expect(summary.endedAt).toBe(newest);
  });

  it("sums token counts and durations", () => {
    const summary = summarizeActivity([
      entry({
        duration_ms: 1500,
        tokens: {
          cache_tokens: 100,
          draft_tokens: 10,
          draft_acc_tokens: 6,
          draft_rounds: 4,
          draft_mean_length: -1,
          draft_acc_mean_length: -1,
          input_tokens: 200,
          output_tokens: 50,
          prompt_ms: 2500,
          decode_ms: 1200,
          queue_ms: 59,
          cache_restore_ms: 55,
          prompt_per_second: 100,
          tokens_per_second: 25,
        },
      }),
      entry({
        duration_ms: 2500,
        tokens: {
          cache_tokens: 20,
          draft_tokens: 30,
          draft_acc_tokens: 12,
          draft_rounds: -1,
          draft_mean_length: -1,
          draft_acc_mean_length: -1,
          input_tokens: 300,
          output_tokens: 150,
          prompt_ms: -1,
          decode_ms: -1,
          queue_ms: -1,
          cache_restore_ms: -1,
          prompt_per_second: 300,
          tokens_per_second: 75,
        },
      }),
    ]);

    expect(summary.durationMs).toBe(4000);
    expect(summary.cacheTokens).toBe(120);
    expect(summary.inputTokens).toBe(500);
    expect(summary.outputTokens).toBe(200);
    expect(summary.draftTokens).toBe(40);
    expect(summary.draftAccTokens).toBe(18);
    // Only the first row reported rounds (4); the second (-1) adds nothing.
    expect(summary.draftRounds).toBe(4);
    // Token totals for the per-round ratios also exclude the row without rounds.
    expect(summary.draftTokensWithRounds).toBe(10);
    expect(summary.draftAccTokensWithRounds).toBe(6);
    expect(summary.promptMs).toBe(2500);
    expect(summary.decodeMs).toBe(1200);
    expect(summary.queueMs).toBe(59);
    expect(summary.cacheRestoreMs).toBe(55);
  });

  it("weights average speeds by tokens rather than by request", () => {
    // 200 tokens in 2s + 300 tokens in 1s => 500 tokens in 3s.
    const summary = summarizeActivity([
      entry({
        tokens: {
          cache_tokens: 0,
          draft_tokens: 0,
          draft_acc_tokens: 0,
          draft_rounds: -1,
          draft_mean_length: -1,
          draft_acc_mean_length: -1,
          input_tokens: 200,
          output_tokens: 0,
          prompt_ms: -1,
          decode_ms: -1,
          queue_ms: -1,
          cache_restore_ms: -1,
          prompt_per_second: 100,
          tokens_per_second: -1,
        },
      }),
      entry({
        tokens: {
          cache_tokens: 0,
          draft_tokens: 0,
          draft_acc_tokens: 0,
          draft_rounds: -1,
          draft_mean_length: -1,
          draft_acc_mean_length: -1,
          input_tokens: 300,
          output_tokens: 0,
          prompt_ms: -1,
          decode_ms: -1,
          queue_ms: -1,
          cache_restore_ms: -1,
          prompt_per_second: 300,
          tokens_per_second: -1,
        },
      }),
    ]);

    expect(summary.promptPerSecond).toBeCloseTo(500 / 3, 6);
    // A plain per-request mean would have been 200.
    expect(summary.promptPerSecond).not.toBeCloseTo(200, 6);
    expect(summary.tokensPerSecond).toBe(-1);
  });

  it("weights the prompt speed by processed tokens, not cached ones", () => {
    // 1000 prompt tokens, 900 cached: 100 processed at 100 t/s => 1s.
    // 300 prompt tokens, none cached: 300 processed at 300 t/s => 1s.
    const summary = summarizeActivity([
      entry({
        tokens: {
          cache_tokens: 900,
          draft_tokens: 0,
          draft_acc_tokens: 0,
          draft_rounds: -1,
          draft_mean_length: -1,
          draft_acc_mean_length: -1,
          input_tokens: 1000,
          output_tokens: 0,
          prompt_ms: -1,
          decode_ms: -1,
          queue_ms: -1,
          cache_restore_ms: -1,
          prompt_per_second: 100,
          tokens_per_second: -1,
        },
      }),
      entry({
        tokens: {
          cache_tokens: -1,
          draft_tokens: 0,
          draft_acc_tokens: 0,
          draft_rounds: -1,
          draft_mean_length: -1,
          draft_acc_mean_length: -1,
          input_tokens: 300,
          output_tokens: 0,
          prompt_ms: -1,
          decode_ms: -1,
          queue_ms: -1,
          cache_restore_ms: -1,
          prompt_per_second: 300,
          tokens_per_second: -1,
        },
      }),
    ]);

    expect(summary.promptPerSecond).toBeCloseTo(200, 6);
  });

  it("keeps older rows whose cached count exceeds input_tokens", () => {
    // Before input_tokens included the cache, llama-server rows stored the
    // processed count there; such a row is weighted by input_tokens.
    const summary = summarizeActivity([
      entry({
        tokens: {
          cache_tokens: 5000,
          draft_tokens: 0,
          draft_acc_tokens: 0,
          draft_rounds: -1,
          draft_mean_length: -1,
          draft_acc_mean_length: -1,
          input_tokens: 200,
          output_tokens: 0,
          prompt_ms: -1,
          decode_ms: -1,
          queue_ms: -1,
          cache_restore_ms: -1,
          prompt_per_second: 100,
          tokens_per_second: -1,
        },
      }),
    ]);

    expect(summary.promptPerSecond).toBeCloseTo(100, 6);
  });

  it("leaves fully cached rows out of the prompt speed", () => {
    const summary = summarizeActivity([
      entry({
        tokens: {
          cache_tokens: 500,
          draft_tokens: 0,
          draft_acc_tokens: 0,
          draft_rounds: -1,
          draft_mean_length: -1,
          draft_acc_mean_length: -1,
          input_tokens: 500,
          output_tokens: 0,
          prompt_ms: -1,
          decode_ms: -1,
          queue_ms: -1,
          cache_restore_ms: -1,
          prompt_per_second: 999,
          tokens_per_second: -1,
        },
      }),
    ]);

    expect(summary.promptPerSecond).toBe(-1);
  });

  it("ignores rows with unreported speeds or no tokens", () => {
    const summary = summarizeActivity([
      entry({
        tokens: {
          cache_tokens: 0,
          draft_tokens: 0,
          draft_acc_tokens: 0,
          draft_rounds: -1,
          draft_mean_length: -1,
          draft_acc_mean_length: -1,
          input_tokens: 100,
          output_tokens: 40,
          prompt_ms: -1,
          decode_ms: -1,
          queue_ms: -1,
          cache_restore_ms: -1,
          prompt_per_second: -1,
          tokens_per_second: 20,
        },
      }),
      entry({
        tokens: {
          cache_tokens: 0,
          draft_tokens: 0,
          draft_acc_tokens: 0,
          draft_rounds: -1,
          draft_mean_length: -1,
          draft_acc_mean_length: -1,
          input_tokens: 0,
          output_tokens: 0,
          prompt_ms: -1,
          decode_ms: -1,
          queue_ms: -1,
          cache_restore_ms: -1,
          prompt_per_second: 999,
          tokens_per_second: 999,
        },
      }),
    ]);

    expect(summary.promptPerSecond).toBe(-1);
    expect(summary.tokensPerSecond).toBeCloseTo(20, 6);
  });
});

describe("activityCellText", () => {
  const row = entry({
    id: 42,
    model: "llama-3",
    task: "embedding",
    req_path: "/v1/embeddings",
    resp_status_code: 500,
    resp_content_type: "text/event-stream",
    duration_ms: 2500,
    metadata: { user: "bob", tier: "gold" },
    tokens: {
      cache_tokens: 1024,
      draft_tokens: 10,
      draft_acc_tokens: 5,
      draft_rounds: 4,
      draft_mean_length: -1,
      draft_acc_mean_length: -1,
      input_tokens: 2048,
      output_tokens: 512,
      prompt_ms: 7000,
      decode_ms: 9807,
      queue_ms: 18,
      cache_restore_ms: 55,
      prompt_per_second: 123.456,
      tokens_per_second: -1,
    },
  });

  it("renders each column as the table shows it", () => {
    expect(activityCellText(row, "id")).toBe("42");
    expect(activityCellText(row, "time")).toBe("2026-06-25 12:34:56");
    expect(activityCellText(row, "model")).toBe("llama-3");
    expect(activityCellText(row, "task")).toBe("embedding");
    expect(activityCellText(row, "req_path")).toBe("/v1/embeddings");
    expect(activityCellText(row, "resp_status_code")).toBe("500");
    expect(activityCellText(row, "resp_content_type")).toBe("text/event-stream");
    expect(activityCellText(row, "cached")).toBe((1024).toLocaleString());
    expect(activityCellText(row, "prompt")).toBe((2048).toLocaleString());
    expect(activityCellText(row, "generated")).toBe((512).toLocaleString());
    expect(activityCellText(row, "drafted")).toBe("50.0% (5/10)");
    expect(activityCellText(row, "draft_acc_per_round")).toBe("1.25");
    expect(activityCellText(row, "draft_per_round")).toBe("2.50");
    expect(activityCellText(row, "prompt_ms")).toBe("7.00s");
    expect(activityCellText(row, "decode_ms")).toBe("9.81s");
    expect(activityCellText(row, "queue_ms")).toBe("18ms");
    expect(activityCellText(row, "cache_restore_ms")).toBe("55ms");
    expect(activityCellText(row, "prompt_speed")).toBe("123.46 t/s");
    expect(activityCellText(row, "gen_speed")).toBe("unknown");
    expect(activityCellText(row, "mean_len")).toBe("-");
    expect(activityCellText(row, "duration")).toBe("2.50s");
    expect(activityCellText(row, "meta")).toBe("user=bob; tier=gold");
  });

  it("renders mean lengths the way the table shows them", () => {
    const measured = entry({
      tokens: {
        ...row.tokens,
        draft_mean_length: 3,
        draft_acc_mean_length: 1.75,
      },
    });
    expect(activityCellText(measured, "mean_len")).toBe("1.75");

    const zero = entry({
      tokens: { ...row.tokens, draft_acc_mean_length: 0 },
    });
    expect(activityCellText(zero, "mean_len")).toBe("0.00");
  });

  it("renders dashes for empty values", () => {
    const empty = entry({ req_path: "", resp_content_type: "", resp_status_code: 0 });
    expect(activityCellText(empty, "task")).toBe("-");
    expect(activityCellText(empty, "req_path")).toBe("-");
    expect(activityCellText(empty, "resp_content_type")).toBe("-");
    expect(activityCellText(empty, "resp_status_code")).toBe("-");
    expect(activityCellText(empty, "cached")).toBe("-");
    expect(activityCellText(empty, "drafted")).toBe("-");
    expect(activityCellText(empty, "draft_acc_per_round")).toBe("-");
    expect(activityCellText(empty, "draft_per_round")).toBe("-");
    expect(activityCellText(empty, "prompt_ms")).toBe("-");
    expect(activityCellText(empty, "decode_ms")).toBe("-");
    expect(activityCellText(empty, "queue_ms")).toBe("-");
    expect(activityCellText(empty, "cache_restore_ms")).toBe("-");
    expect(activityCellText(empty, "meta")).toBe("-");
  });

  it("returns an empty string for columns without a text form", () => {
    expect(activityCellText(row, "capture")).toBe("");
    expect(activityCellText(row, "nope")).toBe("");
  });
});

describe("toMarkdownTable", () => {
  it("renders columns in the given order", () => {
    const markdown = toMarkdownTable(
      [entry({ id: 7, duration_ms: 1000 })],
      [
        { id: "duration", label: "Duration" },
        { id: "id", label: "ID" },
      ]
    );

    expect(markdown).toBe(
      ["| Duration | ID |", "| --- | --- |", "| 1.00s | 7 |"].join("\n")
    );
  });

  it("escapes pipes and flattens line breaks", () => {
    const markdown = toMarkdownTable(
      [entry({ id: 1, metadata: { note: "a|b\nc" } })],
      [{ id: "meta", label: "Meta" }]
    );

    expect(markdown.split("\n")[2]).toBe("| note=a\\|b c |");
  });

  it("still emits a header when there are no rows", () => {
    expect(toMarkdownTable([], [{ id: "id", label: "ID" }])).toBe("| ID |\n| --- |");
  });

  it("returns an empty string when there are no columns", () => {
    expect(toMarkdownTable([entry()], [])).toBe("");
  });
});

describe("summaryMarkdown", () => {
  it("renders the totals as a two-column table", () => {
    const summary = summarizeActivity([
      entry({
        timestamp: new Date(2026, 7, 16, 9, 12, 3).toISOString(),
        duration_ms: 41900,
        tokens: {
          cache_tokens: 12480,
          draft_tokens: 240,
          draft_acc_tokens: 148,
          draft_rounds: 120,
          draft_mean_length: -1,
          draft_acc_mean_length: -1,
          input_tokens: 18158,
          output_tokens: 1904,
          prompt_ms: 7169.8,
          decode_ms: 9806.7,
          queue_ms: 1865.4,
          cache_restore_ms: 712.3,
          prompt_per_second: 412.3,
          tokens_per_second: 48.15,
        },
      }),
    ]);

    expect(summaryMarkdown(summary)).toBe(
      [
        "| Summary | |",
        "| --- | --- |",
        "| Range | 2026-08-16 09:12:03 → 2026-08-16 09:12:03 |",
        "| Duration | 41.90s |",
        `| Cached | ${(12480).toLocaleString()} |`,
        `| Prompt | ${(18158).toLocaleString()} (412.30 t/s) |`,
        `| Generated | ${(1904).toLocaleString()} (48.15 t/s) |`,
        "| Drafted | 61.7% 148/240 |",
        "| Accepted/Round | 1.23 |",
        "| Drafted/Round | 2.00 |",
        "| Prefill time | 7.17s |",
        "| Decode time | 9.81s |",
        "| Queue | 1.87s |",
        "| KV restore | 712ms |",
      ].join("\n")
    );
  });

  it("keeps reported zero durations distinct from unknown in markdown", () => {
    const summary = summarizeActivity([
      entry({
        duration_ms: 500,
        tokens: {
          cache_tokens: 0,
          draft_tokens: -1,
          draft_acc_tokens: -1,
          draft_rounds: -1,
          draft_mean_length: -1,
          draft_acc_mean_length: -1,
          input_tokens: 10,
          output_tokens: 5,
          prompt_ms: 0,
          decode_ms: 0,
          queue_ms: 0,
          cache_restore_ms: 0,
          prompt_per_second: -1,
          tokens_per_second: -1,
        },
      }),
    ]);
    const markdown = summaryMarkdown(summary);
    expect(markdown).toContain("| Prefill time | 0.00s |");
    expect(markdown).toContain("| Decode time | 0.00s |");
    expect(markdown).toContain("| Queue | 0ms |");
    expect(markdown).toContain("| KV restore | 0ms |");
  });

  it("computes per-round ratios over only the rows that reported rounds", () => {
    // Row two drafted far more tokens but never reported rounds; its tokens
    // must not inflate the per-round averages (4.50/10.00 would be wrong).
    const summary = summarizeActivity([
      entry({
        timestamp: new Date(2026, 7, 16, 9, 12, 3).toISOString(),
        tokens: {
          cache_tokens: 0,
          draft_tokens: 10,
          draft_acc_tokens: 6,
          draft_rounds: 4,
          draft_mean_length: -1,
          draft_acc_mean_length: -1,
          input_tokens: 200,
          output_tokens: 50,
          prompt_ms: 2500,
          decode_ms: 1200,
          queue_ms: -1,
          cache_restore_ms: -1,
          prompt_per_second: 100,
          tokens_per_second: 25,
        },
      }),
      entry({
        timestamp: new Date(2026, 7, 16, 9, 13, 3).toISOString(),
        tokens: {
          cache_tokens: 0,
          draft_tokens: 30,
          draft_acc_tokens: 12,
          draft_rounds: -1,
          draft_mean_length: -1,
          draft_acc_mean_length: -1,
          input_tokens: 300,
          output_tokens: 150,
          prompt_ms: -1,
          decode_ms: -1,
          queue_ms: -1,
          cache_restore_ms: -1,
          prompt_per_second: 300,
          tokens_per_second: 75,
        },
      }),
    ]);

    const markdown = summaryMarkdown(summary);
    expect(markdown).toContain("| Accepted/Round | 1.50 |");
    expect(markdown).toContain("| Drafted/Round | 2.50 |");
    // The overall Drafted acceptance rate still covers every row (18/40).
    expect(markdown).toContain("| Drafted | 45.0% 18/40 |");
  });

  it("reports zeros and unknown speeds for an empty page", () => {
    expect(summaryMarkdown(summarizeActivity([]))).toBe(
      [
        "| Summary | |",
        "| --- | --- |",
        "| Range | - |",
        "| Duration | 0.00s |",
        "| Cached | 0 |",
        "| Prompt | 0 (unknown) |",
        "| Generated | 0 (unknown) |",
        "| Drafted | - |",
        "| Accepted/Round | - |",
        "| Drafted/Round | - |",
        "| Prefill time | - |",
        "| Decode time | - |",
        "| Queue | - |",
        "| KV restore | - |",
      ].join("\n")
    );
  });
});

describe("buildActivityMarkdown", () => {
  it("puts the summary above the data table", () => {
    const markdown = buildActivityMarkdown([entry({ id: 7, duration_ms: 1000 })], [
      { id: "id", label: "ID" },
    ]);

    expect(markdown.startsWith("| Summary | |\n")).toBe(true);
    expect(markdown).toContain("\n\n| ID |\n| --- |\n| 7 |");
  });

  it("closes with an attribution line carrying the export timestamp", () => {
    const markdown = buildActivityMarkdown(
      [entry({ id: 7 })],
      [{ id: "id", label: "ID" }],
      new Date(2026, 7, 16, 9, 30, 0)
    );

    expect(markdown.endsWith(
      "\n\nExported from [llama-swap](https://github.com/mostlygeek/llama-swap) at 2026-08-16 09:30:00"
    )).toBe(true);
  });

  it("defaults the export timestamp to now", () => {
    expect(buildActivityMarkdown([entry()], [{ id: "id", label: "ID" }])).toContain(
      `at ${formatAbsoluteTime(new Date().toISOString())}`
    );
  });

  it("emits the summary and attribution when every column is hidden", () => {
    const generatedAt = new Date(2026, 7, 16, 9, 30, 0);
    expect(buildActivityMarkdown([entry()], [], generatedAt)).toBe(
      summaryMarkdown(summarizeActivity([entry()])) +
        "\n\nExported from [llama-swap](https://github.com/mostlygeek/llama-swap) at 2026-08-16 09:30:00"
    );
  });
});
