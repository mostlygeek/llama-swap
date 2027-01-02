import { afterEach, describe, expect, it, vi } from "vitest";
import { checkForUpdates, compareReleaseVersion, releasesURL } from "./releases";

afterEach(() => vi.unstubAllGlobals());

function github(body: unknown, status = 200) {
  const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify(body), { status }));
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

const stable = { tag_name: "v280", draft: false, prerelease: false };

describe("release checks", () => {
  it.each([
    ["v99", "available"], ["v279", "available"], ["v280", "current"],
    ["v281", "newer"], ["devel", "unknown"], ["v280-2-gabcdef", "unknown"],
    ["unknown", "unknown"], [undefined, "unknown"],
  ])("compares installed %s with the numeric release", (installed, status) => {
    expect(compareReleaseVersion("v280", installed)).toBe(status);
  });

  it("only sends an unauthenticated request when explicitly called", async () => {
    const fetchMock = github(stable);
    expect(fetchMock).not.toHaveBeenCalled();
    expect(await checkForUpdates()).toEqual({ tag: "v280", url: `${releasesURL}/tag/v280` });
    expect(fetchMock).toHaveBeenCalledExactlyOnceWith(
      "https://api.github.com/repos/mostlygeek/llama-swap/releases/latest",
      {
        headers: { Accept: "application/vnd.github+json" },
        credentials: "omit", referrerPolicy: "no-referrer", signal: expect.any(AbortSignal),
      },
    );
  });

  it.each([
    null, {}, { ...stable, tag_name: "v280-rc1" },
    { ...stable, tag_name: "https://example.com" },
    { ...stable, draft: true }, { ...stable, prerelease: true },
  ])("rejects malformed or non-stable release data: %j", async (body) => {
    github(body);
    await expect(checkForUpdates()).rejects.toThrow("unrecognized release");
  });

  it.each([403, 429])("reports GitHub refusal or rate limiting (%s)", async (status) => {
    github({}, status);
    await expect(checkForUpdates()).rejects.toThrow("rate limit");
  });

  it("reports other HTTP failures", async () => {
    github({}, 500);
    await expect(checkForUpdates()).rejects.toThrow("Could not check");
  });

  it("allows retry after a network failure", async () => {
    const fetchMock = vi.fn().mockRejectedValueOnce(new TypeError("Failed to fetch"))
      .mockResolvedValueOnce(new Response(JSON.stringify(stable)));
    vi.stubGlobal("fetch", fetchMock);
    await expect(checkForUpdates()).rejects.toThrow("Failed to fetch");
    expect((await checkForUpdates()).tag).toBe("v280");
  });
});
