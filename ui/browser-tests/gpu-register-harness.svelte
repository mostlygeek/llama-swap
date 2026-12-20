<script lang="ts">
  import * as Dialog from "../src/lib/components/ui/dialog/index.js";
  import RegisterDialog from "../src/components/manager/RegisterDialog.svelte";
  import { ManagerStore, provideManager } from "../src/lib/managerStore.svelte";
  const manager = provideManager(new ManagerStore());
  const firstGpu = {index:0,uuid:"GPU-0",name:"Tesla P40",vramMiB:24576};
  const secondGpu = {index:1,uuid:"GPU-1",name:"Tesla P40",vramMiB:24576};
  const oneGpu = new URLSearchParams(location.search).has("one");
  const ambiguousPool = new URLSearchParams(location.search).has("ambiguous");
  const placementActive = new URLSearchParams(location.search).has("placement");
  manager.status = {
    registered: [], dirs: [{id:"ssd",label:"NVMe",path:"/models",freeBytes:100000,totalBytes:200000}],
    templates: [{name:"p40",group:"large",defaultCtx:8192,maxCtx:32768,kvTypes:["q8_0","f16"]}], allowedFlags:[],
    vramGiB:24,ramGiB:64,running:[],busy:false,freeMarginPercent:0,
    gpus:oneGpu?[firstGpu]:[firstGpu,secondGpu],
    capacityPools:{gpu0:24576,gpu1:24576},gpuPoolAssignments:ambiguousPool?{}:{"GPU-0":"gpu0","GPU-1":"gpu1"},
    placementActive,
  };
  manager.defaults("p40");
  manager.name="q35";
  manager.selected={dir:"ssd",path:"/models/owner/repo/model.gguf",size:100,parts:1,missing:0,registered:null,mmproj:false};
  manager.action="register";
</script>
<Dialog.Root open={true}>
  <Dialog.Content><RegisterDialog /></Dialog.Content>
</Dialog.Root>
