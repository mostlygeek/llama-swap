<script lang="ts">
  import { onMount } from "svelte";
  import { KeyRound, Lock, RefreshCw } from "@lucide/svelte";
  import { Button } from "$lib/components/ui/button";
  import { Tabs, TabsContent, TabsList, TabsTrigger } from "$lib/components/ui/tabs";
  import { ManagerStore, provideManager } from "$lib/managerStore.svelte";
  import { gpuVramSummary } from "$lib/manager";
  import LoginDialog from "../components/manager/LoginDialog.svelte";
  import SearchPanel from "../components/manager/SearchPanel.svelte";
  import RepoPanel from "../components/manager/RepoPanel.svelte";
  import LocalPanel from "../components/manager/LocalPanel.svelte";
  import TasksPanel from "../components/manager/TasksPanel.svelte";
  import ModelEditor from "../components/manager/ModelEditor.svelte";
  import RegisteredPanel from "../components/manager/RegisteredPanel.svelte";
  import Message from "../components/manager/Message.svelte";

  const m = provideManager(new ManagerStore());
  onMount(() => m.mount());
</script>

<div class="space-y-4 p-2 pt-6 text-sm tabular-nums">
  <header class="flex flex-wrap items-center justify-between gap-3">
    <div>
      <h3 class="text-lg font-semibold">Model Manager</h3>
      {#if m.status}
        <p class="text-muted-foreground">
          {gpuVramSummary(m.status.gpus?.length ?? 0, m.status.vramGiB, m.status.vramSource === "detected" ? "auto" : "configured")} · {m.status.ramGiB} GiB RAM{m
            .status.ramSource === "detected"
            ? " (auto)"
            : ""} · {m.status.running?.length ? "Loaded: " + m.status.running.join(", ") : "No models loaded"}
        </p>
      {/if}
    </div>
    {#if m.status}
      <div class="flex gap-2">
        <Button size="sm" variant="outline" disabled={m.loading} onclick={() => m.update()}>
          <RefreshCw class={m.loading ? "animate-spin" : ""} />Refresh
        </Button>
        <Button size="sm" variant="ghost" disabled={m.loading} onclick={() => m.lock()}><Lock />Lock</Button>
      </div>
    {:else if !m.disabled}
      <Button disabled={m.loading} onclick={() => (m.login = true)}><KeyRound />Sign in</Button>
    {/if}
  </header>
  {#if !m.login && !m.action && !m.editor}<Message />{/if}
  {#if m.status}
    <Tabs bind:value={m.tab}>
      <TabsList variant="line" class="h-auto flex-wrap">
        <TabsTrigger value="search">Hugging Face</TabsTrigger>
        <TabsTrigger value="local">Local ({m.models.length})</TabsTrigger>
        <TabsTrigger value="registered">Registered</TabsTrigger>
        <TabsTrigger value="tasks">Tasks {m.running.length ? "(" + m.running.length + ")" : ""}</TabsTrigger>
      </TabsList>
      <TabsContent value="search" class="mt-4">
        {#if m.repo}<RepoPanel repo={m.repo} />{:else}<SearchPanel />{/if}
      </TabsContent>
      <TabsContent value="local" class="mt-4"><LocalPanel /></TabsContent>
      <TabsContent value="registered" class="mt-4"><RegisteredPanel /></TabsContent>
      <TabsContent value="tasks" class="mt-4"><TasksPanel /></TabsContent>
    </Tabs>
  {/if}
</div>
{#if m.login}<LoginDialog />{/if}
{#if m.editor}{#key m.editor}<ModelEditor form={m.editor} />{/key}{/if}
