<script lang="ts">
  import ActivityTable from "../src/components/ActivityTable.svelte";
  import { gpuDevices } from "../src/stores/api";
  import type { InflightRequestEntry } from "../src/lib/types";
  import * as Tooltip from "../src/lib/components/ui/tooltip/index.js";

  const first = "GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa";
  const second = "GPU-bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb";
  gpuDevices.set([
    { id: "pci:0000:01:00.0", uuid: first, kind: "gpu", index: 0, name: "Tesla P40" },
    { id: "pci:0000:02:00.0", uuid: second, kind: "gpu", index: 1, name: "Tesla P40" },
  ]);
  const requests: InflightRequestEntry[] = [
    { id: "1", timestamp: new Date().toISOString(), model: "q35-g1", requested_model: "q35", gpus: [first], req_path: "/v1/chat/completions", method: "POST", req_headers: {}, remote_ip: "127.0.0.1", resp_headers: {}, resp_bytes: 0, elapsed_ms: 1000 },
    { id: "2", timestamp: new Date().toISOString(), model: "split", gpus: [first, second], req_path: "/v1/chat/completions", method: "POST", req_headers: {}, remote_ip: "127.0.0.1", resp_headers: {}, resp_bytes: 0, elapsed_ms: 1000 },
    { id: "3", timestamp: new Date().toISOString(), model: "queued", gpus: [], req_path: "/v1/chat/completions", method: "POST", req_headers: {}, remote_ip: "127.0.0.1", resp_headers: {}, resp_bytes: 0, elapsed_ms: 1000 },
    { id: "4", timestamp: new Date().toISOString(), model: "peer", req_path: "/v1/chat/completions", method: "POST", req_headers: {}, remote_ip: "127.0.0.1", resp_headers: {}, resp_bytes: 0, elapsed_ms: 1000 },
  ];
</script>

<Tooltip.Provider>
  <ActivityTable metrics={[
    { id: 5, timestamp: new Date().toISOString(), src: "test", model: "q35", gpus: [first, second], req_path: "/v1/chat/completions", resp_content_type: "application/json", resp_status_code: 200, duration_ms: 10, has_capture: false, tokens: { cache_tokens: 0, draft_tokens: 0, draft_acc_tokens: 0, draft_rounds: -1, input_tokens: 1, output_tokens: 1, prompt_ms: -1, decode_ms: -1, queue_ms: -1, cache_restore_ms: -1, prompt_per_second: -1, tokens_per_second: -1 } },
  ]} inflightRequests={requests} storagePrefix="r4-inflight-requests" showModelColumn={true} />
</Tooltip.Provider>
