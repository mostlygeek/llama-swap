// Summary and markdown-export helpers for the activity table. Kept free of
// Svelte so the arithmetic and rendering rules can be unit tested directly.

import type { ActivityLogEntry } from "./types";
import { formatOutput, formatResult, formatSeconds, formatSize } from "./modality";
import { formatAbsoluteTime, formatDuration, formatSpeed } from "./format";

/** Format a draft acceptance rate as "p% (accepted/drafted)". */
export function formatDrafted(drafted: number, accepted: number): string {
  return drafted > 0
    ? ((accepted * 100) / drafted).toFixed(1) + "% (" + accepted + "/" + drafted + ")"
    : "-";
}

/**
 * Format a draft token count per speculative decoding round as "x.xx".
 * Only some servers report the round count; when it is missing or the
 * counters are unknown (negative) the cell shows a dash.
 */
export function formatPerRound(tokens: number, rounds: number): string {
  return rounds > 0 && tokens >= 0 ? (tokens / rounds).toFixed(2) : "-";
}

/** Totals and average speeds across a set of activity rows. */
export interface ActivitySummary {
  durationMs: number;
  cacheTokens: number;
  inputTokens: number;
  outputTokens: number;
  draftTokens: number;
  draftAccTokens: number;
  /** Sum over rows that reported a round count; rows without add nothing. */
  draftRounds: number;
  /**
   * Draft token sums restricted to the same rows counted in draftRounds, so
   * per-round ratios keep numerator and denominator over the same rows.
   */
  draftTokensWithRounds: number;
  draftAccTokensWithRounds: number;
  /** Sum of reported prefill/decode ms; -1 when no row reported. */
  promptMs: number;
  decodeMs: number;
  /** Sum of reported queue/restore ms; -1 when no row reported. */
  queueMs: number;
  cacheRestoreMs: number;
  /** Token-weighted average, or -1 when no row reported a usable speed. */
  promptPerSecond: number;
  /** Token-weighted average, or -1 when no row reported a usable speed. */
  tokensPerSecond: number;
  /** Timestamp of the oldest row, or "" when there are none. */
  startedAt: string;
  /** Timestamp of the newest row, or "" when there are none. */
  endedAt: string;
}

/**
 * Sum a page of activity rows.
 *
 * Speeds are token-weighted (total tokens / total time) rather than a plain
 * mean of the per-request rates, so a handful of tiny requests cannot skew the
 * figure away from actual throughput. Rows without tokens, or whose speed the
 * upstream did not report (a negative value, see formatSpeed), contribute to
 * neither side of the ratio.
 */
export function summarizeActivity(rows: ActivityLogEntry[]): ActivitySummary {
  const summary: ActivitySummary = {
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
  };

  let promptTokens = 0;
  let promptSeconds = 0;
  let genTokens = 0;
  let genSeconds = 0;
  // The rows arrive in whatever order the table is sorted by, so the range is
  // tracked by parsed time rather than by taking the first and last row.
  let startedMs = Infinity;
  let endedMs = -Infinity;

  for (const row of rows) {
    const rowMs = new Date(row.timestamp).getTime();
    if (!Number.isNaN(rowMs)) {
      if (rowMs < startedMs) {
        startedMs = rowMs;
        summary.startedAt = row.timestamp;
      }
      if (rowMs > endedMs) {
        endedMs = rowMs;
        summary.endedAt = row.timestamp;
      }
    }

    summary.durationMs += row.duration_ms;
    // Unreported counters are -1; they must not reduce totals from other rows.
    summary.cacheTokens += Math.max(0, row.tokens.cache_tokens);
    summary.inputTokens += Math.max(0, row.tokens.input_tokens);
    summary.outputTokens += Math.max(0, row.tokens.output_tokens);
    summary.draftTokens += Math.max(0, row.tokens.draft_tokens);
    summary.draftAccTokens += Math.max(0, row.tokens.draft_acc_tokens);
    // Per-round ratios must use token totals from the same rows as the round
    // count: rows that never reported rounds would add tokens to the numerator
    // without ever adding a round to the denominator.
    if (row.tokens.draft_rounds > 0) {
      summary.draftRounds += row.tokens.draft_rounds;
      summary.draftTokensWithRounds += row.tokens.draft_tokens;
      summary.draftAccTokensWithRounds += row.tokens.draft_acc_tokens;
    }
    // A reported zero is a real answer: start the sum at 0 only when the
    // row (or a previous one) reported, so an all-zero column stays 0.
    if (row.tokens.prompt_ms >= 0) summary.promptMs = Math.max(0, summary.promptMs) + row.tokens.prompt_ms;
    if (row.tokens.decode_ms >= 0) summary.decodeMs = Math.max(0, summary.decodeMs) + row.tokens.decode_ms;
    if (row.tokens.queue_ms >= 0) summary.queueMs = Math.max(0, summary.queueMs) + row.tokens.queue_ms;
    if (row.tokens.cache_restore_ms >= 0)
      summary.cacheRestoreMs = Math.max(0, summary.cacheRestoreMs) + row.tokens.cache_restore_ms;

    // prompt_per_second measures only the prompt tokens actually processed,
    // so cached tokens are left out of the weighting. Rows recorded before
    // input_tokens included the cache can have more cached than input
    // tokens; those fall back to input_tokens rather than being dropped.
    let processed = row.tokens.input_tokens - Math.max(row.tokens.cache_tokens, 0);
    if (row.tokens.cache_tokens > row.tokens.input_tokens) processed = row.tokens.input_tokens;
    if (processed > 0 && row.tokens.prompt_per_second > 0) {
      promptTokens += processed;
      promptSeconds += processed / row.tokens.prompt_per_second;
    }
    if (row.tokens.output_tokens > 0 && row.tokens.tokens_per_second > 0) {
      genTokens += row.tokens.output_tokens;
      genSeconds += row.tokens.output_tokens / row.tokens.tokens_per_second;
    }
  }

  if (promptSeconds > 0) summary.promptPerSecond = promptTokens / promptSeconds;
  if (genSeconds > 0) summary.tokensPerSecond = genTokens / genSeconds;

  return summary;
}

/**
 * Plain-text value for a table column, mirroring what the column's cell
 * renderer shows. The time column is rendered as an absolute timestamp because
 * an exported "5m ago" is meaningless once pasted somewhere else.
 */
export function activityCellText(row: ActivityLogEntry, columnId: string): string {
  switch (columnId) {
    case "id":
      return String(row.id);
    case "time":
      return formatAbsoluteTime(row.timestamp);
    case "model":
      return row.model;
    case "src":
      return row.src || "-";
    case "task":
      return row.task || "-";
    case "output":
      return formatOutput(row);
    case "task_status":
      return row.task_status || "-";
    case "count":
    case "steps":
    case "dimensions":
      return formatResult(row, columnId);
    case "size":
      return formatSize(row);
    case "seconds":
      return formatSeconds(row);
    case "req_path":
      return row.req_path || "-";
    case "resp_status_code":
      return String(row.resp_status_code || "-");
    case "resp_content_type":
      return row.resp_content_type || "-";
    case "cached":
      return row.tokens.cache_tokens > 0 ? row.tokens.cache_tokens.toLocaleString() : "-";
    case "prompt":
      return row.tokens.input_tokens.toLocaleString();
    case "generated":
      return row.tokens.output_tokens.toLocaleString();
    case "drafted":
      return formatDrafted(row.tokens.draft_tokens, row.tokens.draft_acc_tokens);
    case "draft_acc_per_round":
      return formatPerRound(row.tokens.draft_acc_tokens, row.tokens.draft_rounds);
    case "draft_per_round":
      return formatPerRound(row.tokens.draft_tokens, row.tokens.draft_rounds);
    case "prompt_ms":
      return row.tokens.prompt_ms < 0 ? "-" : formatDuration(row.tokens.prompt_ms);
    case "decode_ms":
      return row.tokens.decode_ms < 0 ? "-" : formatDuration(row.tokens.decode_ms);
    case "queue_ms":
      return row.tokens.queue_ms < 0 ? "-" : formatDuration(row.tokens.queue_ms, { subSecondMs: true });
    case "cache_restore_ms":
      return row.tokens.cache_restore_ms < 0
        ? "-"
        : formatDuration(row.tokens.cache_restore_ms, { subSecondMs: true });
    case "prompt_speed":
      return formatSpeed(row.tokens.prompt_per_second);
    case "gen_speed":
      return formatSpeed(row.tokens.tokens_per_second);
    case "duration":
      return formatDuration(row.duration_ms);
    case "meta": {
      const entries = Object.entries(row.metadata || {});
      return entries.length > 0
        ? entries.map(([key, value]) => `${key}=${value}`).join("; ")
        : "-";
    }
    default:
      return "";
  }
}

/**
 * Render the page totals as a two-column markdown table. Speeds are annotated
 * in parentheses next to the token counts they describe.
 */
export function summaryMarkdown(summary: ActivitySummary): string {
  const drafted =
    summary.draftTokens > 0
      ? `${((summary.draftAccTokens * 100) / summary.draftTokens).toFixed(1)}% ${
          summary.draftAccTokens
        }/${summary.draftTokens}`
      : "-";
  const accPerRound =
    summary.draftRounds > 0
      ? (summary.draftAccTokensWithRounds / summary.draftRounds).toFixed(2)
      : "-";
  const draftedPerRound =
    summary.draftRounds > 0
      ? (summary.draftTokensWithRounds / summary.draftRounds).toFixed(2)
      : "-";
  const prefillTotal = summary.promptMs >= 0 ? formatDuration(summary.promptMs) : "-";
  const decodeTotal = summary.decodeMs >= 0 ? formatDuration(summary.decodeMs) : "-";
  const queueTotal = summary.queueMs >= 0 ? formatDuration(summary.queueMs, { subSecondMs: true }) : "-";
  const restoreTotal =
    summary.cacheRestoreMs >= 0 ? formatDuration(summary.cacheRestoreMs, { subSecondMs: true }) : "-";

  const range =
    summary.startedAt !== "" && summary.endedAt !== ""
      ? `${formatAbsoluteTime(summary.startedAt)} → ${formatAbsoluteTime(summary.endedAt)}`
      : "-";

  const rows: [string, string][] = [
    ["Range", range],
    ["Duration", formatDuration(summary.durationMs)],
    ["Cached", summary.cacheTokens.toLocaleString()],
    [
      "Prompt",
      `${summary.inputTokens.toLocaleString()} (${formatSpeed(summary.promptPerSecond)})`,
    ],
    [
      "Generated",
      `${summary.outputTokens.toLocaleString()} (${formatSpeed(summary.tokensPerSecond)})`,
    ],
    ["Drafted", drafted],
    ["Accepted/Round", accPerRound],
    ["Drafted/Round", draftedPerRound],
    ["Prefill time", prefillTotal],
    ["Decode time", decodeTotal],
    ["Queue", queueTotal],
    ["KV restore", restoreTotal],
  ];

  return [
    "| Summary | |",
    "| --- | --- |",
    ...rows.map(([label, value]) => `| ${label} | ${escapeCell(value)} |`),
  ].join("\n");
}

export interface MarkdownColumn {
  id: string;
  label: string;
}

// Cell values are free-form (metadata especially), so pipes are escaped and
// any line break is flattened to keep every row on one line.
function escapeCell(value: string): string {
  return value.replace(/\|/g, "\\|").replace(/[\r\n\t]+/g, " ");
}

/** Render rows as GitHub-flavored markdown table source, columns in order. */
export function toMarkdownTable(
  rows: ActivityLogEntry[],
  columns: MarkdownColumn[]
): string {
  if (columns.length === 0) return "";
  const lines = [
    `| ${columns.map((column) => escapeCell(column.label)).join(" | ")} |`,
    `| ${columns.map(() => "---").join(" | ")} |`,
  ];
  for (const row of rows) {
    lines.push(
      `| ${columns.map((column) => escapeCell(activityCellText(row, column.id))).join(" | ")} |`
    );
  }
  return lines.join("\n");
}

/**
 * The full export: a summary table for the rows, the rows themselves, and an
 * attribution line. generatedAt is injectable so the output is testable.
 */
export function buildActivityMarkdown(
  rows: ActivityLogEntry[],
  columns: MarkdownColumn[],
  generatedAt: Date = new Date()
): string {
  const attribution =
    "Exported from [llama-swap](https://github.com/mostlygeek/llama-swap) at " +
    formatAbsoluteTime(generatedAt.toISOString());

  return [summaryMarkdown(summarizeActivity(rows)), toMarkdownTable(rows, columns), attribution]
    .filter((section) => section !== "")
    .join("\n\n");
}
