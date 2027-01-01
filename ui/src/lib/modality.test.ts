import { describe, expect, it } from "vitest";
import { activeModality, formatOutput, modalityRequests, modalityTasks, recordedModalities } from "./modality";

describe("recordedModalities", () => {
  it("lists each once, in display order", () => {
    expect(recordedModalities(["video_generation", "image_edit", "chat", "image_generation"])).toEqual(["text", "image", "video"]);
  });
  it("has a place for rows without a task and for new tasks", () => {
    expect(recordedModalities(["", "chat"])).toEqual(["text", "other"]);
    expect(modalityTasks("other", ["", "chat", "smell"])).toEqual(["", "smell"]);
  });
});

describe("modalityRequests", () => {
  it("adds up the tasks of each modality", () => {
    expect(modalityRequests({ image_edit: [1, 0], chat: [0, 5], image_generation: [2, 3], smell: [1, 1] }, 2)).toEqual([
      { modality: "text", values: [0, 5] },
      { modality: "image", values: [3, 3] },
      { modality: "other", values: [1, 1] },
    ]);
    expect(modalityRequests({}, 2)).toEqual([]);
  });
});

describe("activeModality", () => {
  it("shows a model's only modality without a choice", () => {
    expect(activeModality("all", ["image_generation", "image_edit"])).toBe("image");
    expect(activeModality("video", ["image_generation"])).toBe("image");
  });
  it("shows everything for text and until something is chosen", () => {
    expect(activeModality("all", ["chat"])).toBeNull();
    expect(activeModality("all", ["rerank"])).toBeNull();
    expect(activeModality("all", ["chat", "embedding"])).toBeNull();
    expect(activeModality("embedding", ["chat", "embedding"])).toBe("embedding");
  });
  it("ignores a choice that is not recorded", () => {
    expect(activeModality("video", ["chat", "embedding"])).toBeNull();
    expect(activeModality("nonsense", null)).toBeNull();
  });
  it("trusts the choice until the recorded tasks are known", () => {
    expect(activeModality("video", null)).toBe("video");
    expect(activeModality("other", null)).toBeNull();
  });
});

describe("formatOutput", () => {
  it.each([
    [{ task: "chat", task_status: "completed" }, "-"],
    [{ task: "image_edit", task_status: "completed", task_results: { count: 2, width: 512, height: 320, steps: 12 } }, "2 × 512×320 · 12 steps"],
    [{ task: "image_edit", task_status: "completed", task_results: { count: 2 } }, "2"],
    [{ task: "image_edit", task_status: "completed" }, "-"],
    [{ task: "video_generation", task_status: "completed", task_results: { seconds: 1.04, width: 512, height: 320 } }, "1.04s · 512×320"],
    [{ task: "video_generation", task_status: "interrupted" }, "interrupted"],
    [{ task: "embedding", task_status: "completed", task_results: { count: 3, dimensions: 2560 } }, "3 × 2560d"],
  ])("%j", (row, want) => expect(formatOutput(row)).toBe(want));
});
