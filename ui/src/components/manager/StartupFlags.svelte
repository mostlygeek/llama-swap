<script lang="ts">
  import type { Startup } from "$lib/managerSettings";
  let { startup }: { startup: Startup } = $props();
  const rows = $derived([
    ["-config", "LLAMA_SWAP_CONFIG", startup.config],
    ["-config-dir", "LLAMA_SWAP_CONFIG_DIR", startup.configDir],
    ["-listen", "LLAMA_SWAP_LISTEN", startup.listen],
    ["-tls-cert-file", "LLAMA_SWAP_TLS_CERT_FILE", startup.tlsCertFile],
    ["-tls-key-file", "LLAMA_SWAP_TLS_KEY_FILE", startup.tlsKeyFile],
    ["-listen-tailcat", "LLAMA_SWAP_LISTEN_TAILCAT", startup.listenTailcat],
    ["-watch-config", "LLAMA_SWAP_WATCH_CONFIG", startup.watchConfig ? "true" : "false"],
  ]);
</script>

<section class="min-w-0 space-y-2 rounded-lg border p-4 text-sm" aria-labelledby="manager-startup-title">
  <h4 id="manager-startup-title" class="text-sm font-semibold text-muted-foreground">Startup flags</h4>
  <p class="text-xs text-muted-foreground">
    Read only. Change these flags in the systemd unit or container settings, then restart llama-swap.
  </p>
  <div class="overflow-x-auto">
    <table class="w-full text-left text-xs">
      <thead class="text-muted-foreground">
        <tr><th class="py-1 font-normal">Flag</th><th class="hidden px-2 font-normal sm:table-cell">Docker env</th><th class="font-normal">Value</th></tr>
      </thead>
      <tbody class="divide-y">
        {#each rows as [flag, env, value] (flag)}
          <tr>
            <td class="py-1 font-mono whitespace-nowrap">{flag}</td>
            <td class="hidden px-2 font-mono whitespace-nowrap text-muted-foreground sm:table-cell">{env}</td>
            <td class="font-mono wrap-anywhere">{value || "—"}</td>
          </tr>
        {/each}
      </tbody>
    </table>
  </div>
</section>
