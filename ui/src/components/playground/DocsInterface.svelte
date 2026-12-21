<script lang="ts">
  import { onMount } from "svelte";
  import { hasListedModels, models, playgroundModels } from "../../stores/api";
  import { persistentStore } from "../../stores/persistent";
  import { showGenerationStats } from "../../stores/generationStats";
  import { streamChatCompletion, type ToolDefinition } from "../../lib/chatApi";
  import { combineGenerationStats, currentStats, markCancelled, startTracking, trackChunk } from "../../lib/generationStats";
  import { runAgent, sanitizeMessages, DEFAULT_MAX_ITERATIONS } from "../../lib/agentLoop";
  import { fetchToolDefinitions, callTool, friendlyToolName } from "../../lib/agentTools";
  import { currentRoute } from "../../stores/route";
  import { managerKeyPath } from "../../lib/manager";
  import { createCatalogTurn, catalogMessages, catalogTool } from "../../lib/managerAgent";
  import { DOCS_AGENT_SYSTEM_PROMPT } from "../../lib/prompts/docsAgent";
  import { pickSuggestions } from "../../lib/prompts/docsSuggestions";
  import { docsAgentStreaming } from "../../stores/playgroundActivity";
  import { getTextContent, type ChatMessage, type GenerationStats } from "../../lib/types";
  import { isSubmitEnter } from "../../lib/ime";
  import ChatMessageComponent from "./ChatMessage.svelte";
  import type { WorkItem } from "./AgentWork.svelte";
  import ModelSelector from "./ModelSelector.svelte";
  import ChatComposer from "./ChatComposer.svelte";
  import EmptyState from "../EmptyState.svelte";
  import { RefreshCw, SquarePen, TriangleAlert, X } from "@lucide/svelte";
  import HistoryMenu from "./HistoryMenu.svelte";
  import { createChatHistory } from "../../stores/chatHistory";
  import { useConversation } from "../../lib/hooks/conversation.svelte";
  import { Button } from "$lib/components/ui/button/index.js";
  import { supportChatOpen, supportChatUnread } from "../../stores/supportChat";
  import { fetchManualPlacement } from "../../stores/manualPlacement";
  import {
    chooseLoadedToolModel,
    composeSupportMessages,
    limitSupportToolResult,
    placementShowsQueuedModel,
    trimSupportHistory,
  } from "../../lib/supportChatModel";

  /**
   * The Docs Agent: a fixed agentic client for llama-swap's own documentation
   * tools. This is the whole of the Help page; routes/Help.svelte only frames
   * it. It sits among the playground components because it is built from them
   * -- the same chat message, model selector and textarea -- not because Help
   * is a playground tab. It stopped being one.
   *
   * Unlike the Chat tab this exposes no settings. The prompt and tool set are
   * the thing being shipped -- they are tuned together against
   * evals/docs-agent, and a user who turns one of them down just gets worse
   * answers with no way to tell why. Sampling params are left unset so the
   * server's own defaults apply. The only choice left is the model.
   */

  const selectedModelStore = persistentStore<string>("playground-docs-model", "");

  /** Context length for the model selected when an agent iteration begins. */
  function selectedContextLength(): number | undefined {
    const id = $selectedModelStore;
    return $playgroundModels.find((model) => model.id === id || model.aliases?.includes(id))?.context_length;
  }

  // The model is the only setting this page has, so it is all a saved
  // conversation brings back. sanitizeMessages prunes tool calls a reload or
  // cancel left unanswered; sending one of those upstream is a hard 400, which
  // reads to the user as a chat that is broken and will not recover.
  const history = createChatHistory<{ model: string }>({
    namespace: "docs",
    legacyKeys: ["playground-docs-messages"],
    defaultLimit: 1,
    sanitize: sanitizeMessages,
  });

  let messages = $state<ChatMessage[]>([]);
  // Drawn once per empty chat rather than derived: a list that recomputed
  // would reshuffle under the reader's cursor.
  let suggestions = $state(pickSuggestions());
  let userInput = $state("");
  let isStreaming = $state(false);
  let isQueued = $state(false);
  let responseStarted = $state(false);
  let pageContextEnabled = $state(true);
  let modelSelectionTouched = $state(false);
  let isReasoning = $state(false);
  let reasoningStartTime = $state<number>(0);
  let abortController = $state<AbortController | null>(null);
  let messagesContainer: HTMLDivElement | undefined = $state();
  let inputRef: HTMLTextAreaElement | null = $state(null);

  let userScrolledUp = $state(false);

  let docsTools = $state<ToolDefinition[]>([]);
  let catalog = $state(false);
  let signedIn = $derived($currentRoute === "/help" && !!sessionStorage.getItem(managerKeyPath));
  let toolDefs = $derived(catalog ? [catalogTool] : docsTools);
  let pageContextRoute = $derived($currentRoute || "/");
  let pageContextModel = $derived.by(() => {
    const route = pageContextRoute.replace(/\/$/, "");
    return [...$models].sort((a, b) => b.id.length - a.id.length).find((model) =>
      route.endsWith(`/models/${encodeURIComponent(model.id)}`) || route.endsWith(`/models/${model.id}`)
    )?.id;
  });
  let pageContextSummary = $derived(pageContextModel ? `${pageContextRoute} · ${pageContextModel}` : pageContextRoute);
  let visibleSuggestions = $derived.by(() => {
    if (messages.length > 0 || !pageContextEnabled) return suggestions;
    const route = pageContextRoute.toLowerCase();
    const question = route.includes("/models/") ? "Why is this model waiting or using this GPU?"
      : route.includes("/manager") ? "What do my Model Manager tasks mean?"
      : route.includes("/settings") ? "Which settings affect model loading and request routing?"
      : route.includes("/activity") ? "What do the recent request errors tell me?"
      : "What is happening on each GPU right now?";
    return [{ number: 0, question }, ...suggestions.slice(0, 2)];
  });
  let toolsLoaded = $state(false);
  let agentNotice = $state<string | null>(null);
  let showJinjaHint = $state(false);
  let announcement = $derived.by(() => {
    if (isStreaming) return "";
    const last = messages.at(-1);
    return last?.role === "assistant" ? `Support reply: ${getTextContent(last.content).slice(0, 240)}` : "";
  });

  type DisplayMessage =
    | { kind: "message"; message: ChatMessage & { role: "user" | "system" }; idx: number }
    | {
        kind: "agent";
        content: string;
        workItems: WorkItem[];
        stats?: GenerationStats;
        toolCallCount: number;
        finalAssistantIdx: number;
        userMessageIdx: number | undefined;
        isCurrent: boolean;
        interrupted?: "error" | "cancelled";
      };

  // name -> friendly label, so tool-call cards can show it without re-deriving.
  let toolLabels = $derived(
    new Map(toolDefs.map((t) => [t.function.name, friendlyToolName(t.function.name, t.function.title)]))
  );

  // A complete agent response can include several model turns and tool calls.
  // Keep that contiguous run in one card so its reasoning, work, and answer
  // read as a single response.
  let displayMessages = $derived.by<DisplayMessage[]>(() => {
    const display: DisplayMessage[] = [];

    for (let idx = 0; idx < messages.length;) {
      const message = messages[idx];
      if (message.role !== "assistant") {
        // Tool results are consumed with the preceding assistant turn. An
        // orphaned result cannot occur in a valid agent conversation.
        if (message.role === "user" || message.role === "system") {
          display.push({ kind: "message", message: message as ChatMessage & { role: "user" | "system" }, idx });
        }
        idx++;
        continue;
      }

      let userMessageIdx: number | undefined;
      for (let messageIdx = idx - 1; messageIdx >= 0; messageIdx--) {
        if (messages[messageIdx].role === "user") {
          userMessageIdx = messageIdx;
          break;
        }
      }

      const group: { message: ChatMessage; idx: number }[] = [];
      while (idx < messages.length && (messages[idx].role === "assistant" || messages[idx].role === "tool")) {
        group.push({ message: messages[idx], idx });
        idx++;
      }

      const calls = new Map<string, string>();
      for (const { message } of group) {
        for (const call of message.tool_calls ?? []) calls.set(call.id, call.function.arguments);
      }

      const assistantTurns = group.filter(({ message }) => message.role === "assistant");
      const finalAssistantIdx = assistantTurns[assistantTurns.length - 1].idx;
      display.push({
        kind: "agent",
        content: assistantTurns
          .map(({ message }) => getTextContent(message.content))
          .filter((content) => content.trim())
          .join("\n\n"),
        workItems: group.flatMap<WorkItem>(({ message, idx: messageIdx }) => {
          if (message.role === "assistant") {
            const reasoning = message.reasoning_content ?? "";
            return reasoning
              ? [{
                  kind: "reasoning" as const,
                  content: reasoning,
                  tokens: message.stats?.reasoning?.tokens,
                  approxTokens: message.stats?.reasoning?.approxTokens,
                  durationMs: message.reasoningTimeMs,
                  running: isReasoning && messageIdx === messages.length - 1,
                }]
              : [];
          }
          return [{
            kind: "tool" as const,
            name: message.name ?? "",
            label: toolLabels.get(message.name ?? "") ?? friendlyToolName(message.name ?? ""),
            args: calls.get(message.tool_call_id ?? "") ?? "",
            content: getTextContent(message.content),
            ok: message.toolOk,
            durationMs: message.toolDurationMs ?? 0,
            running: message.toolOk === undefined,
          }];
        }),
        stats: combineGenerationStats(
          assistantTurns.flatMap(({ message }) => message.stats ? [message.stats] : [])
        ),
        toolCallCount: group.filter(({ message }) => message.role === "tool").length,
        finalAssistantIdx,
        userMessageIdx,
        isCurrent: finalAssistantIdx === messages.length - 1,
        // A cancel can land on a tool result, so check the whole run.
        interrupted: group.findLast(({ message }) => message.interrupted)?.message.interrupted,
      });
    }

    return display;
  });

  /** The first model turn after a user message processed that user's prompt. */
  function promptStatsFor(idx: number) {
    if (!$showGenerationStats) return undefined;
    for (let messageIdx = idx + 1; messageIdx < messages.length; messageIdx++) {
      const message = messages[messageIdx];
      if (message.role === "user") return undefined;
      if (message.role === "assistant") return message.stats;
    }
    return undefined;
  }

  onMount(() => {
    fetchToolDefinitions()
      .then((defs) => (docsTools = defs))
      .catch(() => (docsTools = []))
      .finally(() => (toolsLoaded = true));
  });

  $effect(() => {
    docsAgentStreaming.set(isStreaming);
  });

  let wasStreaming = $state(false);
  $effect(() => {
    if (wasStreaming && !isStreaming) {
      inputRef?.focus();
    }
    wasStreaming = isStreaming;
  });

  function handleMessagesScroll() {
    if (!messagesContainer) return;
    const { scrollTop, scrollHeight, clientHeight } = messagesContainer;
    // Consider "at bottom" if within 40px of the bottom
    userScrolledUp = scrollHeight - scrollTop - clientHeight > 40;
  }

  // Auto-scroll when messages change — skip if user scrolled up
  $effect(() => {
    if (messages.length > 0 && messagesContainer && !userScrolledUp) {
      messagesContainer.scrollTo({
        top: messagesContainer.scrollHeight,
        behavior: isStreaming ? "instant" : "smooth",
      });
    }
  });

  const conversation = useConversation<{ model: string }>({
    history,
    getMessages: () => messages,
    setMessages: (next) => (messages = next),
    getSettings: () => ({ model: $selectedModelStore }),
    applySettings: (settings) => selectedModelStore.set(settings.model),
    isStreaming: () => isStreaming,
  });

  let canSend = $derived(Boolean($selectedModelStore) && (!catalog || signedIn) && toolDefs.length > 0 && !isStreaming && !conversation.loading);
  let selectedModelReady = $derived($models.some((model) =>
    model.state === "ready" && (model.id === $selectedModelStore || model.aliases?.includes($selectedModelStore))
  ));

  $effect(() => {
    if (modelSelectionTouched || messages.length > 0 || isStreaming || conversation.loading || !$models.length || !$playgroundModels.length) return;
    const preferred = chooseLoadedToolModel($playgroundModels, $models, $selectedModelStore);
    if (preferred && preferred !== $selectedModelStore) selectedModelStore.set(preferred);
  });

  function selectHistory(id: string) {
    void conversation.open(id).then((ok) => {
      if (!ok) return;
      suggestions = pickSuggestions();
      isReasoning = false;
      reasoningStartTime = 0;
      agentNotice = null;
      showJinjaHint = false;
      userScrolledUp = false;
    });
  }

  async function sendMessage() {
    const trimmedInput = userInput.trim();
    if (!trimmedInput || !canSend) return;

    userScrolledUp = false;
    messages = [...messages, { role: "user", content: trimmedInput }];
    userInput = "";

    await regenerateFromIndex(messages.length - 1);
  }

  function ask(question: string) {
    if (!canSend) return;
    userInput = question;
    void sendMessage();
  }

  function refreshSuggestions() {
    suggestions = pickSuggestions();
  }

  function cancelStreaming() {
    abortController?.abort();
  }

  function newChat() {
    if (isStreaming) {
      cancelStreaming();
    }
    void conversation.newChat();
    suggestions = pickSuggestions();
    isReasoning = false;
    reasoningStartTime = 0;
    agentNotice = null;
    showJinjaHint = false;
  }

  /** Merges a patch into the last message. */
  function patchLast(patch: Partial<ChatMessage>) {
    messages = messages.map((msg, i) => (i === messages.length - 1 ? { ...msg, ...patch } : msg));
  }

  function lastText(): string {
    const last = messages[messages.length - 1];
    return typeof last?.content === "string" ? last.content : "";
  }

  /** Applies a streamed delta to the in-progress assistant message. */
  function appendDelta(kind: "content" | "reasoning", text: string) {
    if (kind === "reasoning") {
      if (!isReasoning) {
        isReasoning = true;
        reasoningStartTime = Date.now();
      }
      const last = messages[messages.length - 1];
      patchLast({ reasoning_content: (last?.reasoning_content || "") + text });
      return;
    }

    // The first content delta ends the reasoning phase.
    if (isReasoning) {
      patchLast({ reasoningTimeMs: Date.now() - reasoningStartTime });
      isReasoning = false;
    }
    patchLast({ content: lastText() + text });
  }

  function appendError(message: string) {
    patchLast({ content: lastText() + `\n\n**Error:** ${message}`, interrupted: "error" });
  }

  function handleTurnError(error: unknown) {
    if (error instanceof Error && error.name === "AbortError") {
      // Cancelled by the user: keep the partial response.
      if (isReasoning && reasoningStartTime > 0) {
        patchLast({ reasoningTimeMs: Date.now() - reasoningStartTime });
      }
      patchLast({ interrupted: "cancelled" });
      return;
    }
    appendError(error instanceof Error ? error.message : "An error occurred");
  }

  /** The conversation to send, with the Docs Agent's prompt prepended. */
  function requestMessages(): ChatMessage[] {
    const request: ChatMessage[] = catalog ? catalogMessages(messages.slice(0, -1)) : [
      { role: "system", content: DOCS_AGENT_SYSTEM_PROMPT },
      ...messages.slice(0, -1), // everything but the empty placeholder
    ];
    const context = pageContextEnabled
      ? `Current llama-swap UI page context (read-only, supplied by the user interface): route ${pageContextRoute}${pageContextModel ? `; open model ${pageContextModel}` : ""}. Use this only to make suggestions relevant. Do not infer hidden data from it.`
      : undefined;
    return composeSupportMessages(request, context);
  }

  async function monitorQueueStatus(signal: AbortSignal): Promise<void> {
    while (!signal.aborted && isStreaming && !responseStarted) {
      try {
        const placement = await fetchManualPlacement();
        if (!placement || signal.aborted || responseStarted) return;
        isQueued = placementShowsQueuedModel($selectedModelStore, $playgroundModels, placement);
        if (isQueued) return;
      } catch {
        return;
      }
      await new Promise<void>((resolve) => window.setTimeout(resolve, 500));
    }
  }

  async function regenerateFromIndex(idx: number) {
    // Remove all messages after the edited user message
    messages = messages.slice(0, idx + 1);

    // Add empty assistant message for the new response
    messages = [...messages, { role: "assistant", content: "" }];

    isStreaming = true;
    isQueued = false;
    responseStarted = false;
    isReasoning = false;
    reasoningStartTime = 0;
    agentNotice = null;
    abortController = new AbortController();
    void monitorQueueStatus(abortController.signal);

    try {
      await runAgentTurn(abortController.signal);
    } catch (error) {
      handleTurnError(error);
    } finally {
      isStreaming = false;
      isQueued = false;
      isReasoning = false;
      abortController = null;
      if (!$supportChatOpen) supportChatUnread.set(true);
    }
  }

  async function runAgentTurn(signal: AbortSignal) {
    const tools = toolDefs;
    const invokeTool = catalog ? createCatalogTurn() : callTool;
    const deps = {
      streamChat: async function* (msgs: ChatMessage[], sig: AbortSignal) {
        const tracker = startTracking(performance.now(), selectedContextLength());
        const ticker = window.setInterval(() => {
          patchLast({ stats: currentStats(tracker, performance.now(), true) });
        }, 200);

        try {
          const boundedMessages = trimSupportHistory(msgs, selectedContextLength(), tools);
          for await (const chunk of streamChatCompletion($selectedModelStore, boundedMessages, sig, {
            endpoint: "v1/chat/completions" as const,
            tools,
            // Keep llama-server's per-chunk timings on for every agent
            // iteration, including tool-call turns.
            timingsPerToken: true,
          })) {
            const now = performance.now();
            trackChunk(tracker, chunk, now);
            patchLast({ stats: currentStats(tracker, now, true) });
            yield chunk;
          }
        } catch (error) {
          if (error instanceof Error && error.name === "AbortError") markCancelled(tracker);
          throw error;
        } finally {
          window.clearInterval(ticker);
          if (sig.aborted) markCancelled(tracker);
          patchLast({ stats: currentStats(tracker, performance.now(), false) });
        }
      },
      callTool: async (name: string, args: unknown, sig: AbortSignal) => {
        const result = await invokeTool(name, args, sig);
        return { ...result, text: limitSupportToolResult(result.text) };
      },
    };

    let sawToolCall = false;

    for await (const event of runAgent(requestMessages(), deps, {
      maxIterations: catalog ? 8 : DEFAULT_MAX_ITERATIONS,
      signal,
    })) {
      switch (event.type) {
        case "iteration":
          // The initial placeholder is created before the loop starts. Later
          // iterations start only after all tool results, keeping parallel
          // calls together without empty assistant turns between them.
          if (event.n > 1) {
            messages = [...messages, { role: "assistant", content: "" }];
          }
          break;

        case "content":
        case "reasoning":
          responseStarted = true;
          isQueued = false;
          appendDelta(event.type === "content" ? "content" : "reasoning", event.delta);
          break;

        case "assistant_end":
          if (isReasoning) {
            patchLast({ reasoningTimeMs: Date.now() - reasoningStartTime });
            isReasoning = false;
          }
          patchLast({ tool_calls: event.message.tool_calls });
          if (event.message.tool_calls?.length) {
            sawToolCall = true;
          } else if (!sawToolCall) {
            // llama.cpp without --jinja (default on recent builds, but not
            // older ones) ignores `tools` entirely and answers in prose, with
            // no error anywhere. Catch the shape of that.
            showJinjaHint = looksLikeUnparsedToolCall(getTextContent(event.message.content));
          }
          break;

        case "tool_start":
          responseStarted = true;
          isQueued = false;
          messages = [
            ...messages,
            { role: "tool", tool_call_id: event.call.id, name: event.call.function.name, content: "" },
          ];
          break;

        case "tool_end":
          patchLast(event.message);
          break;

        case "max_iterations":
          agentNotice =
            `Stopped after ${event.n} tool ${event.n === 1 ? "round" : "rounds"}. ` +
            `Send another message to continue.`;
          break;

        case "error":
          appendError(event.message);
          break;

        case "done":
          if (event.reason === "aborted") patchLast({ interrupted: "cancelled" });
          break;
      }
    }

    // A final turn that produced nothing can leave the trailing placeholder
    // empty. A cancelled one is kept so the card can offer a retry.
    const last = messages[messages.length - 1];
    if (last?.role === "assistant" && !last.interrupted && !last.tool_calls?.length && !last.reasoning_content && lastText() === "") {
      messages = messages.slice(0, -1);
    }
  }

  function looksLikeUnparsedToolCall(text: string): boolean {
    return toolDefs.some(
      (tool) => text.includes(`"${tool.function.name}"`) || text.includes(`${tool.function.name}(`)
    );
  }

  async function editMessage(idx: number, newContent: string) {
    if (!canSend) return;

    messages = messages.map((msg, i) => (i === idx ? { ...msg, content: newContent } : msg));
    await regenerateFromIndex(idx);
  }

  function handleKeyDown(event: KeyboardEvent) {
    if (isSubmitEnter(event)) {
      event.preventDefault();
      sendMessage();
    }
  }
</script>

<div class="flex h-full flex-col">
  <div class="sr-only" aria-live="polite" aria-atomic="true">{announcement}</div>
  <!-- Model selector and controls -->
  <div class="mb-3 shrink-0">
    <div class="flex gap-2">
      <HistoryMenu {history} disabled={isStreaming} onSelect={selectHistory} onCleared={conversation.detach} />
      <ModelSelector
        bind:value={$selectedModelStore}
        placeholder="Select a tool-capable model..."
        disabled={isStreaming}
        match={{ capabilities: ["function_calling"] }}
        onchange={() => (modelSelectionTouched = true)}
      />
      <Button variant="outline" class="shrink-0" onclick={newChat} disabled={messages.length === 0 && !isStreaming} title="New chat">
        <SquarePen />
        <span class="hidden sm:inline">New Chat</span>
      </Button>
    </div>
    {#if $selectedModelStore && $models.length > 0 && !selectedModelReady}
      <p class="text-muted-foreground mt-2 text-xs" role="status">
        {$selectedModelStore} is not loaded. Sending a request will ask llama-swap to load it; it may wait for capacity.
      </p>
    {/if}
    <div class="mt-2 flex flex-wrap items-center gap-2 text-xs">
      <label class="flex items-center gap-1.5">
        <input type="checkbox" bind:checked={pageContextEnabled} />
        Use page context
      </label>
      {#if pageContextEnabled}<span class="text-muted-foreground" title={pageContextSummary}>Page: {pageContextSummary}</span>{/if}
    </div>
    <div class="mt-2 flex flex-wrap items-center gap-2 text-xs">
      <label class="flex items-center gap-2 font-medium">
        <input type="checkbox" bind:checked={catalog} disabled={isStreaming || (!signedIn && !catalog)} />
        Model Manager
      </label>
      {#if !signedIn}
        <a class="text-muted-foreground underline" href="#/manager">Sign in to browse Hugging Face</a>
      {:else if catalog}
        <span class="text-muted-foreground">Read only · Search terms go to Hugging Face.</span>
      {/if}
    </div>
  </div>

  {#if !$hasListedModels}
    <EmptyState message="No models configured. Add models to your configuration to start chatting." />
  {:else if toolsLoaded && toolDefs.length === 0}
    <EmptyState
      full
      message="This server has no documentation indexed, so the docs tools are unavailable."
    />
  {:else}
    <!-- Messages area -->
    <div
      class="mb-3 flex-1 overflow-y-auto px-1 sm:px-2"
      bind:this={messagesContainer}
      onscroll={handleMessagesScroll}
    >
      {#if messages.length === 0 && conversation.loading}
        <!-- restoring the last conversation: no suggestions flash -->
      {:else if messages.length === 0 && catalog}
        <EmptyState full>
          <div class="space-y-3 text-center text-sm">
            <p>Find GGUF models on Hugging Face and compare download sizes.</p>
            <Button variant="outline" disabled={!canSend} onclick={() => ask("List Qwen4 GGUF models on Hugging Face.")}>
              Find Qwen4 models
            </Button>
          </div>
        </EmptyState>
      {:else if messages.length === 0}
        <EmptyState full>
          <div class="w-full max-w-xl px-4 text-center">
            <p class="text-foreground text-sm font-medium">Ask llama-swap about llama-swap</p>
            <p class="mt-1 text-sm">
              Choose a topic below or ask a question to get started.
            </p>
            <div class="mt-4 flex flex-col gap-2">
              {#each visibleSuggestions as suggestion (suggestion.number)}
                <button
                  type="button"
                  class="hover:bg-muted/70 disabled:hover:bg-transparent min-h-14 rounded-md border px-3 py-2 text-left text-sm transition-colors disabled:opacity-50"
                  disabled={!canSend}
                  onclick={() => ask(suggestion.question)}
                >
                  <!-- The number is the topic's place in the pool, not this
                       button's place on screen, so it stays muted: it labels
                       the question rather than competing with it. -->
                {#if suggestion.number > 0}<span class="text-muted-foreground tabular-nums">#{suggestion.number}.</span>{/if}
                  {suggestion.question}
                </button>
              {/each}
            </div>
            <div class="mt-2 flex justify-end">
              <Button
                variant="ghost"
                size="sm"
                class="text-muted-foreground"
                onclick={refreshSuggestions}
              >
                <RefreshCw />
                Refresh topics
              </Button>
            </div>
            {#if !$selectedModelStore}
              <p class="mt-3 text-xs">Select a model to get started.</p>
            {/if}
          </div>
        </EmptyState>
      {:else}
        <div class="mx-auto w-full max-w-3xl py-2">
        {#each displayMessages as item, idx (idx)}
          {#if item.kind === "agent"}
            <ChatMessageComponent
              role="assistant"
              content={item.content}
              workItems={item.workItems}
              isStreaming={isStreaming && item.isCurrent}
              isQueued={isQueued && item.isCurrent}
              isReasoning={isReasoning && item.isCurrent}
              stats={$showGenerationStats ? item.stats : undefined}
              statsLive={isStreaming && item.isCurrent && $showGenerationStats}
              toolCallCount={item.toolCallCount}
              interrupted={item.interrupted}
              onRegenerate={!isStreaming && !conversation.loading && item.userMessageIdx !== undefined
                ? () => regenerateFromIndex(item.userMessageIdx!)
                : undefined}
            />
          {:else}
            <ChatMessageComponent
              role={item.message.role}
              content={item.message.content}
              reasoning_content={item.message.reasoning_content}
              reasoningTimeMs={item.message.reasoningTimeMs}
              stats={item.message.role === "user" ? promptStatsFor(item.idx) : undefined}
              statsLive={item.message.role === "user" && isStreaming && $showGenerationStats}
              onEdit={item.message.role === "user" ? (newContent) => editMessage(item.idx, newContent) : undefined}
            />
          {/if}
        {/each}

        {#if agentNotice}
          <div class="text-muted-foreground bg-muted/40 mb-2 rounded-md border px-3 py-2 text-xs">
            {agentNotice}
          </div>
        {/if}
        </div>
      {/if}
    </div>

    <!-- Input area -->
    <div class="mx-auto w-full max-w-3xl shrink-0 px-1 sm:px-2">
      {#if showJinjaHint}
        <div class="mb-2 flex items-start gap-2 rounded-md border border-amber-500/40 bg-amber-500/10 p-2 text-xs">
          <TriangleAlert class="mt-0.5 size-4 shrink-0 text-amber-600 dark:text-amber-400" />
          <div class="min-w-0 flex-1">
            The model described a tool call instead of making one. Recent llama-server
            builds enable <code class="font-mono">--jinja</code> by default, but older ones
            need it added explicitly. See the
            <span class="font-mono">guides/model-runtime/writing-cmd</span> guide — ask about it here.
          </div>
          <Button variant="ghost" size="icon-sm" onclick={() => (showJinjaHint = false)} title="Dismiss">
            <X class="size-3" />
          </Button>
        </div>
      {/if}

      <ChatComposer
        bind:ref={inputRef}
        bind:value={userInput}
        placeholder="Ask about llama-swap..."
        onkeydown={handleKeyDown}
        disabled={isStreaming || conversation.loading || !$selectedModelStore}
        streaming={isStreaming}
        canSend={Boolean(userInput.trim()) && canSend}
        onsend={sendMessage}
        onstop={cancelStreaming}
      />
    </div>
  {/if}
</div>
