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
  <ActivityTable metrics={[]} inflightRequests={requests} storagePrefix="r4-inflight-requests" showModelColumn={true} />
</Tooltip.Provider>
