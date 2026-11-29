import React from "react";
import {
  render,
  screen,
  fireEvent,
  cleanup,
  waitFor,
} from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { ExpertStorage } from "./expertStorage";
import { crawlAPI } from "./crawlApi";
vi.mock("./crawlApi", () => ({ crawlAPI: vi.fn() }));
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});
it("shows retention for pipelines without JSONL and defaults off", async () => {
  const apply = vi.fn();
  crawlAPI.mockResolvedValue({
    configuration_json: '{"config":{"retain_text_content":true}}',
  });
  render(
    <ExpertStorage
      pipeline='{"config":{},"resources":[],"workers":[]}'
      onApply={apply}
      onError={vi.fn()}
    />,
  );
  const input = screen.getByLabelText("Retain text content and n-grams");
  expect(input.checked).toBe(false);
  fireEvent.click(input);
  fireEvent.click(
    screen.getByRole("button", { name: "Apply storage settings" }),
  );
  await waitFor(() =>
    expect(crawlAPI).toHaveBeenCalledWith(
      "patch_storage",
      expect.objectContaining({ retain_text_content: true }),
    ),
  );
  expect(apply).toHaveBeenCalled();
});
