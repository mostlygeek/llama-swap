export const projectURL = "https://github.com/mostlygeek/llama-swap";
export const releasesURL = `${projectURL}/releases`;

export type ReleaseCheck = {
  tag: string;
  url: string;
  status: "available" | "current" | "newer" | "unknown";
};

export async function checkForUpdates(installed?: string): Promise<ReleaseCheck> {
  // This is a public, explicit browser request, never the authenticated API client.
  const response = await fetch("https://api.github.com/repos/mostlygeek/llama-swap/releases/latest", {
    headers: { Accept: "application/vnd.github+json" },
    credentials: "omit",
    referrerPolicy: "no-referrer",
    signal: AbortSignal.timeout(10_000),
  });
  if (!response.ok) {
    throw new Error(response.status === 403 || response.status === 429
      ? "GitHub refused the check or its rate limit was reached. Try again later."
      : "Could not check for updates. Try again later.");
  }
  const release = await response.json();
  if (typeof release?.tag_name !== "string" || !/^v[1-9]\d*$/.test(release.tag_name)
    || release.draft !== false || release.prerelease !== false) {
    throw new Error("GitHub returned an unrecognized release. Check the releases page.");
  }
  const tag: string = release.tag_name;
  let status: ReleaseCheck["status"] = "unknown";
  if (installed && /^v[1-9]\d*$/.test(installed)) {
    const local = BigInt(installed.slice(1));
    const latest = BigInt(tag.slice(1));
    status = local < latest ? "available" : local === latest ? "current" : "newer";
  }
  return { tag, url: `${releasesURL}/tag/${tag}`, status };
}
