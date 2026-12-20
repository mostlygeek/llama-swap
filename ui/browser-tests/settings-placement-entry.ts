import { mount } from "svelte";
import Harness from "./settings-placement-harness.svelte";
import "../src/index.css";
mount(Harness, { target: document.getElementById("app")! });
