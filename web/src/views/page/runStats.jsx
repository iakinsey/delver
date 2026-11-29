import React, { useEffect, useState } from "react";
import { crawlAPI } from "./crawlApi";
const number = (value) =>
  Number(value || 0).toLocaleString(undefined, { maximumFractionDigits: 2 });
export default function RunStats({ crawlId, runId }) {
  const [summary, setSummary] = useState(null),
    [error, setError] = useState("");
  useEffect(() => {
    let live = true,
      timer;
    const controller = new AbortController();
    setSummary(null);
    setError("");
    async function poll() {
      try {
        const data = await crawlAPI(
          "report",
          { crawl_id: crawlId, run_id: runId },
          { signal: controller.signal },
        );
        if (live) {
          setSummary(data);
          setError("");
        }
      } catch (e) {
        if (live) setError(e.message);
      }
      if (live) timer = setTimeout(poll, 2000);
    }
    poll();
    return () => {
      live = false;
      clearTimeout(timer);
      controller.abort();
    };
  }, [crawlId, runId]);
  return (
    <section aria-label="Run statistics">
      {error && <p role="alert">{error}</p>}
      {summary && (
        <>
          <div className="report-cards" aria-label="Run report metrics">
            {[
              [
                summary.requests_per_second,
                "Requests/s",
                summary.rate_basis === "average"
                  ? "Average over running time"
                  : "Completed fetch attempts · 60s",
              ],
              [
                summary.counts.visited,
                "URLs visited",
                "Unique URLs with an HTTP response",
              ],
              [
                summary.counts.not_visited,
                "URLs not visited",
                "Discovered URLs without an HTTP response",
              ],
            ].map(([value, label, note]) => (
              <div key={label}>
                <strong>{number(value)}</strong>
                <span>{label}</span>
                <small>{note}</small>
              </div>
            ))}
          </div>
          {summary.backfill_error && (
            <p role="alert">{summary.backfill_error}</p>
          )}
          {summary.counts.partial && (
            <p>
              Partial history
              {summary.backfill_pending ? " · Backfill running" : ""}
            </p>
          )}
        </>
      )}
    </section>
  );
}
