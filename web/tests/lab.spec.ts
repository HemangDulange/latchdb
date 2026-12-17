import { expect, test, type Page } from "@playwright/test";
import { join } from "node:path";
import { pathToFileURL } from "node:url";

// Every test also fails if the page logs an error.
const errors = new WeakMap<Page, string[]>();

async function open(page: Page, url = "./", toured = true) {
  const list: string[] = [];
  errors.set(page, list);
  page.on("pageerror", (e) => list.push(String(e)));
  page.on("console", (m) => m.type() === "error" && list.push(m.text()));
  if (toured) await page.addInitScript(() => localStorage.setItem("latchdb-toured", "yes"));
  await page.goto(url);
  await expect(page.getByRole("heading", { name: "Session A" })).toBeVisible({ timeout: 30_000 });
}

test.afterEach(({ page }) => expect(errors.get(page) ?? []).toEqual([]));

const session = (page: Page, name: "A" | "B") => page.locator(`[data-session=${name}]`);

async function run(page: Page, name: "A" | "B", sql: string) {
  const s = session(page, name);
  await s.getByRole("textbox").fill(sql);
  await s.getByRole("button", { name: "Run" }).click();
  await expect(s.getByRole("button", { name: "Run" })).toBeEnabled();
  return s;
}

const step = (page: Page) => page.getByRole("button", { name: /step, in session/ }).click();

test("runs a query and shows errors where they are", async ({ page }) => {
  await open(page);
  const a = await run(page, "A", "SELECT owner, balance FROM accounts WHERE balance >= 100 ORDER BY balance DESC;");
  await expect(a.locator("tbody tr")).toHaveText(["Barbara310", "Grace250", "Ada100"]);
  await expect(a).toContainText("3 rows");
  await run(page, "A", "SELECT owner\nFROM acounts;");
  await expect(a.getByRole("alert")).toContainText("Error 42P01");
  await expect(a.getByRole("alert")).toContainText('relation "acounts" does not exist');
  await expect(a.locator("pre")).toHaveText("FROM acounts;\n     ^");
  await run(page, "A", "CREATE TABLE t (x INTEGER); INSERT INTO t VALUES (1), (NULL); SELECT x FROM t;");
  await expect(a.locator("tbody tr")).toHaveText(["1", "NULL"]);
});

test("shows the plan of a query with real row counts", async ({ page }) => {
  await open(page);
  await run(page, "B", "SELECT a.owner, count(*) FROM accounts a JOIN parcels p ON p.weight > a.id GROUP BY a.owner ORDER BY a.owner;");
  const plan = page.getByTestId("plan");
  await expect(plan).toContainText("Sort");
  await expect(plan).toContainText("HashAggregate");
  await expect(plan).toContainText("Seq Scan on parcels p");
  await expect(plan).toContainText("60 rows, expected 60");
});

test("splits index pages and shows the buffer pool", async ({ page }) => {
  await open(page);
  await page.getByRole("tab", { name: "Index pages" }).click();
  await expect(page.getByTestId("tree").locator("li")).toHaveCount(1);
  for (let i = 1; i <= 4; i++) {
    await page.getByRole("button", { name: "Insert 40 parcels" }).click();
    await expect(page.getByRole("tabpanel")).toContainText(`${60 + 40 * i} entries`);
  }
  await expect(page.getByTestId("tree").locator(".leaves li")).toHaveCount(2);
  await expect(page.getByRole("tabpanel")).toContainText("has split");
  await page.getByRole("tab", { name: "Buffer pool" }).click();
  await expect(page.getByTestId("pool").locator("li")).toHaveCount(32);
  await expect(page.getByTestId("pool").locator(".dirty").first()).toBeVisible();
});

for (const level of ["Snapshot", "Serializable"]) {
  test(`lost update is prevented under ${level}`, async ({ page }) => {
    await open(page);
    await page.getByRole("button", { name: "Lost update" }).click();
    await page.getByRole("radio", { name: level }).check();
    for (let i = 0; i < 4; i++) await step(page);
    await expect(session(page, "B")).toContainText("waiting for a row");
    await step(page); // A commits
    await expect(session(page, "B").getByRole("alert")).toContainText("Error 40001");
    await step(page);
    await step(page);
    await expect(session(page, "A").locator("tbody")).toHaveText("110");
    await expect(page.getByTestId("verdict")).toContainText("No update was lost");
  });

  test(`write skew under ${level}`, async ({ page }) => {
    await open(page);
    await page.getByRole("button", { name: "Write skew" }).click();
    await page.getByRole("radio", { name: level }).check();
    for (let i = 0; i < 7; i++) await step(page);
    const left = session(page, "A").locator("tbody");
    if (level === "Snapshot") {
      await expect(left).toHaveText("0");
      await expect(page.getByTestId("verdict")).toContainText("Nobody is on call");
    } else {
      await expect(session(page, "B").getByRole("alert")).toContainText("Error 40001");
      await expect(left).toHaveText("1");
      await expect(page.getByTestId("verdict")).toContainText("One doctor is still on call");
    }
  });
}

async function powerCut(page: Page) {
  await page.getByRole("button", { name: "Power cut" }).click();
  for (let i = 0; i < 3; i++) await step(page);
  await expect(session(page, "A").locator("tbody")).toContainText("Alan");
  await expect(page.locator(".bar.pending").first()).toBeVisible();
  await page.getByTestId("guide").getByRole("button", { name: "Pull the plug" }).click();
  const r = page.getByTestId("recovery");
  await expect(r).toContainText("The power fails");
  await expect(page.locator(".scrap .bar").first()).toBeVisible();
  // Walk through every step to the end.
  const titles: string[] = [];
  while (await r.getByRole("button", { name: "Next step" }).isVisible()) {
    await r.getByRole("button", { name: "Next step" }).click();
    titles.push(await r.getByRole("heading", { level: 2 }).innerText());
  }
  expect(titles.slice(0, 2)).toEqual(["Read the control file", "Find the end of the log"]);
  expect(titles.filter((t) => t.startsWith("Replay record")).length).toBeGreaterThan(3);
  expect(titles.slice(-2)).toEqual(["Decide which transactions count", "Open for business"]);
  const fates = page.getByTestId("fates");
  await expect(fates.locator("tr.lost")).toHaveCount(2);
  await expect(fates.locator("tr.lost", { hasText: "Alan" })).toContainText("had not committed");
  await expect(fates.locator("tr.restored")).toContainText("Ada, 100");
  await expect(fates.locator("tr.kept", { hasText: "Katherine" })).toContainText("commit record was synced");
  await page.getByRole("button", { name: "Back to the database" }).click();
  const a = await run(page, "A", "SELECT owner, balance FROM accounts ORDER BY id;");
  await expect(a.locator("tbody tr")).toHaveText(["Ada100", "Grace250", "Edsger80", "Barbara310", "Katherine500"]);
}

test("pulls the plug in the middle of a transaction and recovers", async ({ page }) => {
  await open(page);
  await powerCut(page);
});

test("pulling the plug wakes a session that was waiting", async ({ page }) => {
  await open(page);
  await run(page, "A", "BEGIN; UPDATE accounts SET balance = 1 WHERE id = 1;");
  await session(page, "B").getByRole("textbox").fill("UPDATE accounts SET balance = 2 WHERE id = 1;");
  await session(page, "B").getByRole("button", { name: "Run" }).click();
  await expect(session(page, "B")).toContainText("waiting for a row");
  await page.getByRole("button", { name: "Pull the plug" }).click();
  await page.getByRole("button", { name: "Skip to the result" }).click();
  await page.getByRole("button", { name: "Back to the database" }).click();
  const b = await run(page, "B", "SELECT balance FROM accounts WHERE id = 1;");
  await expect(b.locator("tbody")).toHaveText("100");
});

test("the single file works from file://", async ({ page }) => {
  await open(page, pathToFileURL(join(import.meta.dirname, "..", "dist", "crash-lab.html")).href);
  await powerCut(page);
});

test("the tour opens on the first visit only", async ({ page }) => {
  await open(page, "./", false);
  const tour = page.getByRole("dialog");
  await expect(tour).toContainText("This is a real database");
  for (let i = 0; i < 4; i++) await tour.getByRole("button", { name: "Next" }).click();
  await expect(tour).toContainText("Pull the plug");
  await tour.getByRole("button", { name: "Start" }).click();
  await expect(tour).toBeHidden();
  await page.reload();
  await expect(page.getByRole("heading", { name: "Session A" })).toBeVisible();
  await expect(tour).toBeHidden();
  await page.getByRole("button", { name: "Take the tour" }).click();
  await expect(tour).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(tour).toBeHidden();
});

test("remembers the theme", async ({ page }) => {
  await page.emulateMedia({ colorScheme: "light" });
  await open(page);
  await page.getByRole("button", { name: "Dark theme" }).click();
  await page.reload();
  await expect(page.getByRole("button", { name: "Light theme" })).toBeVisible();
  await expect(page.locator("html")).toHaveAttribute("data-theme", "dark");
});

test("fits a phone", async ({ page }) => {
  await page.setViewportSize({ width: 360, height: 740 });
  await open(page);
  const fits = () => page.evaluate(() => document.documentElement.scrollWidth <= innerWidth);
  expect(await fits()).toBe(true);
  await expect(session(page, "B")).toBeHidden();
  await page.getByRole("button", { name: "Session B" }).click();
  await expect(session(page, "B")).toBeVisible();
  for (const t of ["Index pages", "Buffer pool"]) {
    await page.getByRole("tab", { name: t }).click();
    expect(await fits()).toBe(true);
  }
  await page.getByRole("button", { name: "Pull the plug" }).click();
  await page.getByRole("button", { name: "Skip to the result" }).click();
  expect(await fits()).toBe(true);
});
