import { defineConfig } from "@playwright/test";

const baseURL = "http://127.0.0.1:4178";

export default defineConfig({
  testDir: "./browser-tests",
  testMatch: "**/*.pw.ts",
  use: { baseURL },
  webServer: {
    command: "npm run start -- --host 127.0.0.1 --port 4178 --strictPort",
    url: baseURL,
  },
});
