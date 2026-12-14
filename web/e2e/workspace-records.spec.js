import { test, expect } from "./test";
import { base, api, info, createForm, savedRecord } from "./helpers/workspace";
async function create(page, request) {
  await createForm(page, await info(request), {
    name: `Saved records ${crypto.randomUUID()}`,
    strategy: "breadth_first",
    scope: "open_web",
    source: "urls",
    connection: "http",
    drain: true,
    path: "report-root",
  });
  await page.getByText("URL filters", { exact: true }).click();
  await page.getByLabel("Maximum host hops", { exact: true }).fill("12");
  await page
    .getByRole("button", { name: "Create and start", exact: true })
    .click();
  const record = await savedRecord(page, request);
  await expect(page.locator(".crawl-state")).toHaveText("completed", {
    timeout: 45000,
  });
  return record;
}
for (const mobile of [false, true]) {
  test(`saved records search and pagination ${mobile ? "mobile" : "desktop"}`, async ({
    page,
    request,
    context,
  }) => {
    test.setTimeout(90000);
    if (mobile) await page.setViewportSize({ width: 390, height: 844 });
    const record = await create(page, request);
    await expect(page.getByText("Recent results", { exact: true })).toHaveCount(
      0,
    );
    await page
      .getByRole("navigation", { name: "Crawl views" })
      .getByRole("button", { name: "Logs", exact: true })
      .click();
    await expect(
      page.getByRole("region", { name: "Saved crawl records" }),
    ).toBeVisible();
    await expect(page.locator("tbody tr")).toHaveCount(50);
    if (mobile) {
      const table = page.getByRole("region", {
        name: "Record table",
        exact: true,
      });
      expect(
        await table.evaluate((el) => el.scrollWidth - el.clientWidth),
      ).toBeGreaterThan(0);
      expect(
        (
          await page
            .locator("tbody tr")
            .first()
            .locator("td")
            .nth(1)
            .boundingBox()
        ).width,
      ).toBeGreaterThanOrEqual(220);
      await table.focus();
      await page.keyboard.press("ArrowRight");
      await expect
        .poll(() => table.evaluate((el) => el.scrollLeft))
        .toBeGreaterThan(0);
      await table.evaluate((el) => {
        el.scrollLeft = 0;
      });
      expect(
        await page.evaluate(() => document.documentElement.scrollWidth),
      ).toBeLessThanOrEqual(390);
    }
    await context.setOffline(true);
    await expect(page.getByRole("alert")).toBeVisible({ timeout: 15000 });
    await context.setOffline(false);
    await expect(page.getByRole("alert")).toHaveCount(0, { timeout: 15000 });
    const first = await api(request, "records", { crawl_id: record.id });
    expect(first.rows).toHaveLength(50);
    expect(first.next).toBeTruthy();
    await page.getByRole("button", { name: "Next", exact: true }).click();
    await expect(page.getByText("Page 2", { exact: true })).toBeVisible();
    await expect(page.locator("tbody tr").first()).not.toContainText(
      first.rows[0].uri,
    );
    await page.getByRole("button", { name: "Previous", exact: true }).click();
    await expect(page.getByText("Page 1", { exact: true })).toBeVisible();
    await page.getByLabel("Host", { exact: true }).fill("crawl-proxy.invalid");
    await page.getByLabel("HTTP status", { exact: true }).fill("200");
    await page.getByLabel("Outcome", { exact: true }).selectOption("success");
    await page
      .locator(".saved-record-filters")
      .getByRole("button", { name: "Search", exact: true })
      .click();
    await expect(page.locator("tbody tr").first()).toContainText(
      "crawl-proxy.invalid",
    );
    expect(await page.locator("tbody tr").count()).toBeLessThan(50);
    const rootURI = await page
      .locator("tbody tr")
      .first()
      .locator("td")
      .nth(1)
      .innerText();
    const submitFilters = () =>
      page
        .locator(".saved-record-filters")
        .getByRole("button", { name: "Search", exact: true })
        .click();
    const emptyRecords = () =>
      expect(
        page.getByRole("region", { name: "Saved crawl records", exact: true }),
      ).toContainText("Empty");
    await page.getByLabel("URL prefix", { exact: true }).fill(rootURI);
    await page
      .getByLabel("Title or error", { exact: true })
      .fill("Host report root");
    await page.getByLabel("From", { exact: true }).fill("2000-01-01T00:00");
    await page.getByLabel("To", { exact: true }).fill("2100-01-01T00:00");
    await submitFilters();
    await expect(page.locator("tbody tr")).toHaveCount(1);
    await page
      .getByLabel("Title or error", { exact: true })
      .fill("no-matching-record-keywords");
    await submitFilters();
    await emptyRecords();
    await page
      .getByLabel("Title or error", { exact: true })
      .fill("Host report root");
    await page.getByLabel("To", { exact: true }).fill("2001-01-01T00:00");
    await submitFilters();
    await emptyRecords();
    await page.getByLabel("From", { exact: true }).fill("2100-01-01T00:00");
    await page.getByLabel("To", { exact: true }).fill("2101-01-01T00:00");
    await submitFilters();
    await emptyRecords();
    await page.getByLabel("From", { exact: true }).fill("2000-01-01T00:00");
    await page.getByLabel("To", { exact: true }).fill("2100-01-01T00:00");
    await page.getByLabel("HTTP status", { exact: true }).fill("500");
    await submitFilters();
    await emptyRecords();
    await page.getByLabel("HTTP status", { exact: true }).fill("200");
    await page.getByLabel("Outcome", { exact: true }).selectOption("failed");
    await submitFilters();
    await emptyRecords();
    await page.getByLabel("Outcome", { exact: true }).selectOption("success");
    await submitFilters();
    await expect(page.locator("tbody tr")).toHaveCount(1);
    await test.info().attach("saved-record-filter-coverage", {
      body: JSON.stringify({
        host: true,
        url_prefix: true,
        text: true,
        outcome: true,
        http_status: true,
        from: true,
        to: true,
      }),
      contentType: "application/json",
    });
    await page
      .locator("tbody tr")
      .first()
      .getByText("Details", { exact: true })
      .click();
    await expect(page.locator("tbody tr").first()).toContainText(
      "Content type",
    );
    await page
      .getByRole("button", { name: "Clear filters", exact: true })
      .click();
    await expect(page.locator("tbody tr")).toHaveCount(50);
    await page
      .getByLabel("URL prefix", { exact: true })
      .fill("http://never-recorded.invalid/");
    await page.getByLabel("Title or error", { exact: true }).fill("");
    await page
      .locator(".saved-record-filters")
      .getByRole("button", { name: "Search", exact: true })
      .click();
    await expect(
      page.getByRole("region", { name: "Saved crawl records" }),
    ).toContainText("Empty");
    await page.getByLabel("From", { exact: true }).fill("2030-01-02T00:00");
    await page.getByLabel("To", { exact: true }).fill("2030-01-01T00:00");
    await page
      .locator(".saved-record-filters")
      .getByRole("button", { name: "Search", exact: true })
      .click();
    await expect(page.getByRole("alert")).toContainText("From must precede To");
    await page
      .getByRole("button", { name: "Clear filters", exact: true })
      .click();
    await page.getByLabel("Run", { exact: true }).selectOption("all");
    await expect(page).toHaveURL(/all_runs=1/);
    await expect(page.locator("tbody tr")).toHaveCount(50);
    const detail = await api(request, "detail", { crawl_id: record.id });
    await page
      .getByLabel("Run", { exact: true })
      .selectOption(detail.runs[0].id);
    await expect(page).toHaveURL(/run_id=/);
    await page
      .getByRole("navigation", { name: "Crawl views" })
      .getByRole("button", { name: "Search", exact: true })
      .click();
    await expect(page).toHaveURL(/\/search\?run_id=/);
    await expect(
      page.getByRole("combobox", { name: "Search host" }),
    ).toBeVisible();
  });
  test(`host report and renamed navigation ${mobile ? "mobile" : "desktop"}`, async ({
    page,
    request,
  }) => {
    test.setTimeout(90000);
    if (mobile) await page.setViewportSize({ width: 390, height: 844 });
    const record = await create(page, request);
    const detail = await api(request, "detail", { crawl_id: record.id });
    await page.goto(
      `${base}/crawls/${record.id}/report?run_id=${detail.runs[0].id}`,
    );
    await expect(page).toHaveURL(/\/search\?run_id=/);
    const search = page.getByRole("combobox", { name: "Search host" });
    await search.fill("crawl-proxy.invalid");
    await search.press("Enter");
    await expect(
      page.getByRole("article", { name: "Host report" }),
    ).toContainText("crawl-proxy.invalid");
    await expect(
      page.getByRole("article", { name: "Host report" }),
    ).toContainText("Recorded attempts");
    await expect(
      page.getByRole("region", { name: "Directed host graph", exact: true }),
    ).toBeVisible();
    await search.fill("bridge.test");
    await search.press("Enter");
    await expect(page.locator(".host-report h2")).toHaveText("bridge.test");
    await expect(
      page.getByRole("article", { name: "Host report" }),
    ).toContainText("Latest recorded pages");
    await expect(page.locator(".report-toolbar")).toContainText("bridge.test");
    expect((await page.locator(".host-report").boundingBox()).y).toBeLessThan(
      (await page.locator(".report-canvas-shell").boundingBox()).y,
    );
    await expect(page.getByLabel("Run report metrics")).toHaveCount(0);
    await expect(
      page.getByText("Repeated-page families", { exact: true }),
    ).toHaveCount(0);
    expect(
      await page
        .getByRole("navigation", { name: "Crawl views" })
        .getByRole("button")
        .allTextContents(),
    ).toEqual(["Crawl", "Search", "Network", "Traps", "Logs"]);
  });
  test(`network unified panel statistics and families ${mobile ? "mobile" : "desktop"}`, async ({
    page,
    request,
  }) => {
    test.setTimeout(90000);
    if (mobile) await page.setViewportSize({ width: 390, height: 844 });
    const record = await create(page, request);
    await page
      .getByRole("navigation", { name: "Crawl views" })
      .getByRole("button", { name: "Network", exact: true })
      .click();
    await expect(page.getByLabel("Run report metrics")).toBeVisible();
    const panel = page.getByRole("region", { name: "Network", exact: true });
    await expect(
      panel.getByText("Generation parameters", { exact: true }),
    ).toBeVisible();
    await panel.getByRole("button", { name: "Generate", exact: true }).click();
    await expect(
      panel.getByRole("button", { name: "Regenerate", exact: true }),
    ).toBeEnabled({ timeout: 45000 });
    await expect(panel.getByLabel("Interactive host network")).toBeVisible();
    const stats = await page.getByLabel("Run report metrics").boundingBox(),
      network = await panel.boundingBox(),
      families = await page
        .getByText("Repeated-page families", { exact: true })
        .boundingBox();
    expect(stats.y).toBeLessThan(network.y);
    expect(families.y).toBeGreaterThan(network.y + network.height - 5);
    await panel.getByText("Generation parameters", { exact: true }).click();
    await expect(
      panel.getByLabel("Fold repeated-page families", { exact: true }),
    ).not.toBeChecked();
    await panel.getByLabel("Zoom in", { exact: true }).click();
    await page.getByText("Repeated-page families", { exact: true }).click();
    await expect(
      page.getByLabel("Find family or site", { exact: true }),
    ).toBeVisible();
  });
}
