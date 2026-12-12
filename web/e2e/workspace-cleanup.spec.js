import { test, expect } from "./test";
import {
  base,
  setWorkspaceBase,
  api,
  info,
  createForm,
  savedRecord,
  cleanup,
} from "./helpers/workspace";

test.describe.configure({ mode: "serial" });
for (const layout of ["desktop", "mobile"]) {
  test(`protection cleanup status and unrelated progress ${layout}`, async ({
    page,
    request,
  }) => {
    const fixture = await (await import("./globalSetup.mjs")).startFixture();
    const previous = base;
    setWorkspaceBase(fixture.url);
    let record;
    const token = crypto.randomUUID();
    const gate = async (action) =>
      (
        await request.post(`${base}/fixture/cleanup`, {
          data: { token, action },
        })
      ).json();
    try {
      await page.setViewportSize(
        layout === "mobile"
          ? { width: 390, height: 844 }
          : { width: 1440, height: 1000 },
      );
      await createForm(page, await info(request), {
        name: `Cleanup ${layout}`,
        connection: "direct",
        source: "urls",
        strategy: "breadth_first",
        scope: "same_origin",
        drain: false,
        revisit: "100ms",
      });
      await page.getByRole("button", { name: "Create", exact: true }).click();
      record = await savedRecord(page, request);
      await page.getByRole("button", { name: "Edit", exact: true }).click();
      await page.getByText("Worker pipeline", { exact: true }).click();
      await page
        .getByRole("button", { name: "Edit pipeline JSON", exact: true })
        .click();
      const editor = page.getByLabel("Worker pipeline JSON", { exact: true });
      const pipeline = JSON.parse(await editor.inputValue());
      const outputWorker = pipeline.workers.find((w) =>
        ["frontier_next_processor", "jsonl_sink"].includes(w.type),
      );
      expect(outputWorker).toBeTruthy();
      pipeline.resources.push({
        name: "cleanup-gate",
        type: "fixture_cleanup_gate",
        parameters: { token },
      });
      await editor.fill(JSON.stringify(pipeline, null, 2));
      await page
        .getByRole("button", { name: "Save draft", exact: true })
        .click();
      await page.getByRole("button", { name: "Start", exact: true }).click();
      await expect(page.locator(".crawl-state")).toHaveText("running");
      const initial = await api(request, "detail", { crawl_id: record.id });
      const rid = initial.runs.at(-1).id;
      // The custom fixture pipeline uses the normal saved-result importer.
      // Finish its initial history index before holding physical cleanup open.
      await expect
        .poll(async () => {
          const report = await api(request, "report", { crawl_id: record.id });
          return !report.backfill_pending && report.counts.visited > 0;
        })
        .toBe(true);
      await page.goto(`${base}/workspace/configuration?view=blocklists`);
      await page.getByRole("button", { name: "Add list", exact: true }).click();
      await page
        .getByLabel("List name", { exact: true })
        .fill(`Cleanup ${layout}`);
      await page
        .getByLabel("Entries", { exact: true })
        .fill("blocked-cleanup.test");
      await page
        .getByRole("button", { name: "Preview list", exact: true })
        .click();
      await page
        .getByRole("button", { name: /^(Activate and purge|Save list)$/ })
        .click();
      await expect.poll(async () => (await gate("status")).active).toBe(true);
      await page.goto(`${base}/crawls/${record.id}`);
      const cleanupTab = page.getByRole("tab", {
        name: "Cleanup",
        exact: true,
      });
      const commandsTab = page.getByRole("tab", {
        name: "Commands",
        exact: true,
      });
      const panel = page.getByRole("tabpanel");
      const status = page.getByLabel("Protection cleanup", { exact: true });
      await expect(commandsTab).toHaveAttribute("aria-selected", "true");
      await expect(status).toHaveCount(0);
      await commandsTab.focus();
      await page.keyboard.press("ArrowRight");
      await expect(cleanupTab).toBeFocused();
      await expect(cleanupTab).toHaveAttribute("aria-selected", "true");
      await expect(panel).toContainText("Cleanup active");
      await page.keyboard.press("Home");
      await expect(commandsTab).toBeFocused();
      await expect(status).toHaveCount(0);
      await cleanupTab.click();
      await expect(status).toContainText("Cleanup active");
      await expect(status).toContainText("purging");
      await expect(status).toContainText("Records scanned");
      await page.screenshot({
        path: test.info().outputPath(`cleanup-active-${layout}.png`),
        fullPage: true,
      });
      await expect(page.locator(".crawl-state")).toHaveText("running");
      const before = (await api(request, "detail", { crawl_id: record.id }))
        .runtime.runtime.workers[outputWorker.name].processed;
      await expect
        .poll(
          async () =>
            (await api(request, "detail", { crawl_id: record.id })).runtime
              .runtime.workers[outputWorker.name].processed,
          { timeout: 15000 },
        )
        .toBeGreaterThan(before + 2);
      // Unrelated compact reads remain usable while physical deletion is held.
      await page
        .getByRole("navigation", { name: "Crawl views" })
        .getByRole("button", { name: "Logs", exact: true })
        .click();
      await expect(
        page.getByRole("region", { name: "Saved crawl records" }),
      ).toBeVisible();
      await expect(page.locator("tbody tr").first()).toBeVisible();
      await expect(page.getByRole("alert")).toHaveCount(0);
      const records = await api(request, "records", {
        crawl_id: record.id,
        run_id: rid,
      });
      expect(records.rows.length).toBeGreaterThan(0);
      const selectedHost = new URL(records.rows[0].uri).hostname;
      await page
        .getByRole("navigation", { name: "Crawl views" })
        .getByRole("button", { name: "Search", exact: true })
        .click();
      await page
        .getByRole("combobox", { name: "Search host", exact: true })
        .fill(selectedHost);
      const hostReady = page.waitForResponse(
        (response) =>
          response.url().endsWith("/crawls/host_report") && response.ok(),
      );
      await page
        .getByRole("combobox", { name: "Search host", exact: true })
        .press("Enter");
      expect((await (await hostReady).json()).success).toBe(true);
      await expect(page.getByRole("alert")).toHaveCount(0);
      await page
        .getByRole("navigation", { name: "Crawl views" })
        .getByRole("button", { name: "Network", exact: true })
        .click();
      await page.getByText("Generation parameters", { exact: true }).click();
      await page.getByLabel("Exclude orphans", { exact: true }).uncheck();
      const tileReady = page.waitForResponse(
        (response) =>
          response.url().endsWith("/crawls/atlas_tile") && response.ok(),
      );
      await page.getByRole("button", { name: "Generate", exact: true }).click();
      await expect(
        page.getByRole("button", { name: "Regenerate", exact: true }),
      ).toBeEnabled();
      const canvas = page.getByLabel("Interactive host network", {
        exact: true,
      });
      await expect(canvas).toBeVisible();
      const graphRequest = { crawl_id: record.id, hide_traps: true };
      const graph = await api(request, "atlas_status", graphRequest);
      expect(graph.snapshot.hosts).toBeGreaterThan(0);
      expect((await (await tileReady).json()).success).toBe(true);
      await expect(
        page.getByRole("status").filter({ hasText: /hosts in view/ }),
      ).toBeVisible();
      await canvas.hover();
      const zoomReady = page.waitForResponse(
        (response) =>
          response.url().endsWith("/crawls/atlas_view") && response.ok(),
      );
      await page.mouse.wheel(0, -300);
      const zoom = await (await zoomReady).json();
      expect(zoom.success).toBe(true);
      expect(zoom.data.snapshot).toBe(graph.snapshot.id);
      await expect
        .poll(
          async () =>
            (await api(request, "atlas_status", graphRequest)).snapshot.id,
        )
        .toBe(graph.snapshot.id);
      await expect.poll(async () => (await gate("status")).active).toBe(true);
      await page.screenshot({
        path: test.info().outputPath(`cleanup-network-${layout}.png`),
        fullPage: true,
      });
      await page
        .getByRole("navigation", { name: "Crawl views" })
        .getByRole("button", { name: "Crawl", exact: true })
        .click();
      await page.getByRole("tab", { name: "Cleanup", exact: true }).click();
      await expect(status).toContainText("Cleanup active");
      await gate("fail");
      await expect(status).toContainText("Cleanup failed");
      await expect(status).toContainText("synthetic cleanup failure");
      await gate("clear");
      await page.goto(`${base}/workspace/configuration?view=restricted`);
      await page
        .getByRole("button", { name: new RegExp(`Cleanup ${layout}.*failed`) })
        .click();
      await page
        .getByRole("button", { name: "Retry purge", exact: true })
        .click();
      await expect
        .poll(
          async () =>
            (await api(request, "detail", { crawl_id: record.id })).cleanup
              .length,
        )
        .toBe(0);
      const after = await api(request, "detail", { crawl_id: record.id });
      expect(after.runs).toHaveLength(1);
      expect(after.runs[0].id).toBe(rid);
      expect(after.runtime.state).toBe("running");
      await page.goto(`${base}/crawls/${record.id}`);
      await expect(
        page.getByLabel("Protection cleanup", { exact: true }),
      ).toHaveCount(0);
      await page.getByRole("tab", { name: "Cleanup", exact: true }).click();
      await expect(page.getByRole("tabpanel")).toHaveText("Empty");
      await page.getByRole("tab", { name: "Commands", exact: true }).click();
      await expect(
        page.getByRole("tab", { name: "Commands", exact: true }),
      ).toHaveAttribute("aria-selected", "true");
      const backup = await (
        await request.post(`${base}/fixture/cleanup-backup`)
      ).json();
      await page.goto(`${base}/workspace/configuration?view=restricted`);
      await page.getByText("Recovery copies", { exact: true }).click();
      await page.getByLabel("Copy ID", { exact: true }).fill("cleanup-backup");
      await page.getByLabel("Copy host", { exact: true }).fill(backup.host);
      await page.getByLabel("Copy path", { exact: true }).fill(backup.path);
      await page.getByLabel("Copy SHA256", { exact: true }).fill(backup.sha256);
      await page
        .getByLabel("Copy format", { exact: true })
        .selectOption(backup.format);
      await page
        .getByRole("button", { name: "Register recovery copy", exact: true })
        .click();
      await expect
        .poll(
          async () =>
            (await api(request, "detail", { crawl_id: record.id })).cleanup[0]
              ?.state,
        )
        .toBe("waiting_for_recovery");
      await page.goto(`${base}/crawls/${record.id}`);
      await page.getByRole("tab", { name: "Cleanup", exact: true }).click();
      await expect(
        page.getByLabel("Protection cleanup", { exact: true }),
      ).toContainText("Local cleanup complete · Waiting for recovery copies");
      await expect(page.locator(".crawl-state")).toHaveText("running");
    } finally {
      if (record) await cleanup(request, record);
      setWorkspaceBase(previous);
      await fixture.stop();
    }
  });
}
