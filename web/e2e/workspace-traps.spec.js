import { test, expect } from "./test";
import {
  base,
  info,
  createForm,
  savedRecord,
  api,
  cleanup,
} from "./helpers/workspace";

for (const layout of ["desktop", "mobile"]) {
  test(`trap survey configuration and pattern evidence ${layout}`, async ({
    page,
    request,
  }) => {
    await page.setViewportSize(
      layout === "mobile"
        ? { width: 390, height: 844 }
        : { width: 1440, height: 1000 },
    );
    const fixture = await info(request);
    await createForm(page, fixture, {
      name: `Survey ${layout}`,
      source: "urls",
      strategy: "trap_survey",
      scope: "same_origin",
      connection: "direct",
      drain: true,
      path: "protection/pattern?n=1",
    });
    await page.getByText("Trap detection", { exact: true }).click();
    await expect(
      page.getByRole("checkbox", {
        name: "Expanded trap detection",
        exact: true,
      }),
    ).toBeChecked();
    const patternFields = [
      ["Pattern observation window", "24"],
      ["Samples per pattern confirmation window", "6"],
      ["Pattern content similarity", "0.96"],
      ["Pattern redundancy", "0.92"],
      ["Minimum new URL fraction", "0.6"],
      ["Maximum pattern discovery novelty", "0.12"],
      ["Sampled sites per family", "12"],
      ["Exploration share (%)", "35"],
      ["Observations without new characterization", "12"],
    ];
    for (const [name, value] of patternFields)
      await page.getByLabel(name, { exact: true }).fill(value);
    for (const name of [
      "URL expansion",
      "Content-equivalent URL variants",
      "Repeated traversal ancestry",
      "Navigation cycles (observe only)",
      "Distribution anomalies (observe only)",
    ]) {
      const toggle = page.getByRole("checkbox", { name, exact: true });
      await toggle.uncheck();
      await toggle.check();
    }
    await page
      .getByLabel("Probe deliveries per pattern", { exact: true })
      .fill("24");
    await page
      .getByLabel("Probe deliveries per site", { exact: true })
      .fill("48");
    await page
      .getByLabel("Probe deliveries per family", { exact: true })
      .fill("120");
    await page.getByText("URL filters", { exact: true }).click();
    await page.getByLabel("Maximum depth", { exact: true }).fill("30");
    await page.getByText("Run limits", { exact: true }).click();
    await page.getByLabel("Fetch limit", { exact: true }).fill("60");
    await page
      .getByRole("button", { name: "Create and start", exact: true })
      .click();
    const record = await savedRecord(page, request);
    try {
      expect(record.definition.strategy).toBe("trap_survey");
      expect(record.definition.traps.survey.pattern_budget).toBe(24);
      await expect
        .poll(
          async () => {
            const p = await api(request, "traps", { crawl_id: record.id });
            return p.rows.some(
              (f) =>
                f.status === "suppressed" &&
                f.pattern === "/protection/pattern?n",
            );
          },
          { timeout: 45000 },
        )
        .toBe(true);
      await page
        .getByRole("navigation", { name: "Crawl views" })
        .getByRole("button", { name: "Traps", exact: true })
        .click();
      await expect(
        page.getByRole("heading", { name: "Traps", exact: true }),
      ).toBeVisible();
      const findings = await api(request, "traps", { crawl_id: record.id });
      const confirmed = findings.rows.find((f) => f.status === "suppressed");
      await page
        .getByRole("textbox", { name: "Host", exact: true })
        .fill(new URL(fixture.source).hostname);
      await page
        .getByRole("textbox", { name: "Family", exact: true })
        .fill(confirmed.family || "");
      await page
        .getByRole("combobox", { name: "Status", exact: true })
        .selectOption("suppressed");
      await page
        .getByRole("combobox", { name: "Mechanism", exact: true })
        .selectOption("content_equivalent_variants");
      await page.getByLabel("From", { exact: true }).fill("2020-01-01T00:00");
      await page.getByLabel("To", { exact: true }).fill("2099-01-01T00:00");
      await page
        .locator("form")
        .getByRole("button", { name: "Search", exact: true })
        .click();
      await expect(page.locator(".saved-record-table tbody tr")).toHaveCount(1);
      await page.getByLabel("To", { exact: true }).fill("2000-01-01T00:00");
      await page
        .locator("form")
        .getByRole("button", { name: "Search", exact: true })
        .click();
      await expect(page.getByRole("alert")).toHaveText("From must precede To");
      await page.getByLabel("From", { exact: true }).fill("1999-01-01T00:00");
      await page
        .locator("form")
        .getByRole("button", { name: "Search", exact: true })
        .click();
      await expect(page.locator(".saved-record-table tbody tr")).toHaveCount(0);
      await expect(
        page.getByRole("button", { name: "Next", exact: true }),
      ).toBeDisabled();
      await expect(
        page.getByRole("button", { name: "Previous", exact: true }),
      ).toBeDisabled();
      await page.getByLabel("From", { exact: true }).fill("2020-01-01T00:00");
      await page.getByLabel("To", { exact: true }).fill("2099-01-01T00:00");
      await page
        .locator("form")
        .getByRole("button", { name: "Search", exact: true })
        .click();
      await page.getByRole("button", { name: "Refresh", exact: true }).click();
      await expect(page.locator(".saved-record-table tbody tr")).toHaveCount(1);
      await page
        .getByRole("button", {
          name: new URL(fixture.source).hostname,
          exact: true,
        })
        .click();
      await expect(
        page.getByRole("heading", { name: "Evidence", exact: true }),
      ).toBeVisible();
      await expect(
        page.getByRole("cell", {
          name: "content equivalent variants",
          exact: true,
        }),
      ).toBeVisible();
      await expect(
        page.getByRole("cell", { name: "expanding url patterns", exact: true }),
      ).toBeVisible();
      await expect(
        page.getByRole("heading", {
          name: "Recorded host neighborhood",
          exact: true,
        }),
      ).toBeVisible();
      expect(
        await page.evaluate(
          () => document.documentElement.scrollWidth > innerWidth,
        ),
      ).toBe(false);
      await test.info().attach(`Traps ${layout}`, {
        body: await page.screenshot({ fullPage: true }),
        contentType: "image/png",
      });
      await page
        .getByRole("navigation", { name: "Crawl views" })
        .getByRole("button", { name: "Crawl", exact: true })
        .click();
      await page.getByRole("button", { name: "Edit", exact: true }).click();
      await page.getByText("Trap detection", { exact: true }).click();
      await expect(
        page.getByLabel("Probe deliveries per pattern", { exact: true }),
      ).toHaveValue("24");
      await expect(
        page.getByLabel("Probe deliveries per site", { exact: true }),
      ).toHaveValue("48");
      await expect(
        page.getByLabel("Probe deliveries per family", { exact: true }),
      ).toHaveValue("120");
      for (const [name, value] of patternFields)
        await expect(page.getByLabel(name, { exact: true })).toHaveValue(value);
      await page.getByText("Trap overrides", { exact: true }).click();
      const row = page
        .locator(".trap-override-row")
        .filter({ hasText: "/protection/pattern?n" });
      await row.getByRole("button", { name: "Exempt", exact: true }).click();
      await expect(
        row.getByRole("button", { name: "Re-enable", exact: true }),
      ).toBeEnabled({ timeout: 15000 });
      await expect
        .poll(
          async () =>
            (await api(request, "traps", { crawl_id: record.id })).rows.some(
              (f) => f.exempt,
            ),
          { timeout: 15000 },
        )
        .toBe(true);
      await row.getByRole("button", { name: "Re-enable", exact: true }).click();
      await expect
        .poll(
          async () =>
            (await api(request, "traps", { crawl_id: record.id })).rows.some(
              (f) => !f.exempt && f.status === "suppressed",
            ),
          { timeout: 15000 },
        )
        .toBe(true);
      await expect(
        page.getByRole("button", {
          name: "Analyze stored results",
          exact: true,
        }),
      ).toBeEnabled();
      await page
        .getByRole("button", { name: "Analyze stored results", exact: true })
        .click();
      await expect
        .poll(
          async () =>
            Object.values(
              await api(request, "operations", { crawl_id: record.id }),
            ).find((o) => o.action === "trap_analyze")?.state,
          { timeout: 20000 },
        )
        .toBe("completed");
      await page.getByText("Worker pipeline", { exact: true }).click();
      await page
        .getByRole("button", { name: "Edit pipeline JSON", exact: true })
        .click();
      const editor = page.getByLabel("Worker pipeline JSON", { exact: true });
      await expect(editor).toBeVisible();
      const pipeline = JSON.parse(await editor.inputValue());
      pipeline.resources.push({
        name: "trap-opaque",
        type: "fixture_pressure",
        parameters: { token: "opaque-trap", value: "EXACT_INTEGER" },
      });
      await editor.fill(
        JSON.stringify(pipeline).replace(
          '"EXACT_INTEGER"',
          "9007199254740993123",
        ),
      );
      await page.getByText("Trap detection", { exact: true }).click();
      await page
        .getByLabel("Pattern observation window", { exact: true })
        .fill("32");
      await page
        .getByRole("button", { name: "Apply trap settings", exact: true })
        .click();
      await expect(
        page.getByRole("button", { name: "Apply trap settings", exact: true }),
      ).toBeHidden();
      await expect(editor).toHaveValue(/9007199254740993123/);
      expect(
        JSON.parse(await editor.inputValue()).config.traps.expanded.window,
      ).toBe(32);
      await page
        .getByRole("button", { name: "Save draft", exact: true })
        .click();
      await expect(
        page.getByRole("button", { name: "Edit", exact: true }),
      ).toBeVisible();
      const saved = await api(request, "pipeline", { crawl_id: record.id });
      expect(saved.configuration_json).toContain("9007199254740993123");
      expect(
        JSON.parse(saved.configuration_json).config.traps.expanded.window,
      ).toBe(32);
    } finally {
      await cleanup(request, record);
    }
  });
}
