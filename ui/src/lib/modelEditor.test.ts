import { expect, it } from "vitest";
import {
  changedFields,
  displayValue,
  fieldChoices,
  fieldLabel,
  hasPlacement,
  placement,
  placementGpus,
} from "./modelEditor";

const gpu0 = "GPU-11111111-1111-1111-1111-111111111111";
const gpu1 = "GPU-22222222-2222-2222-2222-222222222222";

it("submits only changed fields, including explicit clears", () => {
  const values = { name: "One", group: "large", ttl: "0" };
  expect(changedFields(values, { ...values, group: "", ttl: "-1" })).toEqual({ group: "", ttl: "-1" });
  expect(changedFields(values, { ...values })).toEqual({});
});

it("submits placement strings unchanged, including zero and clears", () => {
  const values = { [placement.single]: "12000", [placement.replicas]: "0", [placement.split + gpu0]: "8000" };
  expect(changedFields(values, { ...values, [placement.single]: "0", [placement.split + gpu0]: "" })).toEqual({
    [placement.single]: "0",
    [placement.split + gpu0]: "",
  });
});

it("distinguishes inherited and disabled timeouts in the preview", () => {
  expect(displayValue("ttl", "-1")).toBe("Global timeout");
  expect(displayValue("ttl", "0")).toBe("Never unload");
  expect(displayValue("group", "")).toBe("None");
});

it("labels placement fields and keeps legacy labels", () => {
  expect(fieldLabel(placement.single)).toBe("Single-GPU memory (MiB)");
  expect(fieldLabel(placement.replicas)).toBe("Simultaneous copies");
  expect(fieldLabel(placement.protected)).toBe("Eviction protection");
  expect(fieldLabel(placement.policyMode)).toBe("Default GPU policy");
  expect(fieldLabel(placement.policyGpus)).toBe("Policy GPU UUIDs (comma-separated)");
  expect(fieldLabel(placement.split + gpu0)).toBe(`GPU ${gpu0}`);
  expect(fieldLabel("ttl")).toBe("Idle timeout (seconds)");
});

it("offers the exact placement choices and keeps server choices", () => {
  expect(fieldChoices(placement.replicas, {})).toEqual(["0", "1", "2"]);
  expect(fieldChoices(placement.protected, {})).toEqual(["false", "true"]);
  expect(fieldChoices(placement.policyMode, {})).toEqual(["auto", "prefer", "force", "split"]);
  expect(fieldChoices("unlisted", { unlisted: ["false", "true"] })).toEqual(["false", "true"]);
});

it("renders placement values without turning an empty value into zero", () => {
  expect(displayValue(placement.replicas, "0")).toBe("Default (one copy)");
  expect(displayValue(placement.replicas, "1")).toBe("One copy");
  expect(displayValue(placement.replicas, "2")).toBe("Up to two copies");
  expect(displayValue(placement.protected, "false")).toBe("Not protected");
  expect(displayValue(placement.protected, "true")).toBe("Protected");
  expect(displayValue(placement.single, "0")).toBe("Disabled");
  expect(displayValue(placement.single, "")).toBe("Unset");
  expect(displayValue(placement.single, "12000")).toBe("12,000 MiB");
  expect(displayValue(placement.split + gpu0, "0")).toBe("Not used");
  expect(displayValue(placement.split + gpu0, "")).toBe("Unset");
});

it("shows placement only when placement keys are present", () => {
  expect(hasPlacement({ name: "One", ttl: "0" })).toBe(false);
  expect(hasPlacement({ [placement.single]: "0" })).toBe(true);
  expect(placementGpus({ [placement.split + gpu1]: "0", [placement.split + gpu0]: "8000" })).toEqual([gpu1, gpu0]);
  expect(placementGpus({ name: "One" })).toEqual([]);
});
