import { test, expect } from "./test";
import { api, info, createForm, savedRecord } from "./helpers/workspace";

test.describe.configure({ mode: "parallel" });
for (const layout of ["desktop", "mobile"])
  test(`text and n-gram retention create edit expert ${layout}`, async ({
    page,
    request,
  }) => {
    await page.setViewportSize(
      layout === "mobile"
        ? { width: 390, height: 844 }
        : { width: 1440, height: 1000 },
    );
    await createForm(page, await info(request), {
      name: `Retention ${layout}`,
      strategy: "breadth_first",
      scope: "same_domain",
      source: "urls",
      connection: "direct",
      drain: true,
    });
    const retention = page.getByLabel("Retain text content and n-grams", {
      exact: true,
    });
    await expect(retention).not.toBeChecked();
    await retention.check();
    await page.getByRole("button", { name: "Create", exact: true }).click();
    const record = await savedRecord(page, request);
    expect(record.definition.retain_text_content).toBe(true);
    await page.reload();
    await page.getByRole("button", { name: "Edit", exact: true }).click();
    await expect(retention).toBeChecked();
    await retention.uncheck();
    await page.getByRole("button", { name: "Save draft", exact: true }).click();
    await expect
      .poll(
        async () =>
          (await api(request, "detail", { crawl_id: record.id })).draft
            ?.retain_text_content,
      )
      .toBe(false);
    await page.reload();
    await page.getByRole("button", { name: "Edit", exact: true }).click();
    await expect(retention).not.toBeChecked();
    await page.getByText("Worker pipeline", { exact: true }).click();
    await page.route("**/crawls/pipeline", async (route) => {
      await new Promise((resolve) => setTimeout(resolve, 500));
      await route.continue();
    });
    await page
      .getByRole("button", { name: "Edit pipeline JSON", exact: true })
      .click();
    await expect(retention).toBeDisabled();
    const editor = page.getByLabel("Worker pipeline JSON", { exact: true });
    await expect(editor).toBeVisible();
    await page.unroute("**/crawls/pipeline");
    await expect(retention).not.toBeChecked();
    await retention.check();
    await page
      .getByRole("button", { name: "Apply storage settings", exact: true })
      .click();
    await expect
      .poll(
        async () =>
          JSON.parse(await editor.inputValue()).config.retain_text_content,
      )
      .toBe(true);
    await retention.uncheck();
    await page
      .getByRole("button", { name: "Apply storage settings", exact: true })
      .click();
    await expect
      .poll(
        async () =>
          JSON.parse(await editor.inputValue()).config.retain_text_content,
      )
      .toBe(false);
    await page.getByRole("button", { name: "Save draft", exact: true }).click();
    expect(
      (await api(request, "pipeline", { crawl_id: record.id })).configuration
        .config.retain_text_content,
    ).toBe(false);
  });

for (const layout of ["desktop", "mobile"])
  test(`retention execution preparation and removal ${layout}`, async ({
    page,
    request,
  }) => {
    const { startFixture } = await import("./globalSetup.mjs");
    const fixture = await startFixture();
    const { base, setWorkspaceBase } = await import("./helpers/workspace");
    const previous = base;
    setWorkspaceBase(fixture.url);
    const { readFile, readdir } = await import("node:fs/promises");
    try {
      await page.setViewportSize(
        layout === "mobile"
          ? { width: 390, height: 844 }
          : { width: 1440, height: 1000 },
      );
      await createForm(page, await info(request), {
        name: `Retention execution ${layout}`,
        strategy: "breadth_first",
        scope: "same_domain",
        source: "urls",
        connection: "direct",
        drain: true,
        path: "body-fixed",
      });
      await page
        .getByLabel("Retain text content and n-grams", { exact: true })
        .check();
      await page.getByRole("button", { name: "Create", exact: true }).click();
      const record = await savedRecord(page, request);
      await page.getByRole("button", { name: "Edit", exact: true }).click();
      await page.getByText("Worker pipeline", { exact: true }).click();
      await page
        .getByRole("button", { name: "Edit pipeline JSON", exact: true })
        .click();
      const editor = page.getByLabel("Worker pipeline JSON", { exact: true });
      const pipeline = JSON.parse(await editor.inputValue());
      pipeline.workers
        .find((w) =>
          ["composite_extractor", "frontier_next_processor"].includes(w.type),
        )
        .parameters.enabled.push("ngram");
      await editor.fill(JSON.stringify(pipeline));
      await page
        .getByRole("button", { name: "Save and restart", exact: true })
        .click();
      await expect(page.locator(".crawl-state")).toHaveText("completed", {
        timeout: 30000,
      });
      const detail = await api(request, "detail", { crawl_id: record.id });
      const run = detail.runs.at(-1);
      const runRoot = `${fixture.storage}/crawls/${record.id}/runs/${run.id}`;
      const historyFiles = (await readdir(runRoot, { recursive: true })).filter(
        (name) => name.endsWith("results.jsonl"),
      );
      expect(historyFiles).toHaveLength(1);
      const path = `${runRoot}/${historyFiles[0]}`;
      const before = await readFile(path, "utf8");
      const records = before.trim().split("\n").map(JSON.parse);
      expect(
        records.some((r) => Object.hasOwn((r.message || r).features, "text")),
      ).toBe(true);
      expect(
        records.some((r) => Object.hasOwn((r.message || r).features, "ngram")),
      ).toBe(true);
      await page.getByRole("button", { name: "Edit", exact: true }).click();
      const retention = page.getByLabel("Retain text content and n-grams", {
        exact: true,
      });
      await retention.uncheck();
      await page
        .getByRole("button", { name: "Apply storage settings", exact: true })
        .click();
      await page
        .getByRole("button", { name: "Save draft", exact: true })
        .click();
      await expect(page.getByText(/Draft saved/)).toBeVisible();
      expect(await readFile(path, "utf8")).toBe(before);
      await page.getByRole("button", { name: "Edit", exact: true }).click();
      await page
        .getByRole("button", { name: "Save and restart", exact: true })
        .click();
      await expect(page.locator(".crawl-state")).toHaveText("completed", {
        timeout: 30000,
      });
      const updated = await api(request, "detail", { crawl_id: record.id });
      expect(updated.runs.at(-1).id).toBe(run.id);
      expect(updated.runs.at(-1).expert.config.retain_text_content).toBe(false);
      expect(await readFile(path, "utf8")).toBe(before);
      await page.getByRole("button", { name: "Edit", exact: true }).click();
      await page.getByText("Storage maintenance", { exact: true }).click();
      await page
        .getByRole("button", { name: "Prepare text removal", exact: true })
        .click();
      await expect
        .poll(
          async () =>
            Object.values(
              await api(request, "operations", { crawl_id: record.id }),
            ).find((o) => o.action === "text_prepare")?.state,
        )
        .toBe("completed");
      expect(await readFile(path, "utf8")).toBe(before);
      await page
        .getByRole("button", { name: "Remove text and n-grams", exact: true })
        .click();
      const dialog = page.getByRole("dialog", {
        name: "Remove text and n-grams",
        exact: true,
      });
      await expect(
        dialog.getByRole("button", { name: "Confirm removal", exact: true }),
      ).toBeDisabled();
      await dialog
        .getByRole("button", { name: "Cancel removal", exact: true })
        .click();
      await expect(dialog).toHaveCount(0);
      expect(await readFile(path, "utf8")).toBe(before);
      await page
        .getByRole("button", { name: "Remove text and n-grams", exact: true })
        .click();
      await dialog
        .getByLabel("Recovery-copy verification", { exact: true })
        .setInputFiles({
          name: "copies.json",
          mimeType: "application/json",
          buffer: Buffer.from('{"copies":[]}'),
        });
      await dialog
        .getByLabel("All known project copies verified", { exact: true })
        .check();
      await dialog
        .getByRole("button", { name: "Confirm removal", exact: true })
        .click();
      await expect
        .poll(
          async () =>
            Object.values(
              await api(request, "operations", { crawl_id: record.id }),
            ).find((o) => o.action === "text_remove")?.state,
        )
        .toBe("completed");
      const after = (await readFile(path, "utf8"))
        .trim()
        .split("\n")
        .map(JSON.parse);
      expect(after).toHaveLength(records.length);
      expect(after.map((r) => r.id)).toEqual(records.map((r) => r.id));
      for (const r of after) {
        expect(r.message.features).not.toHaveProperty("text");
        expect(r.message.features).not.toHaveProperty("ngram");
        expect(r.message.analysis_evidence.version).toBe(1);
      }
      await fixture.restart();
      const restored = await api(request, "detail", { crawl_id: record.id });
      expect(restored.runs.at(-1).id).toBe(run.id);
      expect(restored.runs.at(-1).expert.config.retain_text_content).toBe(
        false,
      );
    } finally {
      setWorkspaceBase(previous);
      await fixture.stop();
    }
  });
