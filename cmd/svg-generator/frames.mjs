// Render frames of an animated SVG by pausing every animation and seeking
// it, so frames are exact no matter how slow the machine is.
//
// usage: node cmd/svg-generator/frames.mjs <svg> <outdir> [fps=30] [seconds=120]
//
// Uses the playwright install from ui/ (cd ui && npm ci && npx playwright
// install chromium). Set CHROME to use another Chromium binary.
import { createRequire } from "node:module";
import { mkdirSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const require = createRequire(join(here, "../../ui/package.json"));
const { chromium } = require("playwright");

const [svg, out, fps = "30", seconds = "120"] = process.argv.slice(2);
if (!svg || !out) {
  console.error("usage: node cmd/svg-generator/frames.mjs <svg> <outdir> [fps=30] [seconds=120]");
  process.exit(2);
}
mkdirSync(out, { recursive: true });

const browser = await chromium.launch(process.env.CHROME ? { executablePath: process.env.CHROME } : {});
const page = await browser.newPage({ viewport: { width: 1280, height: 720 } });
await page.goto(pathToFileURL(resolve(svg)).href);
await page.evaluate(() => document.getAnimations().forEach((a) => a.pause()));

const total = Math.round(Number(fps) * Number(seconds));
for (let i = 0; i < total; i++) {
  const ms = (i / Number(fps)) * 1000;
  await page.evaluate((ms) => document.getAnimations().forEach((a) => (a.currentTime = ms)), ms);
  await page.screenshot({ path: join(out, `f${String(i).padStart(5, "0")}.png`) });
  if (i % 300 === 0) console.log(`frame ${i}/${total}`);
}
await browser.close();
