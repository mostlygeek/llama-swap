<script lang="ts">
  import { useManagerSession } from "$lib/managerSession.svelte";
  const m = useManagerSession();
</script>

{#if m.error}<p role="alert" class="rounded-md border border-destructive/40 p-3 text-sm text-destructive wrap-anywhere">
    {m.error}
  </p>{/if}
{#if m.notice}<p role="status" class="rounded-md border p-3 text-sm wrap-anywhere">{m.notice}</p>{/if}
