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
      const status = page.getByLabel("Protection cleanup", { exact: true });
      await expect(status).toContainText("Cleanup active");
      await expect(status).toContainText("purging");
      await expect(status).toContainText("Records scanned");
      await page.screenshot({
        path: test.info().outputPath(`cleanup-active-${layout}.png`),
        fullPage: true,
      });
      await expect(page.locator(".crawl-state")).toHaveText("running");
      const before = (await api(request, "detail", { crawl_id: record.id }))
        .runtime.runtime.workers.save.processed;
      await expect
        .poll(
          async () =>
            (await api(request, "detail", { crawl_id: record.id })).runtime
              .runtime.workers.save.processed,
          { timeout: 15000 },
        )
        .toBeGreaterThan(before + 2);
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
