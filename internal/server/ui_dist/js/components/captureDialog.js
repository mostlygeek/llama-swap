// Capture dialog (request/response inspector), ported from CaptureDialog.svelte.
import { el, escapeHtml } from "../dom.js";
import { deleteCapture } from "../api.js";

function decodeBody(body) {
  if (!body) return "";
  try {
    const binary = atob(body);
    const bytes = Uint8Array.from(binary, (c) => c.charCodeAt(0));
    return new TextDecoder().decode(bytes);
  } catch {
    return body;
  }
}

function formatJson(str) {
  try {
    return JSON.stringify(JSON.parse(str), null, 2);
  } catch {
    return str;
  }
}

function parseJsonObject(str) {
  try {
    const parsed = JSON.parse(str);
    return parsed && typeof parsed === "object" ? parsed : null;
  } catch {
    return null;
  }
}

// countWords / estimateTokens back the request-body parts view. There is no
// tokenizer in the proxy, so token counts are an approximation: ~4 characters
// per token for the English text and JSON that dominates chat requests, while
// CJK characters cost roughly one token each. Every surface that shows a token
// number labels it as an estimate.
export function countWords(text) {
  const trimmed = String(text ?? "").trim();
  return trimmed ? trimmed.split(/\s+/).length : 0;
}

// CJK scripts (Han, kana, Hangul) tokenize at close to one token per character,
// so counting them at chars ÷ 4 would under-count such text roughly 4x.
const CJK_CHAR_RE = /\p{Script=Han}|\p{Script=Hiragana}|\p{Script=Katakana}|\p{Script=Hangul}/u;

export function estimateTokens(text) {
  const s = String(text ?? "");
  if (!s) return 0;
  let cjk = 0;
  for (const ch of s) {
    if (CJK_CHAR_RE.test(ch)) cjk++;
  }
  // Any non-empty text costs at least one token, so rounding never reports a
  // populated part as free.
  return Math.max(1, cjk + Math.round((s.length - cjk) / 4));
}

// contentText flattens one `content` value — a string, an array of typed
// content parts (text/image/tool_use/tool_result), or an arbitrary object —
// into the plain text that is displayed and counted.
function contentText(content) {
  if (content === null || content === undefined) return "";
  if (typeof content === "string") return content;
  if (Array.isArray(content)) {
    return content
      .map((item) => {
        if (item === null || item === undefined) return "";
        if (typeof item === "string") return item;
        if (typeof item !== "object") return String(item);
        if (typeof item.text === "string") return item.text;
        if (typeof item.input_text === "string") return item.input_text;
        if (item.type === "image_url" || item.type === "image") {
          const url = typeof item.image_url === "string" ? item.image_url : item.image_url?.url || item.url || "";
          return `[image${url ? `: ${url}` : ""}]`;
        }
        if (item.type === "input_audio" || item.type === "audio") return "[audio]";
        if (item.type === "tool_use") return `${item.name || "tool"} ${prettyArgs(item.input ?? {})}`;
        if (item.content !== undefined) return contentText(item.content);
        return JSON.stringify(item);
      })
      .filter(Boolean)
      .join("\n");
  }
  if (typeof content === "object") return JSON.stringify(content, null, 2);
  return String(content);
}

// prettyArgs renders a tool-call argument payload, which is a JSON string on
// the wire and may be an object once decoded.
function prettyArgs(args) {
  if (args === null || args === undefined) return "{}";
  if (typeof args !== "string") return JSON.stringify(args, null, 2);
  try {
    return JSON.stringify(JSON.parse(args), null, 2);
  } catch {
    return args;
  }
}

// prettyIfJson re-renders text as indented JSON when it parses as one, so
// tool results that carry JSON payloads stay readable instead of arriving as
// one long line. Anything that is not JSON-shaped is returned unchanged.
export function prettyIfJson(text) {
  if (typeof text !== "string") return text;
  const trimmed = text.trim();
  if (!trimmed || (trimmed[0] !== "{" && trimmed[0] !== "[")) return text;
  try {
    return JSON.stringify(JSON.parse(trimmed), null, 2);
  } catch {
    return text;
  }
}

function pushPart(parts, role, kind, label, text) {
  const value = String(text ?? "");
  if (!value) return;
  parts.push({
    role,
    kind,
    label,
    text: value,
    chars: value.length,
    words: countWords(value),
    tokens: estimateTokens(value),
  });
}

// splitRequestParts breaks a JSON request body into separately displayable
// parts: the top-level system prompt/instructions, one entry per chat message,
// each tool call and tool result, the tool definitions, and the prompt of the
// legacy completions API. Returns null when the body carries none of them
// (audio, images, embeddings, …).
export function splitRequestParts(body) {
  if (!body || typeof body !== "object" || Array.isArray(body)) return null;
  const parts = [];

  pushPart(parts, "system", "system", "system (top-level)", contentText(body.system));
  pushPart(parts, "system", "system", "instructions (top-level)", contentText(body.instructions));

  // /v1/chat/completions and /v1/messages (translated) use `messages`;
  // /v1/responses uses `input`, which is either a plain string or an array of
  // message-shaped items.
  const listName = Array.isArray(body.messages) ? "messages" : Array.isArray(body.input) ? "input" : "";
  let messages = [];
  if (listName) {
    messages = listName === "messages" ? body.messages : body.input;
  } else if (typeof body.input === "string") {
    pushPart(parts, "prompt", "prompt", "input", body.input);
  }

  messages.forEach((msg, i) => {
    if (!msg || typeof msg !== "object") {
      pushPart(parts, "unknown", "message", `${listName}[${i}]`, contentText(msg));
      return;
    }
    // Responses-API input items that carry neither `role` nor `content`: a
    // bare function call and its output would otherwise be dropped entirely.
    if (msg.type === "function_call") {
      const name = msg.name || "";
      pushPart(parts, "tool", "tool_call", `${listName}[${i}] · function_call${name ? ` ${name}` : ""}`, prettyArgs(msg.arguments));
      return;
    }
    if (msg.type === "function_call_output") {
      pushPart(parts, "tool", "message", `${listName}[${i}] · tool · result${msg.call_id ? ` for ${msg.call_id}` : ""}`, prettyIfJson(contentText(msg.output)));
      return;
    }
    const role = typeof msg.role === "string" && msg.role ? msg.role : "unknown";
    const where = `${listName}[${i}] · ${role}${msg.tool_call_id ? ` · result for ${msg.tool_call_id}` : ""}`;
    const text = contentText(msg.content);
    pushPart(parts, role, "message", where, role === "tool" ? prettyIfJson(text) : text);
    for (const call of Array.isArray(msg.tool_calls) ? msg.tool_calls : []) {
      const name = call?.function?.name || call?.name || "";
      pushPart(parts, "tool", "tool_call", `${listName}[${i}] · tool_call${name ? ` ${name}` : ""}`, prettyArgs(call?.function?.arguments ?? call?.arguments));
    }
    if (msg.function_call) {
      const name = msg.function_call.name || "";
      pushPart(parts, "tool", "tool_call", `${listName}[${i}] · function_call${name ? ` ${name}` : ""}`, prettyArgs(msg.function_call.arguments));
    }
  });

  const tools = Array.isArray(body.tools) ? body.tools : Array.isArray(body.functions) ? body.functions : null;
  if (tools && tools.length > 0) {
    const label = Array.isArray(body.tools) ? "tools" : "functions";
    pushPart(parts, "tools", "tools", `${label} (${tools.length})`, JSON.stringify(tools, null, 2));
  }

  pushPart(parts, "prompt", "prompt", "prompt", contentText(body.prompt));

  if (parts.length === 0) return null;
  const totals = { parts: parts.length, chars: 0, words: 0, tokens: 0 };
  for (const p of parts) {
    totals.chars += p.chars;
    totals.words += p.words;
    totals.tokens += p.tokens;
  }
  return { parts, totals };
}

// ROLE_CLASSES maps a part role onto the styling hook used by the parts view.
const ROLE_CLASSES = {
  system: "system",
  user: "user",
  assistant: "assistant",
  tool: "tool",
  tools: "tools",
  prompt: "prompt",
};

function statsText(p) {
  return `${p.chars.toLocaleString()} chars · ${p.words.toLocaleString()} words · ≈${p.tokens.toLocaleString()} tokens`;
}

// requestPartsHTML renders the parts view: one collapsible block per part with
// its own char/word/token counts, plus a totals line. options.open === false
// renders every block collapsed (the dialog's "Collapse all").
export function requestPartsHTML(requestParts, options = {}) {
  if (!requestParts) return "";
  const { parts, totals } = requestParts;
  const openAttr = options.open === false ? "" : " open";
  const blocks = parts
    .map((p) => {
      const roleClass = ROLE_CLASSES[p.role] || "other";
      return `
        <details class="capture-part"${openAttr}>
          <summary class="capture-part-head">
            <span class="capture-part-role capture-part-role--${roleClass}">${escapeHtml(p.role)}</span>
            <span class="capture-part-label">${escapeHtml(p.label)}</span>
            <span class="capture-part-stats">${escapeHtml(statsText(p))}</span>
          </summary>
          <pre class="capture-pre capture-part-body">${escapeHtml(p.text)}</pre>
        </details>`;
    })
    .join("");
  return `
    <div class="capture-parts">
      <div class="capture-parts-totals">
        ${totals.parts} parts · ${totals.chars.toLocaleString()} chars · ${totals.words.toLocaleString()} words · ≈${totals.tokens.toLocaleString()} tokens
        <span class="capture-parts-note">token counts are approximate (≈1 per CJK char, other chars ÷ 4)</span>
      </div>
      ${blocks}
    </div>`;
}

// requestPartsText renders the same parts as plain text for the Copy button.
export function requestPartsText(requestParts) {
  if (!requestParts) return "";
  return requestParts.parts
    .map((p) => `### ${p.label} [${statsText(p)}]\n${p.text}`)
    .join("\n\n");
}

// Parsing a capture body is not free for multi-megabyte prompts, so the last
// body string and its parts are memoized (the dialog re-renders on every tab
// switch and copy).
let partsCache = { raw: null, value: null };

function requestPartsFor(rawBody) {
  if (partsCache.raw === rawBody) return partsCache.value;
  const parsed = parseJsonObject(rawBody);
  partsCache = { raw: rawBody, value: parsed ? splitRequestParts(parsed) : null };
  return partsCache.value;
}

// Same memoization for the response chat split: render() re-runs on every
// tab switch and copy click, and open()'s default-tab pick parses the same
// body again.
let chatCache = { raw: null, value: null };

export function responseChatFor(rawBody) {
  if (chatCache.raw === rawBody) return chatCache.value;
  chatCache = { raw: rawBody, value: rawBody ? parseChatJson(rawBody) : null };
  return chatCache.value;
}

function getContentType(headers) {
  if (!headers) return "";
  return (headers["Content-Type"] || headers["content-type"] || "").toLowerCase();
}
function isImageCT(ct) {
  return ct.startsWith("image/");
}
function isTextCT(ct) {
  return (
    ct.startsWith("text/") ||
    ct.includes("application/json") ||
    ct.includes("application/xml") ||
    ct.includes("application/javascript")
  );
}
function imageDataUrl(body, ct) {
  const mime = ct.split(";")[0].trim();
  return `data:${mime};base64,${body}`;
}

function parseSSEChat(text) {
  const out = { reasoning: "", content: "" };
  for (const line of text.split("\n")) {
    const trimmed = line.trim();
    if (!trimmed || !trimmed.startsWith("data: ")) continue;
    const data = trimmed.slice(6);
    if (data === "[DONE]") continue;
    try {
      const parsed = JSON.parse(data);
      const delta = parsed.choices?.[0]?.delta;
      if (delta?.content) out.content += delta.content;
      if (delta?.reasoning_content) out.reasoning += delta.reasoning_content;
      if (delta?.reasoning) out.reasoning += delta.reasoning;
    } catch {
      /* skip */
    }
  }
  return out;
}

// parseChatJson extracts the assistant message of a buffered
// /v1/chat/completions response into the same {reasoning, content} shape
// the SSE chat view uses, so streamed and buffered responses render
// identically. The *Path fields name where each value came from, so the
// rendered labels match the body being inspected. Returns null for
// anything that is not a chat completion (embeddings, rerank, error
// payloads, …) or carries neither field.
export function parseChatJson(text) {
  const parsed = parseJsonObject(text);
  if (!parsed || !Array.isArray(parsed.choices) || !parsed.choices[0]) return null;
  const choice = parsed.choices[0];
  const msg = choice.message ?? choice.delta;
  if (!msg || typeof msg !== "object") return null;
  // An empty-string reasoning_content must not shadow a populated
  // `reasoning` alias (the SSE parser accumulates both).
  const reasoning = firstText(msg.reasoning_content, msg.reasoning);
  const reasoningPath = textOf(msg.reasoning_content) ? "reasoning_content" : textOf(msg.reasoning) ? "reasoning" : reasoning ? "reasoning_content" : "";
  // content can be a string or an array of typed parts; contentText flattens.
  const content = typeof msg.content === "string" ? msg.content : contentText(msg.content);
  if (!reasoning && !content) return null;
  const prefix = choice.message ? "message" : "delta";
  return {
    reasoning,
    content,
    reasoningPath: reasoningPath ? `choices[0].${prefix}.${reasoningPath}` : "",
    contentPath: content ? `choices[0].${prefix}.content` : "",
  };
}

function textOf(v) {
  return typeof v === "string" && v ? v : "";
}

function firstText(...values) {
  for (const v of values) if (textOf(v)) return v;
  return "";
}

// responseChatHTML renders the split reasoning/content view of a response:
// one collapsible part block per field, in the same shape as the request
// parts view (role chip, label, char/word/token estimate).
export function responseChatHTML(chat, labels = {}) {
  if (!chat) return "";
  const block = (field, roleClass) => {
    const text = String(chat[field] ?? "");
    if (!text) return "";
    const part = {
      role: field,
      label: labels[field] ?? field,
      text,
      chars: text.length,
      words: countWords(text),
      tokens: estimateTokens(text),
    };
    return `
      <details class="capture-part" open>
        <summary class="capture-part-head">
          <span class="capture-part-role capture-part-role--${roleClass}">${escapeHtml(field)}</span>
          <span class="capture-part-label">${escapeHtml(part.label)}</span>
          <span class="capture-part-stats">${escapeHtml(statsText(part))}</span>
        </summary>
        <pre class="capture-pre capture-part-body${field === "reasoning" ? " capture-pre-reasoning" : ""}">${escapeHtml(text)}</pre>
      </details>`;
  };
  const html = block("reasoning", "system") + block("content", "assistant");
  return html ? `<div class="capture-parts">${html}</div>` : `<pre class="capture-pre">(empty)</pre>`;
}

// Build a headers table HTML fragment
function headersTable(headers) {
  const rows = Object.entries(headers || {})
    .map(
      ([k, v]) => `
        <tr>
          <td class="capture-h-key">${escapeHtml(k)}</td>
          <td class="capture-h-val">${escapeHtml(String(v))}</td>
        </tr>`
    )
    .join("");
  return `<table class="capture-headers"><tbody>${rows}</tbody></table>`;
}

// Build body tabs HTML
function bodyTabsHTML(active, options) {
  return options
    .map(
      (opt) =>
        `<button class="capture-tab ${opt === active ? "capture-tab-active" : ""}" data-tab="${opt}">${opt[0].toUpperCase() + opt.slice(1)}</button>`
    )
    .join("");
}

export function CaptureDialogController() {
  const dlg = el(`<dialog class="capture-dlg"></dialog>`);
  document.body.appendChild(dlg);

  let state = {
    capture: null,
    // activityID, when set, enables the Delete button; the fork addresses
    // captures by their activity row ID (#1431 fork adaptation).
    activityID: null,
    deleting: false,
    onDeleted: null,
    reqBodyTab: "pretty",
    respBodyTab: "pretty",
    copiedReq: false,
    copiedResp: false,
    // Section collapse state survives the full re-render that every tab
    // switch and copy click performs; undefined means open (the default).
    sectionOpen: {},
  };

  function close() {
    if (dlg.open) dlg.close();
  }

  // sectionAttr renders the open attribute for a collapsible section:
  // open unless the user collapsed it (state survives re-renders).
  function sectionAttr(name) {
    return state.sectionOpen[name] === false ? 'data-section="' + name + '"' : 'open data-section="' + name + '"';
  }

  function render() {
    const c = state.capture;
    if (!c) {
      dlg.innerHTML = `
        <div class="capture-empty">
          <p class="capture-empty-title">Capture not found</p>
          <p class="capture-empty-sub">The capture may have expired or was never recorded.</p>
          <button class="btn" data-close>Close</button>
        </div>`;
      dlg.querySelector("[data-close]").addEventListener("click", close);
      return;
    }

    const reqCt = getContentType(c.req_headers);
    const respCt = getContentType(c.resp_headers);
    const isReqJson = reqCt.includes("json");
    const isRespImage = isImageCT(respCt);
    const isRespText = isTextCT(respCt);
    const isRespJson = respCt.includes("json");
    const isSSE = respCt.includes("text/event-stream");

    const reqBodyRaw = decodeBody(c.req_body);
    const reqBodyPretty = isReqJson ? formatJson(reqBodyRaw) : reqBodyRaw;
    // Split the request body into its role-tagged parts (system prompt, each
    // message, tool calls, tool schemas) so a multi-part request can be read
    // piece by piece instead of as one JSON blob.
    const reqParts = isReqJson ? requestPartsFor(reqBodyRaw) : null;
    const reqTab = state.reqBodyTab === "parts" && !reqParts ? "pretty" : state.reqBodyTab;
    const reqDisplay = reqTab === "raw" ? reqBodyRaw : reqBodyPretty;
    const reqCopyText = reqTab === "parts" && reqParts ? requestPartsText(reqParts) : reqDisplay;

    const respBodyRaw = decodeBody(c.resp_body);
    const respBodyPretty = isRespJson ? formatJson(respBodyRaw) : respBodyRaw;
    // Streamed and buffered chat responses both split into the same
    // reasoning/content view; only the extraction differs.
    const respChat = isSSE && respBodyRaw ? parseSSEChat(respBodyRaw) : isRespJson ? responseChatFor(respBodyRaw) : null;
    const respDisplay = state.respBodyTab === "pretty" ? respBodyPretty : respBodyRaw;

    // Build body section
    function reqBodySection() {
      if (!reqBodyRaw) {
        return `<pre class="capture-pre capture-pre-empty">(empty)</pre>`;
      }
      const tabOptions = ["parts", "pretty", "raw"];
      if (!reqParts) tabOptions.shift();
      // Collapse/expand controls only make sense while the parts view is
      // showing; long contexts render dozens of blocks and all-open is a
      // scroll marathon.
      const partsControls =
        reqTab === "parts" && reqParts
          ? `<button class="capture-tab" data-parts="collapse">Collapse all</button>
             <button class="capture-tab" data-parts="expand">Expand all</button>`
          : "";
      const tabsHTML = isReqJson
        ? `<div class="capture-tab-row">
             <div class="capture-tab-group">${bodyTabsHTML(reqTab, tabOptions)}</div>
             ${partsControls}
             <button class="capture-tab" data-copy="req">${state.copiedReq ? "Copied!" : "Copy"}</button>
           </div>`
        : `<div class="capture-tab-row"><span></span><button class="capture-tab" data-copy="req">${state.copiedReq ? "Copied!" : "Copy"}</button></div>`;
      const body =
        reqTab === "parts" && reqParts
          ? requestPartsHTML(reqParts, { open: state.partsOpen !== false })
          : `<pre class="capture-pre">${escapeHtml(reqDisplay)}</pre>`;
      return `${tabsHTML}${body}`;
    }

    function respBodySection() {
      if (isRespImage && c.resp_body) {
        return `<div class="capture-image-wrap"><img src="${imageDataUrl(c.resp_body, respCt)}" alt="Response" /></div>`;
      }
      if (isSSE || isRespText) {
        const tabOptions = [];
        if (isSSE || respChat) tabOptions.push("chat");
        if (isRespJson) tabOptions.push("pretty");
        if (isSSE || isRespJson) tabOptions.push("raw");
        const tabsHTML =
          tabOptions.length > 0
            ? `<div class="capture-tab-row">
                 <div class="capture-tab-group">${bodyTabsHTML(state.respBodyTab, tabOptions)}</div>
                 <button class="capture-tab" data-copy="resp">${state.copiedResp ? "Copied!" : "Copy"}</button>
               </div>`
            : `<div class="capture-tab-row"><span></span><button class="capture-tab" data-copy="resp">${state.copiedResp ? "Copied!" : "Copy"}</button></div>`;

        let body;
        if (state.respBodyTab === "chat" && (isSSE || respChat)) {
          // Labels name where each value came from — the buffered parser
          // reports the exact field, streams report their delta source.
          const labels = isSSE
            ? { reasoning: "reasoning deltas", content: "content deltas" }
            : { reasoning: respChat?.reasoningPath || "reasoning", content: respChat?.contentPath || "content" };
          body = responseChatHTML(respChat ?? { reasoning: "", content: "" }, labels);
        } else {
          body = `<pre class="capture-pre">${escapeHtml(respDisplay || "(empty)")}</pre>`;
        }
        return tabsHTML + body;
      }
      if (respBodyRaw) {
        return `<div class="capture-binary">(binary data - ${escapeHtml(respCt || "unknown content type")})</div>`;
      }
      return `<pre class="capture-pre">(empty)</pre>`;
    }

    dlg.innerHTML = `
      <div class="capture-shell">
        <div class="capture-head">
          <h2>Capture <span class="capture-path">${escapeHtml(c.id)}${c.req_path ? ` · ${escapeHtml(c.req_path)}` : ""}</span></h2>
          <button class="capture-close" data-close>&times;</button>
        </div>
        <div class="capture-body">
          <details ${sectionAttr("reqHeaders")}>
            <summary class="capture-summary">Request Headers</summary>
            <div class="capture-scroll capture-scroll-short">${headersTable(c.req_headers)}</div>
          </details>
          <details ${sectionAttr("reqBody")}>
            <summary class="capture-summary">Request Body</summary>
            ${reqBodySection()}
          </details>
          <details ${sectionAttr("respHeaders")}>
            <summary class="capture-summary">Response Headers</summary>
            <div class="capture-scroll capture-scroll-short">${headersTable(c.resp_headers)}</div>
          </details>
          <details ${sectionAttr("respBody")}>
            <summary class="capture-summary">Response Body</summary>
            ${respBodySection()}
          </details>
        </div>
        <div class="capture-foot">
          ${state.activityID !== null
            ? `<button class="btn btn--danger" data-delete ${state.deleting ? "disabled" : ""}>${state.deleting ? "Deleting…" : "Delete"}</button>`
            : ""}
          <button class="btn" data-close>Close</button>
        </div>
      </div>
    `;

    dlg.querySelectorAll("[data-close]").forEach((btn) => btn.addEventListener("click", close));
    const deleteBtn = dlg.querySelector("[data-delete]");
    if (deleteBtn) {
      deleteBtn.addEventListener("click", async () => {
        if (state.deleting || state.activityID === null) return;
        if (!window.confirm("Delete this capture? The activity row stays, but the request/response body cannot be recovered.")) return;
        state.deleting = true;
        // Snapshotted: closing the dialog mid-delete nulls the state, but the
        // table should still learn the capture is gone.
        const activityID = state.activityID;
        const onDeleted = state.onDeleted;
        render();
        try {
          await deleteCapture(activityID);
          if (onDeleted) onDeleted(activityID);
          close();
        } catch (err) {
          state.deleting = false;
          console.error("Failed to delete capture:", err);
          window.alert("Failed to delete the capture. See the console for details.");
          render();
        }
      });
    }
    // Remember manual collapse/expand across the re-renders that tab
    // switches and copy clicks trigger.
    dlg.querySelectorAll("details[data-section]").forEach((d) => {
      d.addEventListener("toggle", () => {
        state.sectionOpen[d.getAttribute("data-section")] = d.open;
      });
    });
    dlg.querySelectorAll("[data-tab]").forEach((btn) => {
      btn.addEventListener("click", () => {
        const tab = btn.getAttribute("data-tab");
        // Determine if this is req or resp based on which section's tabs we're in
        // by checking parent context.
        const section = btn.closest("details");
        const summary = section?.querySelector(".capture-summary")?.textContent || "";
        if (summary.includes("Request")) state.reqBodyTab = tab;
        else state.respBodyTab = tab;
        render();
      });
    });
    dlg.querySelectorAll("[data-parts]").forEach((btn) => {
      btn.addEventListener("click", () => {
        state.partsOpen = btn.getAttribute("data-parts") === "expand";
        render();
      });
    });
    dlg.querySelectorAll("[data-copy]").forEach((btn) => {
      btn.addEventListener("click", async () => {
        const which = btn.getAttribute("data-copy");
        let text;
        if (which === "req") text = reqCopyText;
        else {
          if (state.respBodyTab === "chat" && (isSSE || respChat)) {
            const chat = respChat ?? { reasoning: "", content: "" };
            text = (chat.reasoning ? chat.reasoning + "\n\n" : "") + chat.content;
          } else {
            text = respDisplay;
          }
        }
        try {
          await navigator.clipboard.writeText(text);
          if (which === "req") {
            state.copiedReq = true;
            setTimeout(() => {
              state.copiedReq = false;
              render();
            }, 1500);
          } else {
            state.copiedResp = true;
            setTimeout(() => {
              state.copiedResp = false;
              render();
            }, 1500);
          }
          render();
        } catch {
          /* ignore */
        }
      });
    });
  }

  // defaultReqTab picks the landing tab for the request body: multi-part
  // prompts (system + messages + tool calls) open on the parts view, everything
  // else keeps the pretty JSON view.
  function defaultReqTab(capture) {
    const reqCt = getContentType(capture.req_headers);
    if (!reqCt.includes("json")) return "raw";
    const parts = requestPartsFor(decodeBody(capture.req_body));
    return parts && parts.parts.length > 1 ? "parts" : "pretty";
  }

  // defaultRespTab picks the landing tab for the response body: streamed and
  // buffered chat completions open on the split reasoning/content view, other
  // JSON keeps pretty, everything else raw.
  function defaultRespTab(capture, respCt) {
    if (respCt.includes("text/event-stream")) return "chat";
    if (!respCt.includes("json")) return "raw";
    return responseChatFor(decodeBody(capture.resp_body)) ? "chat" : "pretty";
  }

  function open(capture, opts = {}) {
    state.capture = capture;
    state.activityID = opts.activityID ?? null;
    state.onDeleted = opts.onDeleted ?? null;
    state.deleting = false;
    // Reset tabs based on content types
    if (capture) {
      const respCt = getContentType(capture.resp_headers);
      state.reqBodyTab = defaultReqTab(capture);
      state.respBodyTab = defaultRespTab(capture, respCt);
      state.copiedReq = false;
      state.copiedResp = false;
      // A fresh capture starts with every part expanded; collapse state is
      // per-capture, not carried across dialogs.
      state.partsOpen = undefined;
      state.sectionOpen = {};
    }
    render();
    if (!dlg.open) dlg.showModal();
  }

  dlg.addEventListener("close", () => {
    state.capture = null;
    state.activityID = null;
    state.onDeleted = null;
    state.deleting = false;
  });

  // Close on Escape is automatic for <dialog>; clicking backdrop closes too:
  dlg.addEventListener("click", (e) => {
    if (e.target === dlg) close();
  });

  return { open, close, destroy() {
    dlg.remove();
  }};
}
