<script lang="ts">
  import { connectionState, themeName, themeMode, themes, type ThemeMode } from "../stores/theme";
  import { versionInfo } from "../stores/api";
  import { showCapabilityTags } from "../stores/modelDisplay";
  import { showGenerationStats } from "../stores/generationStats";
  import { incognito } from "../stores/incognito";
  import * as Select from "$lib/components/ui/select/index.js";
  import * as Switch from "$lib/components/ui/switch/index.js";
  import * as Label from "$lib/components/ui/label/index.js";
  import { Button } from "$lib/components/ui/button/index.js";
  import { checkForUpdates, compareReleaseVersion, projectURL, releasesURL, type ReleaseCheck } from "../lib/releases";

  let checking = $state(false);
  let release = $state<ReleaseCheck | null>(null);
  const releaseStatus = $derived(release ? compareReleaseVersion(release.tag, $versionInfo?.version) : "unknown");
  let updateError = $state("");

  async function checkUpdates() {
    if (checking) return;
    checking = true;
    release = null;
    updateError = "";
    try {
      release = await checkForUpdates();
    } catch (error) {
      updateError = error instanceof Error && error.name !== "TypeError" && error.name !== "TimeoutError"
        ? error.message : "Could not reach GitHub. Check your connection and try again.";
    } finally {
      checking = false;
    }
  }

  const modes: { value: ThemeMode; label: string }[] = [
    { value: "light", label: "Light" },
    { value: "dark", label: "Dark" },
    { value: "system", label: "System" },
  ];

  let themeLabel = $derived(themes.find((t) => t.value === $themeName)?.label ?? "Default");
  let modeLabel = $derived(modes.find((m) => m.value === $themeMode)?.label ?? "System");
</script>

<div class="p-2">
  <div class="mt-4 mb-4">
    <h3 class="text-lg font-semibold">Settings</h3>
  </div>

  <div class="rounded-lg border p-4 space-y-3 max-w-md mb-4">
    <h4 class="text-sm font-semibold text-muted-foreground">Appearance</h4>
    <div class="flex items-center justify-between gap-4">
      <span class="text-sm">Theme</span>
      <Select.Root
        type="single"
        value={$themeName}
        onValueChange={(v) => v && themeName.set(v as typeof $themeName)}
      >
        <Select.Trigger class="w-40">{themeLabel}</Select.Trigger>
        <Select.Content>
          {#each themes as theme (theme.value)}
            <Select.Item value={theme.value}>{theme.label}</Select.Item>
          {/each}
        </Select.Content>
      </Select.Root>
    </div>
    <div class="flex items-center justify-between gap-4">
      <span class="text-sm">Mode</span>
      <Select.Root
        type="single"
        value={$themeMode}
        onValueChange={(v) => v && themeMode.set(v as ThemeMode)}
      >
        <Select.Trigger class="w-40">{modeLabel}</Select.Trigger>
        <Select.Content>
          {#each modes as mode (mode.value)}
            <Select.Item value={mode.value}>{mode.label}</Select.Item>
          {/each}
        </Select.Content>
      </Select.Root>
    </div>
  </div>

  <div class="rounded-lg border p-4 space-y-3 max-w-md mb-4">
    <h4 class="text-sm font-semibold text-muted-foreground">Models page</h4>
    <div class="flex items-start justify-between gap-4">
      <div>
        <Label.Root for="show-capability-tags" class="text-sm">Show capability tags</Label.Root>
        <p class="text-muted-foreground text-xs">
          Show all capability badges next to each model, mirroring the Details tab
          (vision, tools, context window, and more).
        </p>
      </div>
      <Switch.Root
        id="show-capability-tags"
        checked={$showCapabilityTags}
        onCheckedChange={(v) => showCapabilityTags.set(v)}
      />
    </div>
  </div>

  <div class="rounded-lg border p-4 space-y-3 max-w-md mb-4">
    <h4 class="text-sm font-semibold text-muted-foreground">Chat</h4>
    <div class="flex items-start justify-between gap-4">
      <div>
        <Label.Root for="show-generation-stats" class="text-sm">Show generation stats</Label.Root>
        <p class="text-muted-foreground text-xs">
          Show tokens, time, and speed for Playground and Docs agent responses.
        </p>
      </div>
      <Switch.Root
        id="show-generation-stats"
        checked={$showGenerationStats}
        onCheckedChange={(v) => showGenerationStats.set(v)}
      />
    </div>
  </div>

  <div class="rounded-lg border p-4 space-y-3 max-w-md mb-4">
    <h4 class="text-sm font-semibold text-muted-foreground">Privacy</h4>
    <div class="flex items-start justify-between gap-4">
      <div>
        <Label.Root for="incognito" class="text-sm">Incognito</Label.Root>
        <p class="text-muted-foreground text-xs">
          Don't capture inference requests. Needs the no-capture grant.
        </p>
      </div>
      <Switch.Root id="incognito" checked={$incognito} onCheckedChange={(v) => incognito.set(v)} />
    </div>
  </div>

  <div class="rounded-lg border p-4 space-y-2 max-w-md">
    <h4 class="text-sm font-semibold text-muted-foreground">About llama-swap</h4>
    <nav aria-label="Project links" class="flex flex-wrap gap-x-4 gap-y-1 text-sm">
      <a class="text-primary underline-offset-4 hover:underline" href={projectURL} target="_blank" rel="noopener noreferrer">GitHub</a>
      <a class="text-primary underline-offset-4 hover:underline" href={releasesURL} target="_blank" rel="noopener noreferrer">Releases</a>
    </nav>
    <dl class="text-sm space-y-1">
      <div class="flex justify-between gap-4">
        <dt class="text-muted-foreground">Event Stream</dt>
        <dd class="font-medium">{$connectionState ?? "unknown"}</dd>
      </div>
      <div class="flex justify-between gap-4">
        <dt class="text-muted-foreground">Version</dt>
        <dd class="font-medium">{$versionInfo?.version ?? "unknown"}</dd>
      </div>
      <div class="flex justify-between gap-4">
        <dt class="text-muted-foreground">Commit Hash</dt>
        <dd class="font-medium">{$versionInfo?.commit?.substring(0, 7) ?? "unknown"}</dd>
      </div>
      <div class="flex justify-between gap-4">
        <dt class="text-muted-foreground">Build Date</dt>
        <dd class="font-medium">{$versionInfo?.build_date ?? "unknown"}</dd>
      </div>
    </dl>
    <div class="border-t pt-3 space-y-2">
      <Button variant="outline" size="sm" onclick={checkUpdates} disabled={checking}>
        {checking ? "Checking…" : "Check for updates"}
      </Button>
      <p class="text-xs text-muted-foreground">Contacts GitHub only when you check. Updates are installed manually.</p>
      <div role="status" aria-live="polite" class="text-sm">
        {#if updateError}
          <p class="text-destructive">{updateError}</p>
        {:else if release}
          <p>
            {#if releaseStatus === "available"}
              Update available:
            {:else if releaseStatus === "current"}
              You are up to date:
            {:else if releaseStatus === "newer"}
              Your build is newer than the latest release:
            {:else}
              Cannot compare this build. Latest release:
            {/if}
            <a class="text-primary underline underline-offset-4" href={release.url} target="_blank" rel="noopener noreferrer">{release.tag}</a>
          </p>
        {/if}
      </div>
    </div>
  </div>
</div>
