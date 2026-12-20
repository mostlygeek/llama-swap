<script lang="ts">
  import Help from "../src/routes/Help.svelte";
  import { currentRoute } from "../src/stores/route";
</script>

<header class="flex gap-2 p-4">
  <button onclick={() => currentRoute.set("/")}>Home</button>
  <button onclick={() => currentRoute.set("/settings")}>Settings</button>
  <button onclick={() => currentRoute.set("/help")}>Help page</button>
</header>
<main class="relative h-[calc(100vh-4rem)] overflow-hidden p-4">
  <div class="h-full">Page content</div>
  <Help />
</main>
