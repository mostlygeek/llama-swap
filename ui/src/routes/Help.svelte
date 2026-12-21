<script lang="ts">
  import { onMount, tick } from "svelte";
  import { replace } from "svelte-spa-router";
  import { CircleQuestionMark, Minus, X } from "@lucide/svelte";
  import { currentRoute } from "../stores/route";
  import { openSupportChat, supportChatFrame, supportChatOpen, supportChatUnread } from "../stores/supportChat";
  import DocsInterface from "../components/playground/DocsInterface.svelte";
  import { refreshPlaygroundModels } from "$lib/hooks/playground-models.svelte";

  refreshPlaygroundModels();

  let toggleButton: HTMLButtonElement | undefined = $state();
  let panel: HTMLElement | undefined = $state();
  let dragStart: { x: number; y: number; right: number; bottom: number } | undefined = $state();
  let previousRoute = "";
  let returnRoute = "/";
  let fullPage = $derived($currentRoute === "/help");
  let frame = $derived.by(() => {
    const saved = $supportChatFrame ?? { width: 400, height: 600, right: 24, bottom: 24 };
    const numberOr = (value: number, fallback: number) => Number.isFinite(value) ? value : fallback;
    return {
      width: Math.min(720, Math.max(340, numberOr(saved.width, 400))),
      height: Math.min(900, Math.max(420, numberOr(saved.height, 600))),
      right: Math.max(0, numberOr(saved.right, 24)),
      bottom: Math.max(0, numberOr(saved.bottom, 24)),
    };
  });

  $effect(() => {
    const route = $currentRoute;
    if (route !== previousRoute) {
      if (route === "/help") returnRoute = previousRoute || "/";
      previousRoute = route;
      if (route === "/help") openSupportChat();
    }
  });

  function startDrag(event: PointerEvent) {
    if (fullPage || (event.target instanceof Element && event.target.closest("button"))) return;
    dragStart = { x: event.clientX, y: event.clientY, right: frame.right, bottom: frame.bottom };
    (event.currentTarget as HTMLElement).setPointerCapture(event.pointerId);
  }

  function moveDrag(event: PointerEvent) {
    if (!dragStart) return;
    supportChatFrame.set({
      ...frame,
      right: Math.max(0, Math.min(window.innerWidth - 180, dragStart.right - (event.clientX - dragStart.x))),
      bottom: Math.max(0, Math.min(window.innerHeight - 80, dragStart.bottom - (event.clientY - dragStart.y))),
    });
  }

  function stopDrag() {
    dragStart = undefined;
  }

  function saveSize() {
    if (!panel || fullPage) return;
    const rect = panel.getBoundingClientRect();
    if (Math.abs(rect.width - frame.width) > 2 || Math.abs(rect.height - frame.height) > 2) {
      supportChatFrame.set({ ...frame, width: rect.width, height: rect.height });
    }
  }

  async function minimize() {
    supportChatOpen.set(false);
    if (fullPage) await replace(returnRoute);
    await tick();
    toggleButton?.focus();
  }

  function handleKeyDown(event: KeyboardEvent) {
    if (event.key !== "Escape" || !$supportChatOpen || event.defaultPrevented) return;
    if (!panel?.contains(document.activeElement)) return;
    const anotherOverlayIsOpen = [...document.querySelectorAll<HTMLElement>(
      'dialog[open], [role="dialog"], [role="menu"], [role="listbox"]'
    )].some((element) => {
      if (element === panel || element.closest("#support-chat")) return false;
      if (element.getAttribute("data-state") === "closed" || element.getAttribute("aria-hidden") === "true") return false;
      return element.getClientRects().length > 0 && getComputedStyle(element).visibility !== "hidden";
    });
    if (!anotherOverlayIsOpen) {
      event.preventDefault();
      void minimize();
    }
  }

  onMount(() => {
    window.addEventListener("keydown", handleKeyDown);
    return () => window.removeEventListener("keydown", handleKeyDown);
  });
</script>

<div
  id="support-chat"
  bind:this={panel}
  role="dialog"
  aria-modal="false"
  aria-label="Support chat"
  aria-hidden={!$supportChatOpen}
  hidden={!$supportChatOpen}
  inert={!$supportChatOpen}
  tabindex="-1"
  class="support-window overflow-hidden rounded-xl border bg-background shadow-2xl"
  class:support-expanded={fullPage}
  style={!fullPage ? `width:min(${frame.width}px, calc(100vw - 2rem));height:min(${frame.height}px, calc(100dvh - 2rem));right:${frame.right}px;bottom:${frame.bottom}px` : undefined}
  onpointerup={saveSize}
>
  <header
    role="group"
    aria-label="Support chat title bar"
    class="flex h-11 shrink-0 touch-none items-center gap-2 border-b bg-card px-3"
    class:cursor-move={!fullPage}
    onpointerdown={startDrag}
    onpointermove={moveDrag}
    onpointerup={stopDrag}
  >
    <CircleQuestionMark class="size-4 shrink-0" />
    <h2 class="min-w-0 flex-1 truncate text-sm font-semibold">Support chat</h2>
    <button
      type="button"
      class="inline-flex size-8 shrink-0 items-center justify-center rounded-md hover:bg-muted focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
      aria-label="Close support chat"
      title="Minimize"
      onclick={minimize}
    ><Minus class="size-4 max-[640px]:hidden" /><X class="hidden size-4 max-[640px]:block" /></button>
  </header>
  <div class="min-h-0 flex-1 overflow-hidden p-3">
    <DocsInterface />
  </div>
</div>

{#if !$supportChatOpen}
  <button
    bind:this={toggleButton}
    type="button"
    class="support-launcher fixed bottom-6 right-6 z-40 inline-flex size-14 items-center justify-center rounded-full bg-primary text-primary-foreground shadow-lg outline-none hover:bg-primary/90 focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2"
    aria-label={$supportChatUnread ? "Open support chat, new reply" : "Open support chat"}
    aria-controls="support-chat"
    title="Support chat"
    onclick={openSupportChat}
  >
    <CircleQuestionMark class="size-6" />
    {#if $supportChatUnread}<span class="absolute -right-0.5 -top-0.5 size-4 rounded-full border-2 border-background bg-destructive" aria-label="New reply"></span>{/if}
  </button>
{/if}

<style>
  .support-window {
    display: flex;
    flex-direction: column;
  }

  .support-window[hidden] {
    display: none;
  }

  .support-window:not(.support-expanded) {
    position: fixed;
    z-index: 40;
    resize: both;
    min-width: 340px;
    min-height: 420px;
    max-width: calc(100vw - 2rem);
    max-height: calc(100dvh - 2rem);
  }

  .support-expanded {
    position: absolute;
    z-index: 20;
    inset: 0;
    width: auto;
    height: auto;
    border-radius: 0.75rem;
  }

  @media (max-width: 640px) {
    .support-window:not(.support-expanded) {
      inset: 0;
      width: 100vw !important;
      height: 100dvh !important;
      max-width: none;
      max-height: none;
      min-width: 0;
      min-height: 0;
      border-radius: 0;
      resize: none;
    }

    .support-launcher {
      display: none;
    }
  }
</style>
