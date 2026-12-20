<script lang="ts">
  import ModelEditor from "../src/components/manager/ModelEditor.svelte";
  import { provideManager, type ManagerStore } from "../src/lib/managerStore.svelte";
  import type { EditForm, EditReview } from "../src/lib/modelEditor";

  let { form }: { form: EditForm } = $props();
  let changes = $state<Record<string, string>>({});
  let applied = $state<Record<string, string>>({});
  const result: EditReview = { preview: "preview" };
  const manager = {
    loading: false,
    error: "",
    editor: undefined,
    reviewEdit(next: Record<string, string>, _confirmDivergent: boolean, reviewed: (value: EditReview) => void) {
      changes = next;
      reviewed(result);
    },
    applyEdit(next: Record<string, string>) {
      applied = next;
    },
  };
  provideManager(manager as unknown as ManagerStore);
</script>

<ModelEditor {form} />
<output data-testid="changes">{JSON.stringify(changes)}</output>
<output data-testid="applied">{JSON.stringify(applied)}</output>
