import React from "react";
import { render, screen } from "@testing-library/react";
import { describe, it, expect } from "vitest";
import { FetchMetrics } from "./fetchMetrics";

describe("fetch admission diagnostics", () => {
  it("shows host deferrals and independently named resource measurements", () => {
    render(
      <FetchMetrics
        data={{
          dispatch: {
            inspected: 1000,
            cooling: 10,
            host_deferred: 7,
            eligible: 3,
            published: 2,
          },
          pressure: {
            resource_metrics: {
              requests: {
                cache_capacity_bytes: 1073741824,
                committed_transactions: 128,
                admission_ready: 3,
                origin_outstanding: 6,
              },
            },
          },
        }}
      />,
    );
    expect(screen.getByText(/^Selection:/)).toHaveTextContent(
      "Host deferred: 7",
    );
    expect(screen.getByText(/^Selection:/)).toHaveTextContent("Eligible: 3");
    const resource = screen.getByText(/^requests:/);
    expect(resource).toHaveTextContent("cache capacity bytes: 1,073,741,824");
    expect(resource).toHaveTextContent("committed transactions: 128");
    expect(resource).toHaveTextContent("admission ready: 3");
    expect(resource).toHaveTextContent("origin outstanding: 6");
  });
  it("shows publisher phase p99 and threshold counts", () => {
    render(
      <FetchMetrics
        data={{
          latencies: {
            publisher_maintenance_discovery: { count: 20, p99_ms: 87 },
          },
          counters: { timing_publisher_selection_over_100ms: 2 },
        }}
      />,
    );
    expect(
      screen.getByRole("columnheader", { name: "p99 ms" }),
    ).toBeInTheDocument();
    expect(
      screen.getByText("publisher maintenance discovery").closest("tr"),
    ).toHaveTextContent("87");
    expect(
      screen.getByText("timing_publisher_selection_over_100ms: 2"),
    ).toBeInTheDocument();
  });
  it("accepts historical snapshots without host admission fields", () => {
    render(
      <FetchMetrics
        data={{
          dispatch: { eligible: 0 },
          mode: "fixed",
          latencies: { attempt: { count: 1, p95_ms: 100 } },
        }}
      />,
    );
    expect(screen.getByText(/^Selection:/)).toHaveTextContent(
      "Host deferred: 0",
    );
    expect(screen.queryByText(/undefined|NaN/)).toBeNull();
    expect(screen.getByText("—")).toBeInTheDocument();
  });
});

it("labels bounded distinct-content estimates", () => {
  render(
    <FetchMetrics
      data={{ rates: { unique_html: 2 } }}
      frontier={{ unique_html_estimated: 1 }}
    />,
  );
  expect(screen.getByText("Unique HTML/s (est.)")).toBeTruthy();
  expect(screen.queryByText("Unique HTML/s")).toBeNull();
});
