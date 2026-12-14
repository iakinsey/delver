import React from "react";
import {
  render,
  screen,
  fireEvent,
  waitFor,
  cleanup,
  within,
} from "@testing-library/react";
import { MemoryRouter, Route } from "react-router-dom";
import { afterEach, it, expect, vi } from "vitest";
import CrawlTraps from "./crawlTraps";
import { crawlAPI } from "./crawlApi";
vi.mock("./crawlApi", () => ({
  crawlAPI: vi.fn(),
  words: (v) => (v || "").replaceAll("_", " "),
}));
vi.mock("./hostGraph", () => ({
  HostGraph: () => <div>Recorded neighborhood canvas</div>,
}));
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});
const finding = (host, id) => ({
  id,
  origin: `https://${host}`,
  site: host,
  pattern: "/page/{number}",
  version: 1,
  status: "suspected",
  reason: "insufficient_windows",
  samples: 5,
  coverage: "available",
  signals: [
    {
      mechanism: "expanding_url_patterns",
      group: "url_generation",
      value: 1,
      threshold: 0.9,
      samples: 5,
      windows: 1,
      enforceable: true,
    },
  ],
});
function mount() {
  return render(
    <MemoryRouter initialEntries={["/crawls/crawl/traps?run_id=history"]}>
      <Route path="/crawls/:crawlId/traps">
        <CrawlTraps />
      </Route>
    </MemoryRouter>,
  );
}
it("binds selected evidence and observed graph to the historical run", async () => {
  const f = finding("example.test", "finding");
  crawlAPI.mockImplementation(async (action) =>
    action === "traps"
      ? { rows: [f], counts: { suspected: 1 } }
      : action === "trap"
        ? f
        : { nodes: [], edges: [] },
  );
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "example.test" }));
  await screen.findByText("Recorded neighborhood canvas");
  expect(screen.getByRole("heading", { name: "example.test" })).toBeVisible();
  expect(screen.getByText("Eligible")).toBeVisible();
  expect(screen.getByRole("link", { name: "Logs" })).toHaveAttribute(
    "href",
    "/crawls/crawl/logs?run_id=history&host=example.test",
  );
  expect(crawlAPI).toHaveBeenCalledWith(
    "host_graph",
    expect.objectContaining({
      run_id: "history",
      host: "example.test",
      hide_traps: false,
    }),
    expect.anything(),
  );
  fireEvent.change(screen.getByLabelText("Family"), {
    target: { value: "family-id" },
  });
  fireEvent.click(
    within(screen.getByLabelText("Family").closest("form")).getByRole(
      "button",
      { name: "Search", exact: true },
    ),
  );
  await waitFor(() =>
    expect(crawlAPI).toHaveBeenCalledWith(
      "traps",
      expect.objectContaining({ family: "family-id", run_id: "history" }),
      expect.anything(),
    ),
  );
});
it("does not let a stale finding replace a newer selection", async () => {
  const old = finding("old.test", "old"),
    fresh = finding("new.test", "new");
  let resolve;
  const pending = new Promise((r) => {
    resolve = r;
  });
  crawlAPI.mockImplementation((action, q) => {
    if (action === "traps")
      return Promise.resolve({ rows: [old, fresh], counts: {} });
    if (action === "trap")
      return q.finding_id === "old" ? pending : Promise.resolve(fresh);
    return Promise.resolve({ nodes: [], edges: [] });
  });
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "old.test" }));
  const signal = crawlAPI.mock.calls.find(
    ([action, q]) => action === "trap" && q.finding_id === "old",
  )[2].signal;
  fireEvent.click(screen.getByRole("button", { name: "new.test" }));
  await screen.findByRole("heading", { name: "new.test" });
  expect(signal.aborted).toBe(true);
  resolve(old);
  await waitFor(() =>
    expect(screen.queryByRole("heading", { name: "old.test" })).toBeNull(),
  );
});
