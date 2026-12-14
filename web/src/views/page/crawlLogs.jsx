import React, { useEffect, useRef, useState } from "react";
import { useHistory, useLocation, useParams } from "react-router-dom";
import CrawlNavigation from "./crawlNavigation";
import { crawlAPI } from "./crawlApi";
import { RecordDetails, IndexingStatus } from "./savedRecords";
import "./workspace.css";
import "./report.css";
const empty = {
  host: "",
  url_prefix: "",
  text: "",
  outcome: "",
  http_status: "",
  from: "",
  to: "",
};
export default function CrawlLogs() {
  const { crawlId } = useParams(),
    location = useLocation(),
    history = useHistory();
  const params = new URLSearchParams(location.search),
    runId = params.get("run_id") || "",
    allRuns = params.get("all_runs") === "1",
    selectedHost = params.get("host") || "";
  const [draft, setDraft] = useState(() => ({ ...empty, host: selectedHost })),
    [filters, setFilters] = useState(() => ({ ...empty, host: selectedHost })),
    [cursors, setCursors] = useState([""]),
    [result, setResult] = useState(null),
    [error, setError] = useState(""),
    [busy, setBusy] = useState(false),
    [refresh, setRefresh] = useState(0);
  const version = useRef(0),
    after = cursors.at(-1),
    filterKey = JSON.stringify(filters);
  useEffect(() => {
    setCursors([""]);
    setResult(null);
  }, [crawlId, runId, allRuns]);
  useEffect(() => {
    setDraft((v) => ({ ...v, host: selectedHost }));
    setFilters((v) => ({ ...v, host: selectedHost }));
    setCursors([""]);
  }, [crawlId, selectedHost]);
  useEffect(() => {
    let live = true,
      timer;
    const controller = new AbortController(),
      current = ++version.current;
    setBusy(true);
    setResult(null);
    setError("");
    async function fetchRows() {
      try {
        const data = await crawlAPI(
          "records",
          {
            crawl_id: crawlId,
            run_id: runId,
            all_runs: allRuns,
            ...filters,
            http_status: Number(filters.http_status) || 0,
            from: filters.from
              ? Math.floor(new Date(filters.from).getTime() / 1000)
              : 0,
            to: filters.to
              ? Math.floor(new Date(filters.to).getTime() / 1000)
              : 0,
            after,
            limit: 50,
          },
          { signal: controller.signal },
        );
        if (live && current === version.current) {
          setResult(data);
          setError("");
        }
      } catch (e) {
        if (live && !controller.signal.aborted) setError(e.message);
      } finally {
        if (live) {
          setBusy(false);
          if (!after) timer = setTimeout(fetchRows, 5000);
        }
      }
    }
    fetchRows();
    return () => {
      live = false;
      controller.abort();
      clearTimeout(timer);
      version.current++;
    };
  }, [crawlId, runId, allRuns, filterKey, after, refresh]);
  function submit(e) {
    e.preventDefault();
    if (draft.from && draft.to && new Date(draft.from) > new Date(draft.to)) {
      setError("From must precede To");
      return;
    }
    setFilters({ ...draft });
    setCursors([""]);
    setRefresh((n) => n + 1);
  }
  function selectRun(value) {
    const search = new URLSearchParams();
    if (selectedHost) search.set("host", selectedHost);
    if (value === "all") search.set("all_runs", "1");
    else if (value) search.set("run_id", value);
    history.push({ pathname: location.pathname, search: search.toString() });
  }
  return (
    <main className="crawl-workspace saved-records">
      <header className="crawl-heading">
        <h1>Logs</h1>
        <CrawlNavigation crawlId={crawlId} active="Logs" />
      </header>
      <form className="crawl-panel saved-record-filters" onSubmit={submit}>
        <label>
          Run
          <select
            aria-label="Run"
            value={allRuns ? "all" : runId}
            onChange={(e) => selectRun(e.target.value)}
          >
            <option value="">Latest run</option>
            <option value="all">All runs</option>
            {(result?.runs || []).map((run) => (
              <option key={run.id} value={run.id}>
                {new Date(run.created * 1000).toLocaleString()} ·{" "}
                {run.id.slice(0, 8)}
              </option>
            ))}
          </select>
        </label>
        {[
          ["Host", "host", "text"],
          ["URL prefix", "url_prefix", "url"],
          ["Title or error", "text", "text"],
          ["HTTP status", "http_status", "number"],
          ["From", "from", "datetime-local"],
          ["To", "to", "datetime-local"],
        ].map(([label, key, type]) => (
          <label key={key}>
            {label}
            <input
              aria-label={label}
              type={type}
              min={key === "http_status" ? 100 : undefined}
              max={key === "http_status" ? 599 : undefined}
              maxLength={key === "text" || key === "host" ? 1024 : undefined}
              value={draft[key]}
              onChange={(e) => setDraft({ ...draft, [key]: e.target.value })}
            />
          </label>
        ))}
        <label>
          Outcome
          <select
            aria-label="Outcome"
            value={draft.outcome}
            onChange={(e) => setDraft({ ...draft, outcome: e.target.value })}
          >
            <option value="">All outcomes</option>
            <option value="success">Success</option>
            <option value="failed">Failed</option>
          </select>
        </label>
        <button type="submit" disabled={busy}>
          Search
        </button>
        <button
          type="button"
          onClick={() => {
            setDraft(empty);
            setFilters(empty);
            setCursors([""]);
            setRefresh((n) => n + 1);
          }}
        >
          Clear filters
        </button>
        <button
          type="button"
          onClick={() => {
            setCursors([""]);
            setRefresh((n) => n + 1);
          }}
        >
          Refresh
        </button>
      </form>
      {error && <p role="alert">{error}</p>}
      {busy && <p role="status">Loading records…</p>}
      {(result?.indexing || []).map((index) => (
        <IndexingStatus key={index.run_id} status={index.status} />
      ))}
      {result && (
        <section className="crawl-panel" aria-label="Saved crawl records">
          {result.rows.length ? (
            <div
              className="crawl-table-scroll"
              role="region"
              aria-label="Record table"
              tabIndex={0}
            >
              <table>
                <thead>
                  <tr>
                    {[
                      "Time",
                      "URL",
                      "HTTP status",
                      "Outcome",
                      "Title or error",
                    ].map((label) => (
                      <th key={label}>{label}</th>
                    ))}
                  </tr>
                </thead>
                <tbody>
                  {result.rows.map((record) => (
                    <tr key={`${record.run_id}:${record.key}`}>
                      <td>
                        {record.timestamp
                          ? new Date(record.timestamp * 1000).toLocaleString()
                          : "—"}
                      </td>
                      <td className="crawl-result-uri">{record.uri}</td>
                      <td>{record.http_status || "No response"}</td>
                      <td>{record.outcome}</td>
                      <td>
                        {record.error || record.title || "—"}
                        <RecordDetails record={record} />
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          ) : (
            <p>Empty</p>
          )}
          <div className="crawl-actions">
            <button
              disabled={cursors.length < 2 || busy}
              onClick={() => setCursors((old) => old.slice(0, -1))}
            >
              Previous
            </button>
            <span>Page {cursors.length}</span>
            <button
              disabled={!result.next || busy}
              onClick={() => setCursors((old) => [...old, result.next])}
            >
              Next
            </button>
          </div>
        </section>
      )}
    </main>
  );
}
