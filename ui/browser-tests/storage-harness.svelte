<script lang="ts">
  import { onMount } from "svelte";
  import { provideManagerSession } from "../src/lib/managerSession.svelte";
  import { SettingsStore } from "../src/lib/managerSettingsStore.svelte";
  import LoginDialog from "../src/components/manager/LoginDialog.svelte";
  import StoragePanel from "../src/components/manager/StoragePanel.svelte";

  const m = new SettingsStore();
  provideManagerSession(m);
  onMount(() => m.mount());
</script>

<div class="mx-auto max-w-6xl p-4">
  <StoragePanel {m} />
</div>
<LoginDialog />
