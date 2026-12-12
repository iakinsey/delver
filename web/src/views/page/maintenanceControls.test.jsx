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
it.each([false, true])(
  "shows automatic native compaction and scopes manual reclamation to legacy storage (%s)",
  async (present) => {
    crawlAPI.mockImplementation((action) =>
      Promise.resolve(
        action === "operations"
          ? []
          : action === "storage_status"
            ? {
                backend: "origin-first-v1",
                disk: { allocated_bytes: 1234 },
                legacy_storage: {
                  present,
                  ...(present ? { disk: { allocated_bytes: 5678 } } : {}),
                },
              }
            : action === "detail"
              ? { ...record, revision: 11 }
              : { id: "reclaim", state: "completed", action },
      ),
    );
    render(<MaintenanceControls record={record} onError={vi.fn()} />);
    openDetails();
    expect(await screen.findByText("Automatic")).toBeTruthy();
    expect(screen.queryByText("Reclaim obsolete storage")).toBeNull();
    if (present) {
      expect(screen.getByText("5678")).toBeTruthy();
      fireEvent.click(screen.getByText("Reclaim legacy storage"));
      await waitFor(() =>
        expect(crawlAPI).toHaveBeenCalledWith(
          "storage_reclaim",
          expect.objectContaining({ run_id: "run", revision: 11 }),
        ),
      );
    } else {
      expect(screen.queryByText("Reclaim legacy storage")).toBeNull();
      expect(screen.queryByText("Legacy allocated bytes")).toBeNull();
    }
    expect(screen.getByText("Download frontier audit")).toBeTruthy();
  },
);
it("shows shard and receipt progress during frontier cache preparation", async () => {
  crawlAPI.mockImplementation((action) =>
    Promise.resolve(
      action === "operations"
        ? [
            {
              id: "migration",
              action: "frontier_migrate",
              state: "running",
              run_id: "run",
              maintenance: {
                phase: "preparing receipt cache",
                records: 257,
                source_index: 2,
                offset: 123456,
              },
            },
          ]
        : {},
    ),
  );
  render(<MaintenanceControls record={record} onError={vi.fn()} />);
  openDetails();
  expect(await screen.findByText(/Shard 3 · Receipts 123456/)).toBeTruthy();
});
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

it.each(["frontier_migrate", "origin_migrate", "origin_restore"])(
  "shows bounded progress and cancels %s",
  async (action) => {
    const job = {
      id: "format-job",
      action,
      state: "running",
      run_id: "run",
      maintenance: { job_id: "format-job", phase: "projecting", records: 128 },
    };
    crawlAPI.mockImplementation((name) =>
      Promise.resolve(
        name === "operations"
          ? [job]
          : name === "detail"
            ? { ...record, revision: 17 }
            : {},
      ),
    );
    render(<MaintenanceControls record={record} onError={vi.fn()} />);
    openDetails();
    expect(
      await screen.findByText(/projecting · Records 128/),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: `Cancel ${action}` }));
    await waitFor(() =>
      expect(crawlAPI).toHaveBeenCalledWith(
        "maintenance_cancel",
        expect.objectContaining({
          revision: 17,
          operation_id: "format-job",
          run_id: "run",
        }),
      ),
    );
  },
);

it.each(
  ["frontier_migrate", "origin_migrate", "origin_restore"].flatMap((action) =>
    ["failed", "cancelled", "interrupted"].map((state) => [action, state]),
  ),
)(
  "resumes %s after %s with its run and fresh revision",
  async (action, state) => {
    const job = {
      id: "old-format-job",
      action,
      state,
      run_id: "historical-run",
      input: { run_id: "historical-run" },
      maintenance: {
        job_id: "original-format-job",
        phase: "projecting",
        records: 128,
      },
    };
    crawlAPI.mockImplementation((name) =>
      Promise.resolve(
        name === "operations"
          ? [job]
          : name === "detail"
            ? { ...record, revision: 19 }
            : {},
      ),
    );
    render(<MaintenanceControls record={record} onError={vi.fn()} />);
    openDetails();
    fireEvent.click(await screen.findByRole("button", { name: "Resume" }));
    await waitFor(() =>
      expect(crawlAPI).toHaveBeenCalledWith(
        "command",
        expect.objectContaining({
          action,
          revision: 19,
          run_id: "historical-run",
          resume: "original-format-job",
        }),
      ),
    );
  },
);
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

it("keeps native migration controls available when storage inspection fails", async () => {
  const onError = vi.fn();
  crawlAPI.mockImplementation((action) => {
    if (action === "storage_status")
      return Promise.reject(new Error("inspection failed"));
    return Promise.resolve(
      action === "operations"
        ? [
            {
              id: "native-migration",
              action: "frontier_migrate",
              state: "running",
              run_id: "run",
              maintenance: { phase: "importing", records: 128 },
            },
          ]
        : {},
    );
  });
  render(<MaintenanceControls record={record} onError={onError} />);
  openDetails();
  expect(
    await screen.findByText(/importing · Records 128/),
  ).toBeInTheDocument();
  expect(
    screen.getByRole("button", { name: "Cancel frontier_migrate" }),
  ).toBeEnabled();
  expect(onError).toHaveBeenCalledWith("inspection failed");
});
