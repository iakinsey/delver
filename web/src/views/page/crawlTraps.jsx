import React, { useEffect, useState } from "react";
import { Link, useLocation, useParams } from "react-router-dom";
import CrawlNavigation from "./crawlNavigation";
import { crawlAPI, words } from "./crawlApi";
import { HostGraph } from "./hostGraph";
import "./workspace.css";
import "./report.css";
const defaults = {
  host: "",
  family: "",
  status: "",
  mechanism: "",
  from: "",
  to: "",
};
const date = (at) => (at ? new Date(at * 1000).toLocaleString() : "—");
const states = [
  "suspected",
  "confirmed",
  "suppressed",
  "inconclusive",
  "exempt",
  "sample_complete",
  "budget_exhausted",
];
export default function CrawlTraps() {
  const { crawlId } = useParams(),
    location = useLocation();
  const runId = new URLSearchParams(location.search).get("run_id") || "";
  const [draft, setDraft] = useState(defaults),
    [filters, setFilters] = useState(defaults);
  const [cursors, setCursors] = useState([""]),
    [result, setResult] = useState(null);
  const [error, setError] = useState(""),
    [busy, setBusy] = useState(false),
    [refresh, setRefresh] = useState(0);
  const [selected, setSelected] = useState(null),
    [finding, setFinding] = useState(null),
    [view, setView] = useState(null),
    [node, setNode] = useState(null);
  const after = cursors.at(-1),
    filterKey = JSON.stringify(filters);
  const root = `/crawls/${encodeURIComponent(crawlId)}`;
  const query = new URLSearchParams();
  if (runId) query.set("run_id", runId);
  const link = (route, host) => {
    const p = new URLSearchParams(query);
    if (host) p.set("host", host);
    return `${root}${route}?${p}`;
  };
  useEffect(() => {
    if (!result?.indexing) return;
    const timer = setTimeout(() => setRefresh((n) => n + 1), 1000);
    return () => clearTimeout(timer);
  }, [result]);
  useEffect(() => {
    setCursors([""]);
    setSelected(null);
    setResult(null);
  }, [crawlId, runId]);
  useEffect(() => {
    const controller = new AbortController();
    let live = true;
    setBusy(true);
    setError("");
    crawlAPI(
      "traps",
      {
        crawl_id: crawlId,
        run_id: runId,
        ...filters,
        from: filters.from ? Math.floor(Date.parse(filters.from) / 1000) : 0,
        to: filters.to ? Math.floor(Date.parse(filters.to) / 1000) : 0,
        after,
        limit: 50,
      },
      { signal: controller.signal },
    )
      .then((r) => {
        if (live) setResult(r);
      })
      .catch((e) => {
        if (live && !controller.signal.aborted) setError(e.message);
      })
      .finally(() => {
        if (live) setBusy(false);
      });
    return () => {
      live = false;
      controller.abort();
    };
  }, [crawlId, runId, filterKey, after, refresh]);
  useEffect(() => {
    setFinding(null);
    setView(null);
    setNode(null);
    if (!selected) return;
    const controller = new AbortController();
    let live = true;
    crawlAPI(
      "trap",
      { crawl_id: crawlId, run_id: runId, finding_id: selected },
      { signal: controller.signal },
    )
      .then(async (f) => {
        if (!live) return;
        setFinding(f);
        const host = new URL(f.origin).hostname;
        const graph = await crawlAPI(
          "host_graph",
          {
            crawl_id: crawlId,
            run_id: runId,
            host,
            depth: 2,
            mode: "hosts",
            node_limit: 200,
            edge_limit: 2000,
            hide_traps: false,
          },
          { signal: controller.signal },
        );
        if (live) setView(graph);
      })
      .catch((e) => {
        if (live && !controller.signal.aborted) setError(e.message);
      });
    return () => {
      live = false;
      controller.abort();
    };
  }, [selected, crawlId, runId]);
  function submit(e) {
    e.preventDefault();
    if (
      draft.from &&
      draft.to &&
      Date.parse(draft.from) > Date.parse(draft.to)
    ) {
      setError("From must precede To");
      return;
    }
    setSelected(null);
    setCursors([""]);
    setFilters({ ...draft });
  }
  return (
    <main className="crawl-workspace saved-records">
      <header className="crawl-heading">
        <h1>Traps</h1>
        <CrawlNavigation crawlId={crawlId} active="Traps" />
      </header>
      <section className="crawl-panel">
        {result?.indexing && <p role="status">Indexing legacy findings</p>}
        <div className="report-toolbar">
          {states.map((status) => (
            <span key={status}>
              {words(status)}:{" "}
              {(result?.counts?.[status] || 0).toLocaleString()}
            </span>
          ))}
          <Link to={link("", "")}>Configure</Link>
        </div>
      </section>
      <form className="crawl-panel saved-record-filters" onSubmit={submit}>
        <label>
          Host
          <input
            aria-label="Host"
            maxLength={253}
            value={draft.host}
            onChange={(e) => setDraft({ ...draft, host: e.target.value })}
          />
        </label>
        <label>
          Family
          <input
            aria-label="Family"
            maxLength={64}
            value={draft.family}
            onChange={(e) => setDraft({ ...draft, family: e.target.value })}
          />
        </label>
        <label>
          Status
          <select
            aria-label="Status"
            value={draft.status}
            onChange={(e) => setDraft({ ...draft, status: e.target.value })}
          >
            <option value="">All</option>
            {states.map((v) => (
              <option key={v} value={v}>
                {words(v)}
              </option>
            ))}
          </select>
        </label>
        <label>
          Mechanism
          <select
            aria-label="Mechanism"
            value={draft.mechanism}
            onChange={(e) => setDraft({ ...draft, mechanism: e.target.value })}
          >
            <option value="">All</option>
            {[
              "shared_structure",
              "gateway_convergence",
              "repeated_link_patterns",
              "low_discovery_novelty",
              "content_equivalent_variants",
              "near_content_variants",
              "repeated_ancestry",
              "distribution_anomaly",
              "expanding_url_patterns",
              "navigation_cycle",
            ].map((v) => (
              <option key={v} value={v}>
                {words(v)}
              </option>
            ))}
          </select>
        </label>
        {["from", "to"].map((key) => (
          <label key={key}>
            {words(key)}
            <input
              aria-label={key === "from" ? "From" : "To"}
              type="datetime-local"
              value={draft[key]}
              onChange={(e) => setDraft({ ...draft, [key]: e.target.value })}
            />
          </label>
        ))}
        <button disabled={busy} type="submit">
          Search
        </button>
        <button
          type="button"
          disabled={busy}
          onClick={() => setRefresh((n) => n + 1)}
        >
          Refresh
        </button>
      </form>
      {error && <p role="alert">{error}</p>}
      <section className="crawl-panel" aria-busy={busy}>
        <div className="saved-record-table">
          <table>
            <thead>
              <tr>
                <th>Host</th>
                <th>Pattern</th>
                <th>Status</th>
                <th>Observations</th>
                <th>Latest</th>
              </tr>
            </thead>
            <tbody>
              {(result?.rows || []).map((f) => (
                <tr key={f.id}>
                  <td>
                    <button onClick={() => setSelected(f.id)}>
                      {new URL(f.origin).hostname}
                    </button>
                  </td>
                  <td>
                    <code>{f.pattern}</code>
                  </td>
                  <td>{words(f.status)}</td>
                  <td>{f.samples}</td>
                  <td>{date(f.latest)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
        {!busy && result?.rows?.length === 0 && <p>Empty</p>}
        <div className="report-toolbar">
          <button
            disabled={busy || cursors.length < 2}
            onClick={() => setCursors((v) => v.slice(0, -1))}
          >
            Previous
          </button>
          <button
            disabled={busy || !result?.next}
            onClick={() => setCursors((v) => [...v, result.next])}
          >
            Next
          </button>
        </div>
      </section>
      {finding && (
        <section className="crawl-panel trap-finding">
          <header className="report-toolbar">
            <h2>{new URL(finding.origin).hostname}</h2>
            <button onClick={() => setSelected(null)}>Close</button>
          </header>
          <dl>
            {[
              [
                "Scope",
                finding.pattern === "*"
                  ? "Canonical site"
                  : "Path/query pattern",
              ],
              ["Pattern", finding.pattern],
              ["Canonical site", finding.site],
              ...(finding.family ? [["Family", finding.family]] : []),
              ["Status", words(finding.status)],
              ["Reason", words(finding.reason)],
              ["Rule version", finding.version],
              ["Coverage", words(finding.coverage)],
              ["Observations", finding.samples],
              ["First", date(finding.first)],
              ["Latest", date(finding.latest)],
            ].map(([k, v]) => (
              <React.Fragment key={k}>
                <dt>{k}</dt>
                <dd>{v}</dd>
              </React.Fragment>
            ))}
          </dl>
          {finding.survey && (
            <>
              <h3>Survey</h3>
              <dl>
                {[
                  ["Status", words(finding.survey.status)],
                  ["Reason", words(finding.survey.reason)],
                  [
                    "Pattern deliveries",
                    `${finding.survey.pattern_used} / ${finding.survey.pattern_limit}`,
                  ],
                  [
                    "Site deliveries",
                    `${finding.survey.site_used} / ${finding.survey.site_limit}`,
                  ],
                  [
                    "Family deliveries (observed)",
                    finding.survey.family_used == null
                      ? `Limit ${finding.survey.family_limit}`
                      : `${finding.survey.family_used} / ${finding.survey.family_limit}`,
                  ],
                  [
                    "Family sites (observed)",
                    finding.survey.family_sites == null
                      ? `Limit ${finding.survey.family_sites_limit}`
                      : `${finding.survey.family_sites} / ${finding.survey.family_sites_limit}`,
                  ],
                  ["Outstanding deliveries", finding.survey.outstanding],
                  ["Unchanged observations", finding.survey.no_new],
                ].map(([k, v]) => (
                  <React.Fragment key={k}>
                    <dt>{k}</dt>
                    <dd>{v}</dd>
                  </React.Fragment>
                ))}
              </dl>
            </>
          )}
          {finding.examples?.length > 0 && (
            <>
              <h3>Observed URLs</h3>
              <ul>
                {finding.examples.map((u) => (
                  <li key={u}>
                    <code>{u}</code>
                  </li>
                ))}
              </ul>
            </>
          )}
          {finding.gateway && (
            <>
              <h3>Recorded gateway convergence</h3>
              <dl>
                <dt>Destination</dt>
                <dd>
                  <code>{finding.gateway.destination}</code>
                </dd>
                <dt>Members</dt>
                <dd>{finding.gateway.members}</dd>
                <dt>Suppressed members</dt>
                <dd>{finding.gateway.suppressed_members}</dd>
              </dl>
              {finding.gateway.representatives?.length > 0 && (
                <ul>
                  {finding.gateway.representatives.slice(0, 20).map((uri) => (
                    <li key={uri}>
                      <code>{uri}</code>
                    </li>
                  ))}
                </ul>
              )}
            </>
          )}
          <h3>Evidence</h3>
          <div className="saved-record-table">
            <table>
              <thead>
                <tr>
                  <th>Mechanism</th>
                  <th>Evidence group</th>
                  <th>Measured</th>
                  <th>Threshold</th>
                  <th>Samples</th>
                  <th>Windows</th>
                  <th>Matched</th>
                  <th>Enforcement</th>
                </tr>
              </thead>
              <tbody>
                {(finding.signals || []).map((s) => (
                  <tr key={s.mechanism}>
                    <td>{words(s.mechanism)}</td>
                    <td>{words(s.group)}</td>
                    <td>{s.value}</td>
                    <td>{s.threshold}</td>
                    <td>{s.samples}</td>
                    <td>{s.windows}</td>
                    <td>{s.met ? "Yes" : "No"}</td>
                    <td>{s.enforceable ? "Eligible" : "Observe only"}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          {finding.transitions?.length > 0 && (
            <>
              <h3>Transitions</h3>
              <ul>
                {finding.transitions.map((t, i) => (
                  <li key={i}>
                    {date(t.at)} · {words(t.status)} · {words(t.reason)}
                  </li>
                ))}
              </ul>
            </>
          )}
          <div className="report-toolbar">
            <Link to={link("/search", new URL(finding.origin).hostname)}>
              Search
            </Link>
            <Link to={link("/network", new URL(finding.origin).hostname)}>
              Network
            </Link>
            <Link to={link("/logs", new URL(finding.origin).hostname)}>
              Logs
            </Link>
          </div>
          <h3>Recorded host neighborhood</h3>
          <p>
            Depth 2 · Up to 200 hosts / 2,000 edges · Observed links only ·
            Gray: unvisited
          </p>
          {view && (
            <HostGraph view={view} onPick={setNode} onError={setError} />
          )}
          {node && (
            <dl>
              <dt>Host</dt>
              <dd>{node.name}</dd>
              <dt>Visited</dt>
              <dd>{node.visited ? "Yes" : "No"}</dd>
              <dt>Depth</dt>
              <dd>{node.depth}</dd>
            </dl>
          )}
        </section>
      )}
    </main>
  );
}
