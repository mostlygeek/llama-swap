<script lang="ts">
  import ActivityView from "../src/components/ActivityView.svelte";
  import * as Tooltip from "$lib/components/ui/tooltip/index.js";
</script>

<Tooltip.Provider>
  <ActivityView />
</Tooltip.Provider>
