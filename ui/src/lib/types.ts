export type ConnectionState = "connected" | "connecting" | "disconnected";

export type ModelStatus = "ready" | "starting" | "stopping" | "stopped" | "shutdown" | "unknown";
export type PlaygroundModelType = "model" | "peer" | "selector" | "profile";

export interface ModelCapabilities {
  vision?: boolean;
  audio_transcriptions?: boolean;
  audio_speech?: boolean;
  image_generation?: boolean;
  image_to_image?: boolean;
  function_calling?: boolean;
  reranker?: boolean;
  embeddings?: boolean;
  decisions?: boolean;
}

// Input/output modalities a model reports through the /v1/models
// architecture block. Values are "text", "audio", "image" or "video"; an
// output can also be "decisions" for a model that only answers /v1/systemone.
export interface ModelModalities {
  in: string[];
  out: string[];
}

export interface Model {
  id: string;
  state: ModelStatus;
  name: string;
  description: string;
  unlisted: boolean;
  peerID: string;
  playgroundType?: PlaygroundModelType;
  aliases?: string[];
  capabilities?: ModelCapabilities;
  modalities?: ModelModalities;
  context_length?: number;
  // when the model last became ready (RFC 3339); only set while ready
  readySince?: string;
  // how long the model had been ready when the server sent this (ms)
  uptimeMs?: number;
  // client-only: when the model became ready by this browser's clock,
  // derived from uptimeMs on receipt so server clock skew doesn't matter
  readyAt?: number;
  // fraction loaded (0 to 1) the upstream last reported through its health
  // check; only set while starting and the upstream reports progress
  loadingProgress?: number;
  // the loading step the upstream last reported; only set while starting
  loadingMessage?: string;
  // selector-only fields from the v1/models llamaswap metadata
  strategy?: string;
  targets?: string[];
  spillover?: number;
  noEvict?: boolean;
}

export interface Profile {
  id: string;
  description: string;
  pins: Record<string, string>;
}

export interface ProfileState {
  active: string | null;
  profiles: Profile[];
}

export interface TokenMetrics {
  cache_tokens: number;
  draft_tokens: number;
  draft_acc_tokens: number;
  /** Speculative decoding rounds; only some servers report it (-1 unknown). */
  draft_rounds: number;
  input_tokens: number;
  output_tokens: number;
  /** Server-reported phase durations in ms (-1 unknown). */
  prompt_ms: number;
  decode_ms: number;
  /** Server-side queue wait and KV-cache restore in ms (gufo only, -1 unknown). */
  queue_ms: number;
  cache_restore_ms: number;
  prompt_per_second: number;
  tokens_per_second: number;
}

/** A result that is missing was not reported by the server. */
export interface ImageResults {
  count?: number;
  /** Pixels. */
  width?: number;
  height?: number;
  /** Sampling steps. */
  steps?: number;
}

export interface VideoResults {
  /** Pixels. */
  width?: number;
  height?: number;
  /** Sampling steps. */
  steps?: number;
  frames?: number;
  fps?: number;
  seconds?: number;
}

export interface EmbeddingResults {
  count?: number;
  /** Length of one embedding. */
  dimensions?: number;
}

export interface ActivityLogEntry {
  id: number;
  timestamp: string;
  src: string;
  model: string;
  peer_id?: string;
  task?: string;
  /** queued, running, completed, failed, cancelled or interrupted. */
  task_status?: string;
  /** What the task made. Its type depends on the task. */
  task_results?: ImageResults | VideoResults | EmbeddingResults;
  req_path: string;
  resp_content_type: string;
  resp_status_code: number;
  tokens: TokenMetrics;
  duration_ms: number;
  capture_id?: string;
  has_capture: boolean;
  error_msg?: string;
  metadata?: Record<string, string>;
}

export interface TailcatStatus {
  enabled: boolean;
  address: string;
  models: string[];
}

/** Model discovery state for a peer with model rules, from /api/peers. */
export interface PeerCatalogStatus {
  peerID: string;
  source?: "cache" | "live";
  fetchedAt?: string;
  lastAttempt?: string;
  lastError?: string;
  available: number;
  models: number;
  truncated?: number;
  dropped?: string[];
}

export interface PeerStatus {
  id: string;
  models: number;
  /** Present only for peers with model rules, which discover models. */
  catalog?: PeerCatalogStatus;
}

export interface ActivityPage {
  data: ActivityLogEntry[];
  page: number;
  limit: number;
  total: number;
  total_pages: number;
}

export interface ReqRespCapture {
  id: number;
  req_path: string;
  req_headers: Record<string, string>;
  req_body: string; // base64 encoded bytes
  resp_headers: Record<string, string>;
  resp_body: string; // base64 encoded bytes
}

export type LogSource = "proxy" | "upstream" | "http";

export interface LogData {
  source: LogSource;
  data: string;
}

/** Work that continues after its request was answered, e.g. /v1/videos. */
export interface InflightJob {
  id: string;
  /** "completed" jobs keep their model until the result is downloaded. */
  state: "queued" | "running" | "completed" | (string & {});
  /** Percentage, absent when the server does not report one. */
  progress?: number;
}

export interface InflightRequestEntry {
  id: string;
  timestamp: string;
  model: string;
  req_path: string;
  method: string;
  req_headers: Record<string, string>;
  remote_ip: string;
  resp_headers: Record<string, string>;
  resp_bytes: number;
  elapsed_ms: number;
  client_received_at_ms?: number;
  metadata?: Record<string, string>;
  /** Set when the entry is a background job rather than an open request. */
  job?: InflightJob;
}

export interface InFlightStats {
  operation: "snapshot" | "upsert" | "remove";
  requests?: InflightRequestEntry[];
  request?: InflightRequestEntry;
  id?: string;
}

export interface UIConfig {
  activity: {
    session_id: string[];
  };
  /** helpagent.disable hides the Help page; the server then has no /api/mcp. */
  helpagent?: {
    disable: boolean;
  };
}

/** A device in the /api/performance payload. */
export interface PerfDevice {
  id: string;
  kind: "system" | "cpu" | "net" | "gpu" | string;
  index: number;
  name: string;
}

/** One metric of one device over time; t is unix ms. */
export interface PerfSeries {
  device: string;
  metric: string;
  unit: "" | "percent" | "bytes" | "celsius" | "watts" | string;
  source: string;
  t: number[];
  v: number[];
}

/** With enabled false (monitoring is off) the other fields are missing. */
export interface PerformanceResponse {
  enabled: boolean;
  /** server time, unix ms */
  now: number;
  devices: PerfDevice[];
  series: PerfSeries[];
  /** monitors paused until a model is loaded (unless disableIdlePause) */
  waitingForModel?: string[];
}

export interface APIEventEnvelope {
  type: "modelStatus" | "logData" | "activity" | "inflight" | "uiConfig" | "profileChanged" | "pauseChanged" | "perfsys" | "perfgpu";
  data: string;
}

export type ActivityWindow = "1h" | "12h" | "24h" | "7d" | "30d";

export interface ActivityUsage {
  requests: number;
  http_errors: number;
  input_tokens: number;
  output_tokens: number;
  cache_tokens: number;
  timed_input_tokens: number;
  timed_output_tokens: number;
  prompt_ms: number;
  decode_ms: number;
  completed: number;
  /** Includes interrupted tasks. The remaining requests were cancelled. */
  failed: number;
  completed_ms: number;
  /** Images or embeddings, and the duration of the tasks that reported them. */
  items: number;
  items_ms: number;
  /** Length of generated videos, and the duration of the tasks that reported it. */
  media_seconds: number;
  media_ms: number;
}

export interface RecordedActivityModel {
  id: string;
  peer_id?: string;
}

export interface ActivityOverview {
  start: number;
  end: number;
  bucket_seconds: number;
  buckets: (ActivityUsage & { start: number })[];
  hourly_tokens?: (ActivityUsage & { start: number })[];
  models: (ActivityUsage & { model: string })[];
  recorded_models: RecordedActivityModel[];
  /** The requests of each task, one count per bucket. */
  task_requests: Record<string, number[]>;
  /** Every task the selected models have done, also outside the window. */
  recorded_tasks: string[];
  /** The most common media sizes. Only sent when asking for certain tasks. */
  sizes?: { width: number; height: number; items: number }[];
}

export interface ActivityTokenRatio {
  numerator: number;
  denominator: number;
}

export interface ActivityLatency {
  samples: number;
  p50_ms: number;
  p95_ms: number;
}

export interface ActivityDiagnosticValues {
  cache: ActivityTokenRatio;
  draft: ActivityTokenRatio;
  reasoning: ActivityTokenRatio;
  latency: ActivityLatency | null;
}

export interface ActivitySpeed {
  samples: number;
  p10: number;
  p50: number;
  p90: number;
}

export interface ActivityStatusGroup {
  label: string;
  requests: number;
  errors: Record<string, number>;
}

export interface ActivityDiagnostics {
  start: number;
  end: number;
  bucket_seconds: number;
  buckets: (ActivityDiagnosticValues & { start: number })[];
  models: (ActivityDiagnosticValues & { model: string })[];
  prompt_sizes: { min_tokens: number; prefill: ActivitySpeed; decode: ActivitySpeed }[];
  routes: ActivityStatusGroup[];
  tasks: ActivityStatusGroup[];
  recorded_models: RecordedActivityModel[];
  recorded_tasks: string[];
}

export interface VersionInfo {
  build_date: string;
  commit: string;
  version: string;
}

export interface HardwareSnapshot {
  schema_version: number;
  captured_at: string;
  capture: HardwareCapture;
  architecture: HardwareArchitecture;
  operating_system: HardwareOperatingSystem;
  system: HardwareSystem;
  environment: HardwareEnvironment;
  cpu: HardwareCPU;
  memory: HardwareMemory;
  accelerators: HardwareAccelerator[];
}

export interface HardwareSystem {
  vendor: string | null;
  model: string | null;
  family: string | null;
}

export interface HardwareCapture {
  scope: "inference_host";
  method: "detected" | "detected_and_edited" | "manual";
  detector: { name: string; version: string } | null;
}

export interface HardwareArchitecture {
  name: string;
  raw_name?: string | null;
}

export interface HardwareOperatingSystem {
  family: string;
  name: string | null;
  version: string | null;
  kernel: string | null;
  raw_family?: string | null;
}

export interface HardwareEnvironment {
  kind: string;
  name: string | null;
  version: string | null;
  raw_kind?: string | null;
}

export interface HardwareCPU {
  vendor: string | null;
  model: string | null;
  socket_count: number | null;
  physical_core_count: number | null;
  logical_thread_count: number | null;
}

export interface HardwareMemory {
  capacity_bytes: number;
}

export interface HardwareAccelerator {
  index: number;
  kind: "gpu" | "npu" | "other";
  raw_kind?: string | null;
  vendor: string | null;
  model: string | null;
  architecture: string | null;
  memory: {
    kind: "dedicated" | "unified" | "shared_system" | "unknown";
    capacity_bytes: number | null;
  };
  driver: { name: string | null; version: string | null } | null;
  power_limit_watts: number | null;
  nominal_power_watts: number | null;
}

export type ScreenWidth = "xs" | "sm" | "md" | "lg" | "xl" | "2xl";

export type TextContentPart = {
  type: "text";
  text: string;
};

export type ImageContentPart = {
  type: "image_url";
  image_url: { url: string };
};

export type ContentPart = TextContentPart | ImageContentPart;

export type ChatRole = "user" | "assistant" | "system" | "tool";

/** A tool call requested by the model. `arguments` is a JSON *string*. */
export interface ToolCall {
  id: string;
  type: "function";
  function: { name: string; arguments: string };
}

/** Token count and duration of one phase of a turn. */
export interface PhaseStats {
  /** Tokens in this phase. Absent when unknown. */
  tokens?: number;
  /** Time spent in this phase. */
  ms?: number;
  /**
   * Throughput. Usually tokens / ms, but for the prompt only the non-cached
   * tokens count: the cached ones took no time.
   */
  perSecond?: number;
  /**
   * True when `tokens` was not reported by the backend: it is a count of
   * streamed chunks, or the backend total split between thinking and answer
   * by chunk ratio.
   */
  approxTokens: boolean;
  /** True when `ms` is wall-clock time measured in the browser. */
  approxTimings: boolean;
}

/**
 * Per-turn generation stats shown with a chat message. Counts and durations
 * come from the backend when it reports usage/timings; until then they are
 * client-side measurements, flagged so the UI can mark them approximate.
 */
export interface GenerationStats {
  /** Prompt processing. Its token count is backend-reported only. */
  prompt: PhaseStats;
  /** Everything generated: thinking plus answer. */
  generation: PhaseStats;
  /**
   * Only when the turn streamed reasoning. The backend reports one total, so
   * the two are split by streamed chunks and the boundary is the first answer
   * token; `answer` is absent while the model is still thinking.
   */
  reasoning?: PhaseStats;
  answer?: PhaseStats;

  /** Prompt tokens served from the KV cache; backend-reported only. */
  cachedTokens?: number;
  /** Speculative decoding / MTP draft counts; backend-reported only. */
  draftTokens?: number;
  draftAccepted?: number;
  /** Request start to first streamed token, measured in the browser. */
  firstTokenMs?: number;
  /** Request start to last streamed token, measured in the browser. */
  wallMs?: number;
  /** The backend's finish_reason: "stop", "length", "tool_calls", ... */
  finishReason?: string;
  /**
   * Context window of the model that served the turn, captured when the turn
   * started so the number stays put when a different model is selected later.
   */
  contextLength?: number;
}

export interface ChatMessage {
  role: ChatRole;
  content: string | ContentPart[];
  reasoning_content?: string;
  reasoningTimeMs?: number;
  /** UI-only. Stats for the request that produced this assistant turn. */
  stats?: GenerationStats;
  /** UI-only. Set when this turn failed or the user cancelled it. */
  interrupted?: "error" | "cancelled";

  /** Wire fields. tool_calls is assistant-only; the rest are tool-only. */
  tool_calls?: ToolCall[];
  tool_call_id?: string;
  name?: string;

  /** UI-only. Stripped before a message is sent upstream. */
  toolOk?: boolean;
  toolDurationMs?: number;
}

export function getTextContent(content: string | ContentPart[]): string {
  if (typeof content === "string") {
    return content;
  }
  const textParts = content.filter((part): part is TextContentPart => part.type === "text");
  return textParts.map((part) => part.text).join("\n");
}

/**
 * True when an assistant turn carries nothing worth rendering as a message.
 *
 * A turn that only requested tools has no text: it is shown as its tool cards
 * instead of an empty bubble. A turn that *thought* before calling the tool is
 * not empty, though -- the reasoning is the only record of why the model chose
 * that call, and hiding it makes a reasoning model look like it thinks only on
 * its final answer.
 */
export function isToolCallOnlyTurn(message: ChatMessage): boolean {
  return (
    message.role === "assistant" &&
    Boolean(message.tool_calls?.length) &&
    getTextContent(message.content) === "" &&
    !message.reasoning_content
  );
}

export function getImageUrls(content: string | ContentPart[]): string[] {
  if (typeof content === "string") {
    return [];
  }
  return content
    .filter((part): part is ImageContentPart => part.type === "image_url")
    .map((part) => part.image_url.url);
}

export interface ChatCompletionRequest {
  model: string;
  messages: ChatMessage[];
  stream: boolean;
  temperature?: number;
  max_tokens?: number;
}

export interface ImageGenerationRequest {
  model: string;
  prompt: string;
  n?: number;
  size?: string;
}

export interface ImageGenerationResponse {
  created: number;
  data: Array<{
    url?: string;
    b64_json?: string;
  }>;
}

export interface VideoGenerationRequest {
  model: string;
  prompt: string;
  size?: string;
  /** A number of seconds, as a string. */
  seconds?: string;
}

export type VideoApiMode = "openai" | "sdcpp";

/** An OpenAI video or SD.cpp image or video job. */
export interface GenerationJob {
  id: string;
  status: "queued" | "in_progress" | "completed" | "failed" | (string & {});
  progress?: number;
  /** What the server is doing, when it says so. */
  stage?: string;
  /** The URL of a preview while the job is running. */
  preview?: string;
  error?: { code?: string; message?: string } | null;
}

// SDAPI types (stable-diffusion.cpp)
export type ImageApiMode = "openai" | "sdapi" | "sdcpp";

export interface SdApiLora {
  name: string;
  path: string;
}

export interface SdApiLoraRef {
  path: string;
  multiplier: number;
}

export interface SdApiTxt2ImgRequest {
  model?: string;
  prompt: string;
  negative_prompt?: string;
  width?: number;
  height?: number;
  steps?: number;
  cfg_scale?: number;
  seed?: number;
  batch_size?: number;
  sampler_name?: string;
  scheduler?: string;
  lora?: SdApiLoraRef[];
}

export interface SdApiResponse {
  images: string[];
  parameters: Record<string, unknown>;
  info: string;
}

export interface AudioTranscriptionRequest {
  file: File;
  model: string;
}

export interface AudioTranscriptionResponse {
  text: string;
}

export interface SpeechGenerationRequest {
  model: string;
  input: string;
  voice: string;
}
