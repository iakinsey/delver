import React from "react";
import {
  render,
  screen,
  fireEvent,
  waitFor,
  cleanup,
} from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { RepeatedFamilies } from "./repeatedFamilies";
import { crawlAPI } from "./crawlApi";
vi.mock("./crawlApi", () => ({ crawlAPI: vi.fn() }));
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});
it("keeps overrides disabled until the accepted operation completes, including stale polls", async () => {
  let exempt = false;
  let operations = {};
  crawlAPI.mockImplementation(async (action) => {
    if (action === "operations") return { ...operations };
    if (action === "repeated_override") {
      exempt = true;
      operations = {
        "workspace:run:job": { id: "job", state: "running", action },
      };
      return { id: "job", state: "accepted", action };
    }
    return {
      mode: "deprioritize",
      routing: { phase: "", completed: 1, target: 1 },
      coverage: {},
      families: [
        {
          id: "family",
          confirmed: true,
          exempt,
          sites: 3,
          observations: 3,
          measurements: {
            structure_similarity: 1,
            text_similarity: 1,
            destination_similarity: 1,
          },
        },
      ],
    };
  });
  render(<RepeatedFamilies crawlId="crawl" configuration revision={1} />);
  const details = screen.getByText("Repeated-page families").closest("details");
  details.open = true;
  fireEvent(details, new Event("toggle"));
  fireEvent.click(
    await screen.findByRole("button", { name: "Exempt", exact: true }),
  );
  await waitFor(() =>
    expect(
      screen.getByRole("button", { name: "Re-enable", exact: true }),
    ).toBeDisabled(),
  );
  expect(
    screen.getByRole("button", { name: "Analyze stored results", exact: true }),
  ).toBeDisabled();
  // An older poll may omit the newly accepted operation. Its absence must not
  // release the local pending fence while reclassification still runs.
  operations = {};
  fireEvent.change(screen.getByLabelText("Find family or site"), {
    target: { value: "stale" },
  });
  await waitFor(() =>
    expect(crawlAPI).toHaveBeenCalledWith(
      "repeated_families",
      expect.objectContaining({ query: "stale" }),
    ),
  );
  expect(
    screen.getByRole("button", { name: "Re-enable", exact: true }),
  ).toBeDisabled();
  operations = {
    "workspace:run:job": {
      id: "job",
      state: "completed",
      action: "repeated_override",
    },
  };
  fireEvent.change(screen.getByLabelText("Find family or site"), {
    target: { value: "done" },
  });
  await waitFor(() =>
    expect(
      screen.getByRole("button", { name: "Re-enable", exact: true }),
    ).toBeEnabled(),
  );
});
