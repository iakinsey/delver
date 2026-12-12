import React from "react";
import { afterEach, expect, it, vi } from "vitest";
import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/react";
import { ExpertRepeatedSettings, repeatedDefaults } from "./repeatedSettings";
import { ExpertQueueCacheSettings } from "./fetchSettings";
import { ExpertStorage } from "./expertStorage";
import { crawlAPI } from "./crawlApi";
vi.mock("./crawlApi", () => ({ crawlAPI: vi.fn() }));
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});
const pipeline =
  '{"config":{"retain_text_content":false,"repeated_pages":{"mode":"observe"}},"resources":[{"name":"requests","type":"origin_frontier","parameters":{"cache_budget_mb":64,"opaque":9007199254740993123}},{"name":"legacy_frontier","type":"origin_backlog","parameters":{"reclamation":{"interval":"30s","budget":"2s","max_files":32}}}],"workers":[{"name":"extract","type":"frontier_next_processor","parameters":{"path":"/owned/results.jsonl","history":{"enabled":false,"segment_bytes":8388608}}},{"name":"save","type":"jsonl_sink","parameters":{"path":"/owned/results.jsonl","history":{"enabled":false,"segment_bytes":8388608}}}]}';
function props() {
  crawlAPI.mockResolvedValue({ configuration_json: "patched exact JSON" });
  return { pipeline, onApply: vi.fn(), onError: vi.fn() };
}
it("edits native repeated settings from the runtime configuration without rounding JSON", async () => {
  const p = props();
  render(<ExpertRepeatedSettings {...p} />);
  const mode = screen.getByLabelText("Repeated-page mode");
  expect(mode).toHaveValue("observe");
  fireEvent.change(mode, { target: { value: "off" } });
  fireEvent.click(
    screen.getByRole("button", { name: "Apply repeated-page settings" }),
  );
  await waitFor(() =>
    expect(p.onApply).toHaveBeenCalledWith("patched exact JSON"),
  );
  expect(crawlAPI).toHaveBeenCalledWith("patch_repeated_pages", {
    configuration_json: pipeline,
    settings: { requests: { ...repeatedDefaults, mode: "off" } },
  });
});
it("edits the native request cache through the existing patch mechanism", async () => {
  const p = props();
  render(<ExpertQueueCacheSettings {...p} />);
  const field = screen.getByLabelText("Request queue cache (MiB): requests");
  expect(field).toHaveValue(64);
  expect(field.min).toBe("16");
  expect(field.max).toBe("1024");
  fireEvent.change(field, { target: { value: "16" } });
  fireEvent.click(screen.getByRole("button", { name: "Apply queue cache" }));
  await waitFor(() => expect(p.onApply).toHaveBeenCalled());
  expect(crawlAPI).toHaveBeenCalledWith("patch_queue_cache", {
    configuration_json: pipeline,
    budgets: { requests: 16 },
  });
});
it("exposes backlog reclamation and one compression control for the shared history file", async () => {
  const p = props();
  render(<ExpertStorage {...p} />);
  fireEvent.change(
    screen.getByLabelText("Reclamation interval: legacy_frontier"),
    { target: { value: "50s" } },
  );
  expect(
    screen.queryByLabelText("Compress closed history segments: save"),
  ).toBeNull();
  fireEvent.click(
    screen.getByLabelText("Compress closed history segments: extract"),
  );
  fireEvent.change(
    screen.getByLabelText("History segment size (MiB): extract"),
    { target: { value: "2" } },
  );
  fireEvent.click(screen.getByLabelText("Retain text content and n-grams"));
  fireEvent.click(
    screen.getByRole("button", { name: "Apply storage settings" }),
  );
  await waitFor(() => expect(p.onApply).toHaveBeenCalled());
  expect(crawlAPI).toHaveBeenCalledWith("patch_storage", {
    configuration_json: pipeline,
    retain_text_content: true,
    reclamation: {
      legacy_frontier: { interval: "50s", budget: "2s", max_files: 32 },
    },
    history: { extract: { enabled: true, segment_bytes: 2097152 } },
  });
});
