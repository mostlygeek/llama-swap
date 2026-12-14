<script lang="ts">
  import * as Dialog from "$lib/components/ui/dialog";
  import { Button } from "$lib/components/ui/button";
  import { Input } from "$lib/components/ui/input";
  import { KeyRound } from "@lucide/svelte";
  import { useManagerSession } from "$lib/managerSession.svelte";
  import Message from "./Message.svelte";
  const m = useManagerSession();
  let key = $state("");
</script>

<Dialog.Root bind:open={m.login}>
  <Dialog.Content>
    <Dialog.Header>
      <Dialog.Title>Sign in to Model Manager</Dialog.Title>
      <Dialog.Description>Your manager key is stored only for this tab’s session.</Dialog.Description>
    </Dialog.Header>
    <form
      class="grid gap-4"
      onsubmit={(e) => {
        e.preventDefault();
        m.connect(key);
        key = "";
      }}
    >
      <label class="grid gap-2">
        Manager key<Input type="password" autocomplete="off" required bind:value={key} />
      </label>
      <Message />
      <Button type="submit" disabled={m.loading || !key.trim()}><KeyRound />Sign in</Button>
    </form>
  </Dialog.Content>
</Dialog.Root>
