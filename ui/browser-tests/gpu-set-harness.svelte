<script lang="ts">
  import RegisteredPanel from "../src/components/manager/RegisteredPanel.svelte";
  import { ManagerStore, provideManager } from "../src/lib/managerStore.svelte";
  import { models } from "../src/stores/api";
  const manager = provideManager(new ManagerStore());
  manager.status = {
    registered: ["q35"], dirs: [], templates: [], allowedFlags: [], vramGiB: 24, ramGiB: 64,
    running: ["q35-g1"], busy: false, freeMarginPercent: 0,
    gpus: [{index:0,uuid:"GPU-0",name:"Tesla P40",vramMiB:24576},{index:1,uuid:"GPU-1",name:"Tesla P40",vramMiB:24576}],
    capacityPools: {gpu0:24576,gpu1:24576}, fitSelectorAvailable:true,
    gpuSets:[{id:"q35",targets:["q35-g0","q35-g1"],copies:[
      {id:"q35-g0",uuid:"GPU-0",gpu:"GPU 0 · Tesla P40",loaded:false,fits:true},
      {id:"q35-g1",uuid:"GPU-1",gpu:"GPU 1 · Tesla P40",loaded:true,fits:false},
    ]}],
  };
  models.set([{id:"q35",state:"ready",name:"q35",description:"",unlisted:false,peerID:"",strategy:"fit",targets:["q35-g0","q35-g1"]}]);
</script>
<RegisteredPanel />
