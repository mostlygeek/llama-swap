<script lang="ts">
  import { onMount, type Snippet } from "svelte";
  import { KeyRound, Loader2 } from "@lucide/svelte";
  import { Button } from "$lib/components/ui/button/index.js";
  import { Input } from "$lib/components/ui/input/index.js";
  import { acceptSession, checkSession, isAuthRejection, loginRequired, renewOnActivity, signIn, signedIn } from "$lib/uiAuth";
  import { appTitle, connectionState, initSystemThemeListener, isDarkMode, themeName } from "../stores/theme";

  let { children }: { children: Snippet } = $props();

  let checking = $state(true);
  let unavailable = $state(false);
  let submitting = $state(false);
  let error = $state("");
  let opened = $state(false);

  async function check() {
    checking = true;
    unavailable = false;
    try {
      const response = await checkSession(true);
      if (response.ok) {
        opened = true;
        acceptSession();
      }
      else unavailable = !isAuthRejection(response);
    } catch {
      unavailable = true;
    } finally {
      checking = false;
    }
  }

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    if (submitting) return;
    const form = event.currentTarget as HTMLFormElement;
    const key = String(new FormData(form).get("password") ?? "").trim();
    if (!key) {
      error = "Enter an API key.";
      return;
    }
    error = "";
    submitting = true;
    try {
      const response = await signIn(key);
      if (response.ok) {
        opened = true;
        acceptSession();
      } else if (isAuthRejection(response)) {
        error = "Access denied. Check your API key and try again.";
      } else if (response.status === 429) {
        error = "Too many sign-in attempts. Wait a moment and try again.";
      } else if (response.status === 400) {
        error = "This API key is too long for a browser session.";
      } else {
        error = "Could not sign in. Try again.";
      }
    } catch {
      error = "Could not reach llama-swap. Try again.";
    } finally {
      submitting = false;
    }
  }

  $effect(() => {
    document.documentElement.classList.toggle("dark", $isDarkMode);
    if ($themeName === "default") document.documentElement.removeAttribute("data-theme");
    else document.documentElement.setAttribute("data-theme", $themeName);
  });

  $effect(() => {
    if (checking || unavailable || $loginRequired) {
      document.title = $appTitle;
      return;
    }
    const icon = $connectionState === "connecting" ? "🟡" : $connectionState === "connected" ? "🟢" : "🔴";
    document.title = `${icon} ${$appTitle}`;
  });

  function openSignIn(dialog: HTMLDialogElement) {
    dialog.showModal();
  }

  // Using the UI keeps its browser session alive; see renewOnActivity.
  $effect(() => {
    if (opened && $signedIn && !$loginRequired) return renewOnActivity();
  });

  onMount(() => {
    void check();
    return initSystemThemeListener();
  });
</script>

{#snippet loginForm()}
  <main class="bg-muted/40 grid min-h-dvh place-items-center px-4 py-8">
    <section aria-labelledby="sign-in-title" class="bg-card text-card-foreground w-full max-w-sm rounded-2xl border p-7 shadow-sm sm:p-8">
      <div class="bg-muted text-foreground mb-5 grid size-11 place-items-center rounded-xl border">
        <KeyRound class="size-5" aria-hidden="true" />
      </div>
      {#if unavailable}
        <h1 id="sign-in-title" class="text-xl font-semibold tracking-tight">Could not connect</h1>
        <p class="text-muted-foreground mt-2 text-sm">Check that llama-swap is running and try again.</p>
        <Button class="mt-6 w-full" onclick={check}>Retry</Button>
      {:else}
        <h1 id="sign-in-title" class="text-xl font-semibold tracking-tight">Sign in to {$appTitle}</h1>
        <p class="text-muted-foreground mt-2 text-sm">Use an API key from your llama-swap configuration.</p>
        <form method="post" class="mt-6 grid gap-4" onsubmit={submit}>
          <input type="text" name="username" autocomplete="username" value="llama-swap" hidden />
          <div class="grid gap-2">
            <label for="api-key" class="text-sm font-medium">API key</label>
            <Input
              id="api-key"
              name="password"
              type="password"
              autocomplete="current-password"
              autocapitalize="none"
              spellcheck={false}
              required
              aria-invalid={error ? "true" : undefined}
              aria-describedby={error ? "sign-in-error" : undefined}
              class="h-10"
            />
            {#if error}
              <p id="sign-in-error" class="text-destructive text-sm" role="alert">{error}</p>
            {/if}
          </div>
          <Button type="submit" disabled={submitting} class="bg-foreground text-background hover:bg-foreground/85 h-10 w-full">
            {#if submitting}<Loader2 class="size-4 animate-spin" />{/if}
            {submitting ? "Signing in…" : "Sign in"}
          </Button>
        </form>
      {/if}
    </section>
  </main>
{/snippet}

{#if opened}
  <div class="contents" hidden={$loginRequired}>
    {@render children()}
  </div>
{/if}

{#if checking}
  <main class="bg-background grid min-h-dvh place-items-center" aria-label="Checking access">
    <Loader2 class="text-muted-foreground size-6 animate-spin" />
  </main>
{:else if opened && $loginRequired}
  <dialog
    aria-labelledby="sign-in-title"
    class="bg-background fixed inset-0 m-0 h-full max-h-none w-full max-w-none border-0 p-0"
    use:openSignIn
    oncancel={(event) => event.preventDefault()}
  >
    {@render loginForm()}
  </dialog>
{:else if unavailable || $loginRequired}
  {@render loginForm()}
{/if}
