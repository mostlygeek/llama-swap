import { it, expect } from "vitest";
import { clampDefaultContext, draftFrom, settingsFrom, validationError, detectionLabel, dirFromMount, type Settings } from "./managerSettings";

const settings: Settings = {
  dirs: [{ id: "cold", label: "HDD", path: "/cold" }],
  ramGiB: 0,
  vramGiB: 0,
  freeMarginPercent: 10,
  allowedFlags: ["--reasoning"],
  templates: {
    p40: {
      cmd: "${server-p40} --lazy-mode off",
      ttl: 0,
      defaultCtx: 8192,
      maxCtx: 32768,
      group: "large",
      kvTypes: ["q8_0", "f16"],
    },
  },
};
it("lowers automatic default context when the maximum is lowered", () => {
  const template = draftFrom(settings).templates[0];
  template.defaultCtx = 32768;
  template.maxCtx = 16384;
  clampDefaultContext(template);
  expect(template.defaultCtx).toBe(16384);
});
it("round-trips only editable fields without changing the saved snapshot", () => {
  const source = { ...settings, enabled: true, apiKeys: ["ignored"], auditLog: "ignored", hfTokenFile: "ignored" };
  const edit = draftFrom(source);
  expect(settingsFrom(edit)).toEqual(settings);
  edit.templates[0].kvTypes.pop();
  edit.dirs[0].path = "/new";
  expect(settings.templates.p40.kvTypes).toHaveLength(2);
  expect(settings.dirs[0].path).toBe("/cold");
  edit.flags = " --one, , --two,";
  expect(settingsFrom(edit).allowedFlags).toEqual(["--one", "--two"]);
});
it("validates disk IDs, absolute paths and duplicates", () => {
  const d = draftFrom(settings);
  expect(validationError(d)).toBe("");
  d.dirs.push({ ...d.dirs[0] });
  expect(validationError(d)).toMatch(/unique ID/);
  d.dirs[1].id = "Bad ID";
  expect(validationError(d)).toMatch(/lowercase/);
  d.dirs[1].id = "ssd-2";
  d.dirs[1].path = "rel";
  expect(validationError(d)).toMatch(/absolute/);
});
it("checks duplicate templates, KV selection and context bounds", () => {
  const d = draftFrom(settings);
  d.templates.push({ ...d.templates[0] });
  expect(validationError(d)).toMatch(/unique name/);
  d.templates.pop();
  d.templates[0].defaultCtx = 65536;
  expect(validationError(d)).toMatch(/context/);
  d.templates[0].defaultCtx = 8192;
  d.templates[0].kvTypes = [];
  expect(validationError(d)).toMatch(/KV/);
});
it("shows unknown detection separately from a manual limit", () => {
  expect(detectionLabel(23.9, "Tesla P40")).toContain("GiB, Tesla P40");
  expect(detectionLabel(0)).toBe("Auto (detected: unknown)");
  expect(detectionLabel()).toBe(detectionLabel(0));
});
it("fills a new dir from a detected disk", () => {
  const mount = { path: "/models-cold", device: "/dev/sdd", fstype: "ext4", readOnly: false, kind: "hdd" as const, freeBytes: 1, totalBytes: 2 };
  expect(dirFromMount(mount, [])).toEqual({ id: "models-cold", label: "HDD", path: "/models-cold" });
  expect(dirFromMount(mount, [{ id: "models-cold", label: "HDD", path: "/x" }])).toEqual({
    id: "models-cold-2",
    label: "HDD models-cold-2",
    path: "/models-cold",
  });
  expect(dirFromMount({ ...mount, path: "/", kind: "" }, []).id).toBe("root");
});

it("recognizes native absolute disk paths and requires usable contexts", () => {
  const draft = draftFrom(settings);
  for (const path of ["/", "C:\\models", "\\\\host\\share"]) {
    draft.dirs[0].path = path;
    expect(validationError(draft)).toBe("");
  }
  draft.templates[0].defaultCtx = 256;
  expect(validationError(draft)).toContain("context");
});

it("preserves only local changes after a concurrent settings save", async () => {
  const { mergeSettings } = await import("./managerDraft");
  const original = draftFrom(settings);
  const local = { ...original, vramGiB: 24 };
  const remote = { ...original, ramGiB: 16 };
  expect(mergeSettings(original, local, remote)).toMatchObject({ vramGiB: 24, ramGiB: 16 });
  expect(() => mergeSettings(original, local, { ...remote, vramGiB: 48 })).toThrow("Overlapping");
});
