import React from "react";
import { describe, it, expect } from "vitest";
import { render, screen, fireEvent, cleanup } from "@testing-library/react";
import { Router } from "react-router-dom";
import { createMemoryHistory } from "history";
import CrawlNavigation from "./crawlNavigation";

describe("Crawl navigation", () => {
  for (const active of ["Crawl", "Search", "Network", "Traps", "Logs"])
    it(`shares navigation from ${active} and preserves historical reports`, () => {
      cleanup();
      const history = createMemoryHistory({
        initialEntries: ["/crawls/crawl-id/network?run_id=run-id"],
      });
      render(
        <Router history={history}>
          <CrawlNavigation crawlId="crawl-id" active={active} />
        </Router>,
      );
      expect(screen.getAllByRole("button").map((b) => b.textContent)).toEqual([
        "Crawl",
        "Search",
        "Network",
        "Traps",
        "Logs",
      ]);
      expect(
        screen
          .getByRole("button", { name: active })
          .getAttribute("aria-current"),
      ).toBe("page");
      fireEvent.click(screen.getByRole("button", { name: "Search" }));
      expect(history.location.pathname + history.location.search).toBe(
        "/crawls/crawl-id/search?run_id=run-id",
      );
      fireEvent.click(screen.getByRole("button", { name: "Network" }));
      expect(history.location.pathname + history.location.search).toBe(
        "/crawls/crawl-id/network?run_id=run-id",
      );
      fireEvent.click(screen.getByRole("button", { name: "Traps" }));
      expect(history.location.pathname + history.location.search).toBe(
        "/crawls/crawl-id/traps?run_id=run-id",
      );
      fireEvent.click(screen.getByRole("button", { name: "Logs" }));
      expect(history.location.pathname + history.location.search).toBe(
        "/crawls/crawl-id/logs?run_id=run-id",
      );
      fireEvent.click(screen.getByRole("button", { name: "Crawl" }));
      expect(history.location.pathname + history.location.search).toBe(
        "/crawls/crawl-id?run_id=run-id",
      );
    });
});
