import { expect, it } from "vitest";
import { changedFields, displayValue } from "./modelEditor";

it("submits only changed fields, including explicit clears", () => {
  const values = { name: "One", group: "large", ttl: "0" };
  expect(changedFields(values, { ...values, group: "", ttl: "-1" })).toEqual({ group: "", ttl: "-1" });
  expect(changedFields(values, { ...values })).toEqual({});
});

it("distinguishes inherited and disabled timeouts in the preview", () => {
  expect(displayValue("ttl", "-1")).toBe("Global timeout");
  expect(displayValue("ttl", "0")).toBe("Never unload");
  expect(displayValue("group", "")).toBe("None");
});
