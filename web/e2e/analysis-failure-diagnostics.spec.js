import { test, expect } from "./test";
import {
  base,
  api,
  info,
  createForm,
  savedRecord,
  cleanup,
} from "./helpers/workspace";

for (const layout of ["desktop", "mobile"]) {
  test(`native failure cause is inspectable ${layout}`, async ({
    page,
    request,
  }) => {
    await page.setViewportSize(
      layout === "mobile"
        ? { width: 390, height: 844 }
        : { width: 1440, height: 1000 },
    );
    await createForm(page, await info(request), {
      name: `Native diagnostic ${layout}`,
      strategy: "breadth_first",
      scope: "same_origin",
      source: "urls",
      connection: "direct",
      drain: false,
    });
    await page.getByRole("button", { name: "Create", exact: true }).click();
    const record = await savedRecord(page, request);
    try {
      await page.getByRole("button", { name: "Edit", exact: true }).click();
      await page.getByText("Worker pipeline", { exact: true }).click();
      await page
        .getByRole("button", { name: "Edit pipeline JSON", exact: true })
        .click();
      const editor = page.getByLabel("Worker pipeline JSON", { exact: true });
      const pipeline = JSON.parse(await editor.inputValue());
      const fetch = pipeline.workers.find((w) => w.type === "http_fetcher");
      expect(fetch).toBeTruthy();
      const queueName = fetch.inbox;
      fetch.type = "fixture_failure";
      fetch.parameters = { token: `native-diagnostic-${layout}` };
      await editor.fill(JSON.stringify(pipeline, null, 2));
      await page
        .getByRole("button", { name: "Save and restart", exact: true })
        .click();
      await expect
        .poll(async () => {
          const d = await api(request, "detail", { crawl_id: record.id });
          return d.runtime?.runtime?.queue_states?.[queueName]?.failed || 0;
        })
        .toBeGreaterThan(0);
      const detail = await api(request, "detail", { crawl_id: record.id });
      expect(detail.runs[0].frontier_backend).toBe("origin-first-v1");
      await page.getByText("Failed records", { exact: true }).click();
      await page.getByLabel("Queue", { exact: true }).fill(queueName);
      await page.getByRole("button", { name: "Inspect", exact: true }).click();
      await expect(
        page
          .getByText("Failed records", { exact: true })
          .locator("..")
          .getByText("fixture sink temporarily unavailable", { exact: true })
          .first(),
      ).toBeVisible();
      await page.reload();
      await page.getByText("Failed records", { exact: true }).click();
      await page.getByLabel("Queue", { exact: true }).fill(queueName);
      await page.getByRole("button", { name: "Inspect", exact: true }).click();
      await expect(
        page
          .getByText("Failed records", { exact: true })
          .locator("..")
          .getByText("fixture sink temporarily unavailable", { exact: true })
          .first(),
      ).toBeVisible();
    } finally {
      await cleanup(request, record);
    }
  });
}
