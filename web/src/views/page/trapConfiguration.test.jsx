import React from "react";
import {
  render,
  screen,
  fireEvent,
  waitFor,
  cleanup,
} from "@testing-library/react";
import { afterEach, it, expect, vi } from "vitest";
import { TrapConfiguration } from "./trapConfiguration";
import { crawlAPI } from "./crawlApi";

vi.mock("./crawlApi", () => ({ crawlAPI: vi.fn(), words: (v) => v || "" }));
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});
function open() {
  const { container } = render(<TrapConfiguration record={{ id: "crawl" }} />);
  const details = container.querySelector("details");
  details.open = true;
  fireEvent(details, new Event("toggle"));
}
it("retains pending analysis, cancels by operation identity, and resumes its checkpoint", async () => {
  let operation = null;
  let hiddenReads = 0;
  crawlAPI.mockImplementation(async (action, input) => {
    if (action === "traps") return { rows: [] };
    if (action === "detail") return { revision: 7 };
    if (action === "operations") {
      // The accepted command may precede the next operation-list snapshot.
      if (operation && hiddenReads++ === 0) return {};
      return operation ? { [operation.id]: operation } : {};
    }
    if (action === "trap_analyze") {
      operation = {
        id: input.resume ? "second" : "first",
        action: "trap_analyze",
        state: "running",
        updated: 10,
        analysis: { records: 15, offset: 2048 },
      };
      return operation;
    }
    if (action === "trap_cancel") {
      operation = { ...operation, state: "cancelled", updated: 11 };
      return operation;
    }
    throw Error(action);
  });
  open();
  fireEvent.click(
    await screen.findByRole("button", { name: "Analyze stored results" }),
  );
  await waitFor(() =>
    expect(
      screen.getByRole("button", { name: "Analyze stored results" }),
    ).toBeDisabled(),
  );
  fireEvent.click(
    await screen.findByRole("button", { name: "Cancel analysis" }),
  );
  await waitFor(() =>
    expect(crawlAPI).toHaveBeenCalledWith("trap_cancel", {
      crawl_id: "crawl",
      revision: 7,
      operation_id: "first",
    }),
  );
  const resume = await screen.findByRole(
    "button",
    { name: "Resume analysis" },
    { timeout: 3500 },
  );
  await waitFor(() => expect(resume).toBeEnabled());
  fireEvent.click(resume);
  await waitFor(() =>
    expect(crawlAPI).toHaveBeenCalledWith(
      "trap_analyze",
      expect.objectContaining({
        crawl_id: "crawl",
        revision: 7,
        resume: "first",
      }),
    ),
  );
}, 10000);

it("shows revision rejection without discarding the selected override or host filter", async () => {
  crawlAPI.mockImplementation(async (action) => {
    if (action === "traps")
      return {
        rows: [
          {
            id: "finding",
            site: "example.test",
            pattern: "/page/{number}",
            status: "suppressed",
            exempt: false,
          },
        ],
      };
    if (action === "operations") return {};
    if (action === "detail") return { revision: 8 };
    if (action === "trap_override") throw Error("revision conflict");
    throw Error(action);
  });
  open();
  const host = screen.getByLabelText("Trap override host");
  fireEvent.change(host, { target: { value: "example.test" } });
  fireEvent.click(await screen.findByRole("button", { name: "Exempt" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "revision conflict",
  );
  expect(host).toHaveValue("example.test");
  expect(screen.getByRole("button", { name: "Exempt" })).toBeEnabled();
});
