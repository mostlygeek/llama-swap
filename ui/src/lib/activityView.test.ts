import { describe, expect, it } from "vitest";
import { activityTabs, normalizeActivityModalities, normalizeActivityTab } from "./activityView";

describe("normalizeActivityTab", () => {
  it("keeps a saved tab", () => {
    for (const tab of activityTabs) expect(normalizeActivityTab(tab)).toBe(tab);
  });
  it("falls back to graphs for missing or unknown values", () => {
    expect(normalizeActivityTab(undefined)).toBe("graphs");
    expect(normalizeActivityTab("logviewer")).toBe("graphs");
    expect(normalizeActivityTab(42)).toBe("graphs");
  });
});

describe("normalizeActivityModalities", () => {
  it("keeps a saved choice for each tab", () => {
    expect(normalizeActivityModalities({ graphs: "image", diagnostics: "all", table: "video" })).toEqual({
      graphs: "image",
      diagnostics: "all",
      table: "video",
    });
  });
  it("defaults missing and unknown choices to all", () => {
    expect(normalizeActivityModalities(null)).toEqual({ graphs: "all", diagnostics: "all", table: "all" });
    expect(normalizeActivityModalities({ graphs: "smell", table: 3 })).toEqual({
      graphs: "all",
      diagnostics: "all",
      table: "all",
    });
  });
});
