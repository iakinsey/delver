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

let fixture, previous;
test.describe.configure({ mode: "serial" });
test.beforeAll(async () => {
  fixture = await (await import("./globalSetup.mjs")).startFixture();
  previous = base;
  setWorkspaceBase(fixture.url);
});
test.afterAll(async () => {
  setWorkspaceBase(previous);
  await fixture?.stop();
});

for (const layout of ["desktop", "mobile"]) {
  test(`frontier format recovery controls use persisted operations ${layout}`, async ({
    page,
    request,
  }) => {
    test.setTimeout(90000);
    await page.setViewportSize(
      layout === "mobile"
        ? { width: 390, height: 844 }
        : { width: 1440, height: 1000 },
    );
    await createForm(page, await info(request), {
      name: `Origin recovery ${layout}`,
      strategy: "host_diverse",
      scope: "same_domain",
      source: "urls",
      connection: "direct",
      drain: false,
    });
    // This scenario intentionally exercises the legacy backend. Expanded
    // pattern detection has no legacy executor and must be disabled first.
    await page.getByText("Trap detection", { exact: true }).click();
    await page
      .getByRole("checkbox", { name: "Expanded trap detection", exact: true })
      .uncheck();
    await page
      .getByRole("button", { name: "Create and start", exact: true })
      .click();
    const record = await savedRecord(page, request);
    try {
      await expect(page.locator(".crawl-state")).toHaveText("running");
      const live = await api(request, "detail", { crawl_id: record.id });
      const rid = live.runs.at(-1).id;
      const rejected = `running-restore-${layout}`;
      // Real state precondition failure creates a resumable operation; no API
      // response mocking or replacement of ordinary crawl controls.
      await api(request, "command", {
        crawl_id: record.id,
        run_id: rid,
        revision: live.revision,
        action: "origin_restore",
        id: rejected,
      });
      await expect
        .poll(
          async () =>
            Object.values(
              await api(request, "operations", { crawl_id: record.id }),
            ).find((o) => o.id === rejected)?.state,
        )
        .toBe("failed");
      await page.getByRole("button", { name: "Stop", exact: true }).click();
      await expect(page.locator(".crawl-state")).toHaveText("stopped");
      await page.getByRole("button", { name: "Edit", exact: true }).click();
      await page.getByText("Storage maintenance", { exact: true }).click();
      const jobs = page.getByLabel("Maintenance operations", { exact: true });
      const failed = jobs
        .locator(":scope > section")
        .filter({ hasText: "Frontier restoration · failed" });
      await expect(failed).toContainText(/pause or stop/i);
      await failed.getByRole("button", { name: "Resume", exact: true }).click();
      await expect
        .poll(async () =>
          Object.values(
            await api(request, "operations", { crawl_id: record.id }),
          ).some(
            (o) =>
              o.action === "origin_restore" &&
              o.id !== rejected &&
              o.state === "completed",
          ),
        )
        .toBe(true);
      await expect(jobs).toContainText("Frontier restoration · completed");
      const stopped = await api(request, "detail", { crawl_id: record.id });
      expect(stopped.runs).toHaveLength(1);
      expect(stopped.runs[0].id).toBe(rid);
      expect(stopped.runs[0].state).toBe("stopped");
      await api(request, "command", {
        crawl_id: record.id,
        run_id: rid,
        revision: stopped.revision,
        action: "origin_migrate",
        id: `migrate-${layout}`,
      });
      await expect
        .poll(
          async () =>
            Object.values(
              await api(request, "operations", { crawl_id: record.id }),
            ).find((o) => o.id === `migrate-${layout}`)?.state,
        )
        .toBe("completed");
      await expect(jobs).toContainText("Frontier migration · completed");
      await expect(jobs).toContainText(/Records \d+/);
      await fixture.restart();
      await page.reload();
      await page.getByRole("button", { name: "Edit", exact: true }).click();
      await page.getByText("Storage maintenance", { exact: true }).click();
      await expect(
        page.getByLabel("Maintenance operations", { exact: true }),
      ).toContainText("Frontier migration · completed");
      await page.goto(`${base}/crawls/${record.id}`);
      await page.getByRole("button", { name: "Resume", exact: true }).click();
      await expect(page.locator(".crawl-state")).toHaveText("running");
      const resumed = await api(request, "detail", { crawl_id: record.id });
      expect(resumed.runs).toHaveLength(1);
      expect(resumed.runs[0].id).toBe(rid);
      expect(resumed.definition.retain_text_content).toBe(false);
    } finally {
      await cleanup(request, record);
    }
  });
}

for (const layout of ["desktop", "mobile"]) {
  test(`native frontier migration preserves the run across restart ${layout}`, async ({
    page,
    request,
  }) => {
    test.setTimeout(90000);
    await page.setViewportSize(
      layout === "mobile"
        ? { width: 390, height: 844 }
        : { width: 1440, height: 1000 },
    );
    await createForm(page, await info(request), {
      name: `Native migration ${layout}`,
      strategy: "host_diverse",
      scope: "same_domain",
      source: "urls",
      connection: "direct",
      drain: true,
    });
    // Match the permanent-retention, drain configuration supported by the
    // production cutover. Finite retention and revisits remain explicit errors.
    for (const label of [
      "Completed records",
      "Failed records",
      "URL deduplication",
    ])
      await page
        .getByRole("checkbox", { name: `${label}: no expiry`, exact: true })
        .check();
    await page
      .getByRole("button", { name: "Create and start", exact: true })
      .click();
    const record = await savedRecord(page, request);
    try {
      await expect(page.locator(".crawl-state")).toHaveText("completed", {
        timeout: 30000,
      });
      const before = await api(request, "detail", { crawl_id: record.id });
      const rid = before.runs.at(-1).id;
      await api(request, "command", {
        crawl_id: record.id,
        run_id: rid,
        revision: before.revision,
        action: "frontier_migrate",
        id: `native-migrate-${layout}`,
      });
      await expect
        .poll(async () => {
          const job = Object.values(
            await api(request, "operations", { crawl_id: record.id }),
          ).find((o) => o.id === `native-migrate-${layout}`);
          return { state: job?.state, error: job?.error || "" };
        })
        .toEqual({ state: "completed", error: "" });
      await page.getByRole("button", { name: "Edit", exact: true }).click();
      await page.getByText("Storage maintenance", { exact: true }).click();
      await expect(
        page.getByLabel("Maintenance operations", { exact: true }),
      ).toContainText("Frontier migration · completed");
      await fixture.restart();
      await page.goto(`${base}/crawls/${record.id}`);
      await expect(page.locator(".crawl-state")).toHaveText("completed", {
        timeout: 30000,
      });
      await page.getByRole("button", { name: "Edit", exact: true }).click();
      await page.getByText("Storage maintenance", { exact: true }).click();
      await expect(
        page.getByLabel("Maintenance operations", { exact: true }),
      ).toContainText("Frontier migration · completed");
      const after = await api(request, "detail", { crawl_id: record.id });
      expect(after.runs).toHaveLength(1);
      expect(after.runs[0].id).toBe(rid);
      expect(after.runs[0].frontier_backend).toBe("origin-first-v1");
      expect(after.definition).toEqual(before.definition);
      expect(after.definition.retain_text_content).toBe(false);
    } finally {
      await cleanup(request, record);
    }
  });
}
