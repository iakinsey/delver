import React from "react";
import { render, screen, waitFor, cleanup } from "@testing-library/react";
import { afterEach, it, expect, vi } from "vitest";
import HostReport from "./hostReport";
import { RecordDetails } from "./savedRecords";
import { crawlAPI } from "./crawlApi";
vi.mock("./crawlApi", () => ({ crawlAPI: vi.fn() }));
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});
const data = (host, title) => ({
  host,
  found: true,
  known: 1,
  visited: 1,
  not_visited: 0,
  attempts: 1,
  successes: 1,
  failures: 0,
  revision: 2,
  titles: [{ value: title, count: 1 }],
  records: [],
});
it("aborts and rejects stale host metadata after a new selection", async () => {
  let oldResolve;
  const old = new Promise((resolve) => {
    oldResolve = resolve;
  });
  crawlAPI.mockImplementation((action, request) =>
    request.host === "old.test"
      ? old
      : Promise.resolve(data("new.test", "New title")),
  );
  const view = render(
    <HostReport crawlId="crawl" runId="run" host="old.test" />,
  );
  const signal = crawlAPI.mock.calls[0][2].signal;
  view.rerender(<HostReport crawlId="crawl" runId="run" host="new.test" />);
  await screen.findByText("New title");
  expect(signal.aborted).toBe(true);
  oldResolve(data("old.test", "Stale title"));
  await waitFor(() =>
    expect(screen.queryByText("Stale title")).not.toBeInTheDocument(),
  );
  expect(screen.getByRole("heading", { name: "new.test" })).toBeVisible();
});
it("omits unavailable optional metadata and does not manufacture response facts on errors", async () => {
  crawlAPI.mockRejectedValue(Error("Storage unavailable"));
  render(<HostReport crawlId="crawl" host="missing.test" />);
  await screen.findByRole("alert");
  expect(screen.queryByText("URLs visited")).not.toBeInTheDocument();
  expect(screen.queryByText("Content types")).not.toBeInTheDocument();
  expect(screen.queryByText("First recorded fetch")).not.toBeInTheDocument();
});

it("does not offer an empty historical record expander", () => {
  render(
    <RecordDetails record={{ uri: "http://old.test/", http_status: 200 }} />,
  );
  expect(screen.queryByText("Details")).not.toBeInTheDocument();
});
