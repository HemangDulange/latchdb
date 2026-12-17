import { defineConfig } from "@playwright/test";

export default defineConfig({
  testDir: "tests",
  timeout: 60_000,
  retries: 0,
  workers: 2,
  use: {
    baseURL: "http://127.0.0.1:4173/latchdb/",
    channel: "chrome",
    launchOptions: { args: ["--no-sandbox"] },
  },
  webServer: { command: "npx vite preview --host 127.0.0.1 --port 4173 --strictPort", url: "http://127.0.0.1:4173/latchdb/", reuseExistingServer: true },
});
