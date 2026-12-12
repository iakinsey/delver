import { test, expect } from "./test";
import {
  base,
  setWorkspaceBase,
  info,
  api,
  savedRecord,
} from "./helpers/workspace";
let fixture, previous, originalRules;
test.describe.configure({ mode: "serial" });
test.beforeAll(async () => {
  fixture = await (await import("./globalSetup.mjs")).startFixture();
  previous = base;
  setWorkspaceBase(fixture.url);
  const res = await fetch(fixture.url + "/workspace/protection", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ action: "state" }),
  });
  originalRules = (await res.json()).data.rules;
});
test.afterAll(async () => {
  setWorkspaceBase(previous);
  await fixture?.stop();
});
async function policy(request, action, data = {}) {
  const response = await request.post(`${base}/workspace/protection`, {
    data: { action, ...data },
  });
  const b = await response.json();
  expect(b.success, b.error).toBe(true);
  return b.data;
}
for (const layout of ["desktop", "mobile"]) {
  test(`contextual rules, reassessment and recovery copies ${layout}`, async ({
    page,
    request,
  }) => {
    await page.setViewportSize(
      layout === "mobile"
        ? { width: 390, height: 844 }
        : { width: 1440, height: 1000 },
    );
    const original = await policy(request, "state");
    await policy(request, "rules", {
      revision: original.revision,
      rules: originalRules,
    });
    await page.goto(`${base}/workspace/configuration?view=restricted`);
    await expect(
      page.getByLabel("Context window 3", { exact: true }),
    ).toHaveValue("32");
    await page
      .getByLabel("Rule mode 3", { exact: true })
      .selectOption("phrase");
    await expect(page.getByLabel("Phrases 3", { exact: true })).toBeVisible();
    await page
      .getByLabel("Rule mode 3", { exact: true })
      .selectOption("context");
    for (const [label, value] of [
      ["Underage indicators 3", "juniorfixture"],
      ["Sexual-content indicators 3", "intimatefixture"],
      ["Distribution indicators 3", "catalogfixture"],
      ["Context exclusions 3", "prevention\nmedical\neducational\nreport\nnot"],
    ])
      await page.getByLabel(label, { exact: true }).fill(value);
    await page.getByLabel("Context window 3", { exact: true }).fill("24");
    await page.getByRole("button", { name: "Save rules", exact: true }).click();
    await expect
      .poll(async () => (await policy(request, "state")).rules[2].window_tokens)
      .toBe(24);
    await page.reload();
    await expect(
      page.getByLabel("Context window 3", { exact: true }),
    ).toHaveValue("24");
    const enabled = page.getByRole("checkbox", {
      name: `Enabled ${originalRules[2].name}`,
      exact: true,
    });
    await enabled.uncheck();
    await page.getByRole("button", { name: "Save rules", exact: true }).click();
    await expect
      .poll(async () => (await policy(request, "state")).rules[2].enabled)
      .toBe(false);
    await page.reload();
    await expect(
      page.getByRole("checkbox", {
        name: `Enabled ${originalRules[2].name}`,
        exact: true,
      }),
    ).not.toBeChecked();
    await page
      .getByRole("checkbox", {
        name: `Enabled ${originalRules[2].name}`,
        exact: true,
      })
      .check();
    await page.getByRole("button", { name: "Save rules", exact: true }).click();
    await expect
      .poll(async () => (await policy(request, "state")).rules[2].enabled)
      .toBe(true);
    await page.getByText("Recovery copies", { exact: true }).click();
    for (const format of [
      "jsonl",
      "report-sqlite",
      "sqlite-gzip",
      "frontier",
      "tar",
    ])
      await page
        .getByLabel("Copy format", { exact: true })
        .selectOption(format);
    const id = `synthetic-${layout}`;
    for (const [label, value] of [
      ["Copy ID", id],
      ["Copy host", "fixture"],
      ["Copy path", `/synthetic/project/${id}.tar`],
      ["Copy SHA256", "a".repeat(64)],
    ])
      await page.getByLabel(label, { exact: true }).fill(value);
    await page
      .getByRole("button", { name: "Register recovery copy", exact: true })
      .click();
    await expect(
      page.getByRole("cell", { name: id, exact: true }),
    ).toBeVisible();
    const download = await request.get(
      `${base}/workspace/protection/recovery-policy`,
    );
    expect(download.ok()).toBe(true);
    const exported = await download.json();
    await page
      .getByLabel(`Verification proof ${id}`, { exact: true })
      .setInputFiles({
        name: "proof.json",
        mimeType: "application/json",
        buffer: Buffer.from(
          JSON.stringify({
            before: "a".repeat(64),
            after: "b".repeat(64),
            policy: exported.digest,
            matches: 0,
            unknown: 0,
          }),
        ),
      });
    await expect(
      page
        .getByRole("row")
        .filter({ has: page.getByRole("cell", { name: id, exact: true }) }),
    ).toContainText("Verified");
    await page
      .getByText("Stored-content reassessment", { exact: true })
      .click();
    await expect(
      page.getByLabel("Reassessment host", { exact: true }),
    ).toBeVisible();
    await page
      .getByLabel("Reassessment host", { exact: true })
      .fill("fixture.test");
    await page
      .getByLabel("Related-host review depth", { exact: true })
      .fill("3");
    await page
      .getByLabel("Maximum review candidates", { exact: true })
      .fill("20");
  });
  test(`storage settings, conversion, audit and reclamation ${layout}`, async ({
    page,
    request,
  }) => {
    const f = await info(request);
    await page.goto(base);
    await page
      .getByRole("button", { name: "＋ Create crawl", exact: true })
      .click();
    await page
      .getByLabel("Name", { exact: true })
      .fill(`Maintenance ${layout}`);
    await page
      .getByLabel("Seed URLs", { exact: true })
      .fill(f.source + "/site");
    await page
      .getByRole("checkbox", {
        name: "Compress closed history segments",
        exact: true,
      })
      .check();
    await page
      .getByLabel("History segment size (MiB)", { exact: true })
      .fill("1");
    for (const [label, value] of [
      ["Reclamation interval", "45s"],
      ["Reclamation work budget", "500ms"],
      ["Reclamation files per pass", "4"],
    ])
      await page.getByLabel(label, { exact: true }).fill(value);
    await page
      .getByRole("button", { name: "Create and start", exact: true })
      .click();
    let record = await savedRecord(page, request);
    await expect(page.locator(".crawl-state")).toHaveText("running");
    await expect
      .poll(
        async () =>
          (await api(request, "detail", { crawl_id: record.id })).runtime
            ?.runtime?.fetch?.totals?.successes || 0,
      )
      .toBeGreaterThan(0);
    await page.getByRole("button", { name: "Stop", exact: true }).click();
    await expect(page.locator(".crawl-state")).toHaveText("stopped");
    const seeded = await request.post(`${base}/fixture/repeated-history`, {
      data: { crawl_id: record.id, count: 6000 },
    });
    expect(seeded.status()).toBe(204);
    await page.getByRole("button", { name: "Edit", exact: true }).click();
    await expect(
      page.getByLabel("Reclamation interval", { exact: true }),
    ).toHaveValue("45s");
    await expect(
      page.getByLabel("History segment size (MiB)", { exact: true }),
    ).toHaveValue("1");
    await page.getByText("Storage maintenance", { exact: true }).click();
    await expect(
      page.getByLabel("Frontier storage", { exact: true }),
    ).toBeVisible();
    const storage = await api(request, "storage_status", {
      crawl_id: record.id,
    });
    const actions = [["Convert stored history", "history_convert"]];
    if (storage.backend === "origin-first-v1") {
      await expect(page.getByText("Automatic", { exact: true })).toBeVisible();
      if (storage.legacy_storage?.present)
        actions.unshift(["Reclaim legacy storage", "storage_reclaim"]);
      else
        await expect(
          page.getByRole("button", { name: /^Reclaim .* storage$/ }),
        ).toHaveCount(0);
    } else actions.unshift(["Reclaim obsolete storage", "storage_reclaim"]);
    for (const [button, action] of actions) {
      await page.getByRole("button", { name: button, exact: true }).click();
      await expect
        .poll(
          async () =>
            Object.values(
              await api(request, "operations", { crawl_id: record.id }),
            ).find((o) => o.action === action)?.state,
        )
        .toBe("completed");
    }
    const href = await page
      .getByRole("link", { name: "Download frontier audit", exact: true })
      .getAttribute("href");
    const audit = await request.get(base + href);
    expect(audit.ok()).toBe(true);
    expect((await audit.body()).length).toBeGreaterThan(50);
    await page.getByText("Worker pipeline", { exact: true }).click();
    await page
      .getByRole("button", { name: "Edit pipeline JSON", exact: true })
      .click();
    const pipeline = page.getByLabel("Worker pipeline JSON", { exact: true });
    const parsed = JSON.parse(await pipeline.inputValue());
    parsed.resources.push({
      name: "storage-custom",
      type: "fixture_pressure",
      parameters: { token: "storage-custom", opaque: "LARGE_INTEGER" },
    });
    await pipeline.fill(
      JSON.stringify(parsed).replace('"LARGE_INTEGER"', "18446744073709551615"),
    );
    const store = parsed.resources.find(
        (r) => r.type === "frontier_store" || r.type === "origin_backlog",
      ).name,
      sink = (
        parsed.workers.find((w) => w.type === "frontier_next_processor") ||
        parsed.workers.find((w) => w.type === "jsonl_sink")
      ).name;
    await page
      .getByLabel(`Reclamation interval: ${store}`, { exact: true })
      .fill("50s");
    await page
      .getByLabel(`History segment size (MiB): ${sink}`, { exact: true })
      .fill("2");
    await page
      .getByRole("button", { name: "Apply storage settings", exact: true })
      .click();
    await expect(pipeline).toHaveValue(/18446744073709551615/);
    await expect
      .poll(
        async () =>
          JSON.parse(await pipeline.inputValue()).resources.find(
            (r) => r.name === store,
          ).parameters.reclamation.interval,
      )
      .toBe("50s");
    expect(
      JSON.parse(await pipeline.inputValue()).workers.find(
        (w) => w.name === sink,
      ).parameters.history.segment_bytes,
    ).toBe(2097152);
    await page.getByRole("button", { name: "Save draft", exact: true }).click();
    await page.goto(`${base}/workspace/configuration?view=restricted`);
    await page
      .getByText("Stored-content reassessment", { exact: true })
      .click();
    await page
      .getByLabel("Reassessment crawl", { exact: true })
      .selectOption(record.id);
    await expect(
      page.getByRole("button", {
        name: "Reassess stored history",
        exact: true,
      }),
    ).toBeEnabled();
    await page
      .getByRole("button", { name: "Reassess stored history", exact: true })
      .click();
    await page
      .getByRole("button", { name: "Cancel protection_reassess", exact: true })
      .click();
    await expect(
      page.getByRole("button", { name: "Resume reassessment", exact: true }),
    ).toBeVisible();
    await page
      .getByRole("button", { name: "Resume reassessment", exact: true })
      .click();
    await expect
      .poll(async () =>
        Object.values(await api(request, "operations", { crawl_id: record.id }))
          .filter((o) => o.action === "protection_reassess")
          .some((o) => o.state === "completed"),
      )
      .toBe(true);
  });
}
