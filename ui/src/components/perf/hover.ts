import { writable } from "svelte/store";

/**
 * The time (unix ms) under the pointer in any Performance chart, or null.
 * Every chart draws its crosshair here and readouts show values at this
 * time, so all charts can be compared at one instant.
 */
export const hoverTime = writable<number | null>(null);
