import { describe, expect, it } from "vitest";
import { inflightGPUDisplay, inflightModelLabel } from "./inflight";
import type { PerfDevice } from "./types";

const devices: PerfDevice[] = [
  { id: "pci:0000:01:00.0", uuid: "GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", kind: "gpu", index: 0, name: "Tesla P40" },
  { id: "pci:0000:02:00.0", uuid: "GPU-bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", kind: "gpu", index: 1, name: "Tesla P40" },
];

describe("in-flight GPU display", () => {
  it("maps a UUID to its monitor index and tooltip", () => {
    expect(inflightGPUDisplay([devices[0].uuid!], devices)).toEqual({
      label: "GPU0",
      title: "Tesla P40 · GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
    });
  });

  it("shows a split request on both GPUs", () => {
    expect(inflightGPUDisplay([devices[0].uuid!, devices[1].uuid!], devices).label).toBe("GPU0 + GPU1");
  });

  it("keeps an explicit environment index and does not invent an assignment", () => {
    expect(inflightGPUDisplay(["1"], devices).label).toBe("GPU1");
    expect(inflightGPUDisplay([devices[0].uuid!], []).label).toBe("GPU-aaaa…aaaa");
    expect(inflightGPUDisplay([devices[0].uuid!], []).title).toBe(devices[0].uuid);
    expect(inflightGPUDisplay(undefined, devices)).toEqual({ label: "—", title: "GPU assignment unavailable" });
    expect(inflightGPUDisplay([], devices).label).toBe("—");
  });

  it("shows requested selector and concrete model when they differ", () => {
    expect(inflightModelLabel("q35-g1", "q35")).toBe("q35 → q35-g1");
    expect(inflightModelLabel("q35-g1", "q35-g1")).toBe("q35-g1");
  });
});
