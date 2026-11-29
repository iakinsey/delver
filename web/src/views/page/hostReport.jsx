import React, { useEffect, useState } from "react";
import { crawlAPI } from "./crawlApi";
import { RecordDetails, IndexingStatus } from "./savedRecords";
const number = (v) =>
  Number(v || 0).toLocaleString(undefined, { maximumFractionDigits: 2 });
const date = (v) => new Date(v * 1000).toLocaleString();
export default function HostReport({
  crawlId,
  runId,
  host,
  importance,
  graphRevision,
}) {
  const [report, setReport] = useState(null),
    [error, setError] = useState("");
  useEffect(() => {
    let live = true;
    const controller = new AbortController();
    setReport(null);
    setError("");
    let timer;
    async function poll() {
      try {
        const r = await crawlAPI(
          "host_report",
          { crawl_id: crawlId, run_id: runId, host },
          { signal: controller.signal },
        );
        if (live) {
          setReport(r);
          setError("");
        }
      } catch (e) {
        if (live && !controller.signal.aborted) setError(e.message);
      }
      if (live) timer = setTimeout(poll, 5000);
    }
    poll();
    return () => {
      live = false;
      clearTimeout(timer);
      controller.abort();
    };
  }, [crawlId, runId, host]);
  if (!host) return null;
  return (
    <article className="host-report" aria-label="Host report">
      <h2>{host}</h2>
      {error && <p role="alert">{error}</p>}
      {!report && !error && <p role="status">Loading host report…</p>}
      {report && (
        <>
          <IndexingStatus status={report.indexing} />
          {!report.found && <p>Host not recorded</p>}
          <dl className="host-metrics">
            {[
              ["URLs known", report.known],
              ["URLs visited", report.visited],
              ["URLs not visited", report.not_visited],
              ["Incoming hosts", report.incoming],
              ["Outgoing hosts", report.outgoing],
              ["Connected hosts", report.connections],
              ["Recorded attempts", report.attempts],
              ["Successful attempts", report.successes],
              ["Failed attempts", report.failures],
              ...(report.first_fetch
                ? [["First recorded fetch", date(report.first_fetch)]]
                : []),
              ...(report.last_fetch
                ? [["Latest recorded fetch", date(report.last_fetch)]]
                : []),
              ...(report.average_duration_ms != null
                ? [["Average fetch duration (ms)", report.average_duration_ms]]
                : []),
              ...(report.bytes_received
                ? [["Bytes received", report.bytes_received]]
                : []),
              ...(report.bytes_stored
                ? [["Bytes stored", report.bytes_stored]]
                : []),
            ].map(([label, value]) => (
              <div key={label}>
                <dt>{label}</dt>
                <dd>{typeof value === "number" ? number(value) : value}</dd>
              </div>
            ))}
          </dl>
          {report.trap_excluded && <p>Trap exclusion: active</p>}
          {report.family && (
            <p>
              Repeated-page family: {report.family.id.slice(0, 12)} ·{" "}
              {report.family.confirmed ? "Confirmed" : "Unconfirmed"}
              {report.family.exempt ? " · Exempt" : ""}
            </p>
          )}
          {importance && (
            <section aria-label="Neighborhood importance">
              <h3>Neighborhood importance</h3>
              <dl className="host-metrics">
                <div>
                  <dt>Authority percentile</dt>
                  <dd>{number(importance.percentile)}</dd>
                </div>
                <div>
                  <dt>Cross-community connections</dt>
                  <dd>{number(importance.bridges)}</dd>
                </div>
              </dl>
              <small>
                Displayed neighborhood · graph revision {graphRevision}
              </small>
            </section>
          )}
          <div className="host-report-tables">
            {[
              ["HTTP statuses", report.statuses],
              ["Content types", report.content_types],
              ["Languages", report.languages],
              ["Page titles", report.titles],
              ["Redirect destinations", report.redirects],
            ]
              .filter(([, rows]) => rows?.length)
              .map(([label, rows]) => (
                <section key={label}>
                  <h3>{label}</h3>
                  <table>
                    <thead>
                      <tr>
                        <th>{label}</th>
                        <th>Records</th>
                      </tr>
                    </thead>
                    <tbody>
                      {rows.map((row) => (
                        <tr key={row.value}>
                          <td>{row.value || "No response"}</td>
                          <td>{number(row.count)}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </section>
              ))}
          </div>
          {!!report.records?.length && (
            <section>
              <h3>Latest recorded pages</h3>
              {report.records.map((record) => (
                <div key={record.key}>
                  <p className="crawl-result-uri">{record.uri}</p>
                  <RecordDetails record={record} />
                </div>
              ))}
            </section>
          )}
          <small>
            Host graph revision {report.revision}
            {report.partial ? " · Incomplete historical links" : ""}
          </small>
        </>
      )}
    </article>
  );
}
