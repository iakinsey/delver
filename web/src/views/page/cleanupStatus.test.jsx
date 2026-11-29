import React from "react";
import { render, screen } from "@testing-library/react";
import { describe, it, expect } from "vitest";
import CleanupStatus from "./cleanupStatus";

describe("cleanup status", () => {
  it("does not change the lifecycle label and shows phase progress", () => {
    render(
      <>
        <span>Running</span>
        <CleanupStatus
          rows={[
            {
              id: "job",
              state: "running",
              progress: {
                phase: "verifying",
                destination: "crawl/run/resource/frontier",
                processed: 1234,
                started: new Date().toISOString(),
                updated: new Date().toISOString(),
              },
            },
          ]}
        />
      </>,
    );
    expect(screen.getByText("Running")).toBeTruthy();
    expect(screen.getByText("Cleanup active")).toBeTruthy();
    expect(screen.getByText("verifying")).toBeTruthy();
    expect(screen.getByText("1,234")).toBeTruthy();
  });
  it.each([
    ["pending", "Cleanup pending"],
    ["failed", "Cleanup failed"],
    [
      "waiting_for_recovery",
      "Local cleanup complete · Waiting for recovery copies",
    ],
  ])("shows %s", (state, label) => {
    render(
      <CleanupStatus
        rows={[
          {
            id: "job",
            state,
            error: state === "failed" ? "synthetic storage fault" : "",
          },
        ]}
      />,
    );
    expect(screen.getByText(label)).toBeTruthy();
    if (state === "failed")
      expect(screen.getByRole("alert").textContent).toBe(
        "synthetic storage fault",
      );
  });
});
