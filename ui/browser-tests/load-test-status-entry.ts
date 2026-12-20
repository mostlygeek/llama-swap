import { mount } from "svelte";
import { playgroundModels } from "../src/stores/api";
import ConcurrencyInterface from "../src/components/playground/ConcurrencyInterface.svelte";
import "../src/index.css";

playgroundModels.set(["queued-model", "loading-model", "writing-model"].map((id) => ({
  id, state: "ready", name: id, description: "", unlisted: false, peerID: "",
})));
mount(ConcurrencyInterface, { target: document.querySelector("main")! });
