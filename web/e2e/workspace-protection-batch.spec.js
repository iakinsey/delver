import { test, expect } from "./test";
import {
  base,
  setWorkspaceBase,
  api,
  info,
  createForm,
  savedRecord,
} from "./helpers/workspace";

test.describe.configure({ mode: "serial" });
for (const layout of ["desktop", "mobile"]) {
  test(`historical protection batch, failure, retry and resume ${layout}`, async ({
    page,
    request,
  }) => {
    const fixture = await (await import("./globalSetup.mjs")).startFixture();
    const previous = base;
    setWorkspaceBase(fixture.url);
    const policy = async (action, data = {}) => {
      const response = await request.post(`${base}/workspace/protection`, {
        data: { action, ...data },
      });
      const value = await response.json();
      expect(value.success, value.error).toBe(true);
      return value.data;
    };
    try {
      await page.setViewportSize(
        layout === "mobile"
          ? { width: 390, height: 844 }
          : { width: 1440, height: 1000 },
      );
      const f = await info(request);
      await createForm(page, f, {
        name: `Protection batch ${layout}`,
        connection: "direct",
        source: "urls",
        strategy: "breadth_first",
        scope: "same_origin",
        drain: true,
      });
      await page
        .getByLabel("Retain text content and n-grams", { exact: true })
        .check();
      await page
        .getByRole("button", { name: "Create and start", exact: true })
        .click();
      const record = await savedRecord(page, request);
      await expect(page.locator(".crawl-state")).toHaveText("completed");
      const before = await api(request, "detail", { crawl_id: record.id });
      const run = before.runs.at(-1);
      expect(
        (
          await request.post(`${base}/fixture/protection-history`, {
            data: { crawl_id: record.id },
          })
        ).status(),
      ).toBe(204);
      expect(
        (
          await request.post(`${base}/fixture/protection-fault`, {
            data: { crawl_id: record.id, enabled: true },
          })
        ).status(),
      ).toBe(204);
      await page.goto(`${base}/workspace/configuration?view=restricted`);
      const initial = await policy("state");
      await page
        .getByLabel("Rule mode 1", { exact: true })
        .selectOption("phrase");
      await page
        .getByLabel("Phrases 1", { exact: true })
        .fill("synthetic block indicator");
      await page
        .getByRole("button", { name: "Save rules", exact: true })
        .click();
      await expect
        .poll(async () => (await policy("state")).rules[0].phrases)
        .toEqual(["synthetic block indicator"]);
      await page
        .getByText("Stored-content reassessment", { exact: true })
        .click();
      await page
        .getByLabel("Reassessment crawl", { exact: true })
        .selectOption(record.id);
      await page
        .getByRole("button", { name: "Reassess stored history", exact: true })
        .click();
      await expect
        .poll(
          async () =>
            (await policy("incidents", { query: "batch-protection-" })).filter(
              (i) => i.state === "failed",
            ).length,
        )
        .toBe(3);
      const failed = await policy("incidents", { query: "batch-protection-" });
      expect(new Set(failed.map((i) => i.progress.cleanup_leader)).size).toBe(
        1,
      );
      expect(failed.every((i) => i.rule_id === initial.rules[0].id)).toBe(true);
      await page
        .getByLabel("Search incidents", { exact: true })
        .fill("batch-protection-");
      await page.getByRole("button", { name: "Search", exact: true }).click();
      await page
        .getByRole("button", { name: /batch-protection-1\.test.*failed/ })
        .click();
      const report = page.getByRole("region", {
        name: "Incident report",
        exact: true,
      });
      await expect(report).toContainText("batch-protection-1.test");
      await expect(report).not.toContainText("batch-protection-0.test");
      await expect(report).toContainText("1 selected sites");
      expect(
        (
          await request.post(`${base}/fixture/protection-fault`, {
            data: { crawl_id: record.id, enabled: false },
          })
        ).status(),
      ).toBe(204);
      await report
        .getByRole("button", { name: "Retry purge", exact: true })
        .click();
      await expect
        .poll(
          async () =>
            (await policy("incidents", { query: "batch-protection-" })).filter(
              (i) => i.state === "completed",
            ).length,
        )
        .toBe(3);
      await expect(report).toContainText("completed");
      await expect(
        page.getByRole("button", { name: "Resume reassessment", exact: true }),
      ).toBeVisible();
      await page
        .getByRole("button", { name: "Resume reassessment", exact: true })
        .click();
      await expect
        .poll(
          async () =>
            Object.values(
              await api(request, "operations", { crawl_id: record.id }),
            ).filter(
              (o) =>
                o.action === "protection_reassess" && o.state === "completed",
            ).length,
        )
        .toBe(1);
      const after = await api(request, "detail", { crawl_id: record.id });
      expect(after.runs).toHaveLength(1);
      expect(after.runs[0].id).toBe(run.id);
      expect(after.runs[0].definition.retain_text_content).toBe(true);
      expect(after.runs[0].summary.fetch.totals.attempts).toBe(
        before.runs[0].summary.fetch.totals.attempts,
      );
      await page.goto(`${base}/crawls/${record.id}`);
      await page.getByRole("button", { name: "Edit", exact: true }).click();
      await expect(
        page.getByLabel("Retain text content and n-grams", { exact: true }),
      ).toBeChecked();
    } finally {
      setWorkspaceBase(previous);
      await fixture.stop();
    }
  });
}
