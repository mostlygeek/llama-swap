import { mount } from "svelte";
import Harness from "./help-chat-harness.svelte";
import "../src/index.css";

mount(Harness, { target: document.getElementById("app")! });
