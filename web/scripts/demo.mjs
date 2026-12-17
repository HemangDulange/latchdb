// Films the crash lab for the README. Needs a built page and ffmpeg:
//   npm run build && node scripts/demo.mjs
import { execFileSync } from "node:child_process";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { pathToFileURL } from "node:url";
import { chromium } from "@playwright/test";

const root = join(import.meta.dirname, "..", "..");
const dir = mkdtempSync(join(tmpdir(), "latchdb-demo-"));
const browser = await chromium.launch({ channel: "chrome", args: ["--no-sandbox"] });
const page = await browser.newPage({ viewport: { width: 1280, height: 860 }, colorScheme: "light" });
await page.addInitScript(() => localStorage.setItem("latchdb-toured", "yes"));
await page.goto(pathToFileURL(join(root, "web", "dist", "crash-lab.html")).href);
await page.getByRole("heading", { name: "Session A" }).waitFor();

const frames = [];
async function shot(seconds) {
  const name = `${String(frames.length).padStart(3, "0")}.png`;
  await page.screenshot({ path: join(dir, name) });
  frames.push(`file '${name}'\nduration ${seconds}`);
}
const a = page.locator("[data-session=A]");
const step = page.getByRole("button", { name: /step, in session/ });

await page.getByRole("button", { name: "Power cut" }).click();
await page.waitForTimeout(300);
await shot(1.6);
for (let i = 0; i < 3; i++) {
  await step.click();
  await page.waitForTimeout(350);
  await shot(1.6);
}
await page.getByTestId("guide").getByRole("button", { name: "Pull the plug" }).click();
for (let i = 0; i < 6; i++) await shot(0.1); // the paper tears
await page.waitForTimeout(700);
await page.evaluate(() => scrollTo(0, 0));
await shot(2.2);
const next = page.getByRole("button", { name: "Next step" });
while (await next.isVisible()) {
  await next.click();
  await page.waitForTimeout(250);
  const title = await page.getByTestId("recovery").getByRole("heading", { level: 2 }).innerText();
  await shot(title.startsWith("Replay record") ? 0.7 : 1.8);
}
await page.getByTestId("fates").scrollIntoViewIfNeeded();
await page.waitForTimeout(250);
await shot(3.5);
await page.getByRole("button", { name: "Back to the database" }).click();
await a.getByRole("textbox").fill("SELECT owner, balance FROM accounts ORDER BY id;");
await a.getByRole("button", { name: "Run" }).click();
await a.locator("tbody tr").first().waitFor();
await a.evaluate((e) => e.scrollIntoView());
await page.waitForTimeout(250);
await shot(3);
await browser.close();

writeFileSync(join(dir, "list.txt"), `${frames.join("\n")}\nfile '${String(frames.length - 1).padStart(3, "0")}.png'\n`);
execFileSync("ffmpeg", ["-y", "-loglevel", "error", "-f", "concat", "-i", join(dir, "list.txt"), "-vf",
  "fps=10,scale=960:-1:flags=lanczos,split[a][b];[a]palettegen=max_colors=96:stats_mode=full[p];[b][p]paletteuse=dither=none:diff_mode=rectangle",
  "-loop", "0", join(root, "docs", "images", "crash-lab.gif")]);
rmSync(dir, { recursive: true });
console.log(`${frames.length} frames`);
