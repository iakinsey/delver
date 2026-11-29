import React from "react";
import {
  render,
  screen,
  fireEvent,
  waitFor,
  cleanup,
} from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { MaintenanceControls } from "./maintenanceControls";
import { RecoveryCopies } from "./recoveryCopies";
import { crawlAPI } from "./crawlApi";
vi.mock("./crawlApi", () => ({ crawlAPI: vi.fn() }));
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
  vi.unstubAllGlobals();
});
const record = {
  id: "crawl",
  revision: 2,
  definition: { name: "Fixture" },
  runs: [{ id: "run", state: "stopped" }],
};
function openDetails() {
  const d = screen.getByText("Storage maintenance").closest("details");
  d.open = true;
  fireEvent(d, new Event("toggle"));
}
it("loads storage only when expanded and submits fresh revisions", async () => {
  const getRandomValues = globalThis.crypto.getRandomValues.bind(
    globalThis.crypto,
  );
  vi.stubGlobal("crypto", { getRandomValues });
  crawlAPI.mockImplementation((a) =>
    Promise.resolve(
      a === "operations"
        ? []
        : a === "storage_status"
          ? { disk: { allocated_bytes: 1024, estimated_obsolete_bytes: 512 } }
          : a === "detail"
            ? { ...record, revision: 9 }
            : { id: "job", state: "completed", action: a },
    ),
  );
  render(<MaintenanceControls record={record} onError={vi.fn()} />);
  expect(crawlAPI).not.toHaveBeenCalled();
  openDetails();
  await screen.findByText("1024");
  fireEvent.click(screen.getByText("Reclaim obsolete storage"));
  await waitFor(() =>
    expect(crawlAPI).toHaveBeenCalledWith(
      "storage_reclaim",
      expect.objectContaining({
        revision: 9,
        run_id: "run",
        id: expect.stringMatching(
          /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
        ),
      }),
    ),
  );
  expect(
    screen.getByText("Download frontier audit").getAttribute("href"),
  ).toContain("storage_audit/export?");
});
it("resuming cannot reuse a stale crawl revision and cancellation adds no fake job", async () => {
  const job = {
    id: "old",
    run_id: "run",
    action: "protection_reassess",
    state: "failed",
    input: { revision: 1 },
    maintenance: { phase: "interrupted" },
  };
  crawlAPI.mockImplementation((a) =>
    Promise.resolve(
      a === "list"
        ? [record]
        : a === "operations"
          ? [job]
          : a === "detail"
            ? { ...record, revision: 12 }
            : { id: "new", state: "running", action: a },
    ),
  );
  render(<MaintenanceControls protection onError={vi.fn()} />);
  const d = screen.getByText("Stored-content reassessment").closest("details");
  d.open = true;
  fireEvent(d, new Event("toggle"));
  fireEvent.click(await screen.findByText("Resume reassessment"));
  await waitFor(() =>
    expect(crawlAPI).toHaveBeenCalledWith(
      "protection_reassess",
      expect.objectContaining({ revision: 12, resume: "old" }),
    ),
  );
});
it.each(["failed", "cancelled", "interrupted"])(
  "resumes %s preparation with the original comparison job identity",
  async (state) => {
    const job = {
      id: "second-operation",
      run_id: "run",
      action: "text_prepare",
      state,
      input: { revision: 1, resume: "first-job" },
      maintenance: { job_id: "first-job", phase: "preparing_queues" },
    };
    crawlAPI.mockImplementation((action) =>
      Promise.resolve(
        action === "operations"
          ? [job]
          : action === "storage_status"
            ? {}
            : action === "detail"
              ? { ...record, revision: 13 }
              : { id: "third-operation", state: "running", action },
      ),
    );
    render(<MaintenanceControls record={record} onError={vi.fn()} />);
    openDetails();
    fireEvent.click(await screen.findByText("Resume preparation"));
    await waitFor(() =>
      expect(crawlAPI).toHaveBeenCalledWith(
        "text_prepare",
        expect.objectContaining({
          revision: 13,
          resume: "first-job",
          run_id: "run",
        }),
      ),
    );
  },
);
it("recovery copy registration is revision checked and policy download streams", async () => {
  const call = vi.fn().mockResolvedValue({ revision: 4, recovery_copies: [] }),
    onState = vi.fn();
  render(
    <RecoveryCopies
      state={{ revision: 3, recovery_copies: [] }}
      call={call}
      onState={onState}
      onError={vi.fn()}
    />,
  );
  for (const [name, value] of [
    ["Copy ID", "copy"],
    ["Copy host", "hermes"],
    ["Copy path", "/synthetic/project/backup.tar"],
    ["Copy SHA256", "a".repeat(64)],
  ])
    fireEvent.change(screen.getByLabelText(name), { target: { value } });
  fireEvent.submit(screen.getByText("Register recovery copy").closest("form"));
  await waitFor(() =>
    expect(call).toHaveBeenCalledWith(
      "recovery_register",
      expect.objectContaining({
        revision: 3,
        copy: expect.objectContaining({ host: "hermes" }),
      }),
    ),
  );
  expect(screen.getByText("Download recovery policy")).toHaveAttribute(
    "href",
    "/workspace/protection/recovery-policy",
  );
});
it("prepares text removal without submitting a removal command", async () => {
  crawlAPI.mockImplementation((a) =>
    Promise.resolve(
      a === "operations"
        ? []
        : a === "storage_status"
          ? {}
          : a === "detail"
            ? { ...record, revision: 7 }
            : { id: "prepare", state: "running", action: a },
    ),
  );
  render(<MaintenanceControls record={record} onError={vi.fn()} />);
  openDetails();
  fireEvent.click(await screen.findByText("Prepare text removal"));
  await waitFor(() =>
    expect(crawlAPI).toHaveBeenCalledWith(
      "text_prepare",
      expect.objectContaining({ revision: 7, run_id: "run" }),
    ),
  );
  expect(crawlAPI.mock.calls.some(([a]) => a === "text_remove")).toBe(false);
});
it.each(["record", "legacy"])(
  "requires explicit removal confirmation for %s parity",
  async (mode) => {
    const job = {
      id: "prepare",
      state: "completed",
      action: "text_prepare",
      run_id: "run",
      maintenance: {
        job_id: "prepare",
        record_parity_complete: mode === "record",
        shadow_complete: mode === "legacy",
        phase: "local_sources_verified",
      },
    };
    crawlAPI.mockImplementation((action) =>
      Promise.resolve(
        action === "operations"
          ? [job]
          : action === "storage_status"
            ? {}
            : action === "detail"
              ? { ...record, revision: 11 }
              : { id: "removal", action, state: "running" },
      ),
    );
    render(<MaintenanceControls record={record} onError={vi.fn()} />);
    openDetails();
    fireEvent.click(await screen.findByText("Remove text and n-grams"));
    expect(
      screen.getByRole("button", { name: "Confirm removal" }).disabled,
    ).toBe(true);
    fireEvent.click(screen.getByLabelText("All known project copies verified"));
    fireEvent.click(screen.getByRole("button", { name: "Confirm removal" }));
    await waitFor(() =>
      expect(crawlAPI).toHaveBeenCalledWith(
        "text_remove",
        expect.objectContaining({
          preparation: "prepare",
          revision: 11,
          confirm: true,
          inventory_complete: true,
          copies: [],
        }),
      ),
    );
  },
);
