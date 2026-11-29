import React from "react";
export function IndexingStatus({ status }) {
  if (!status) return null;
  const state = status.state;
  const coverage = status.coverage || {};
  return (
    <>
      {state === "indexing" && <p role="status">Indexing saved records</p>}
      {state === "unavailable" && <p>Historical records unavailable</p>}
      {state === "indexing" && coverage.processed > 0 && (
        <small>
          {Number(coverage.processed).toLocaleString()} records processed
        </small>
      )}
      {!!(coverage.oversized || coverage.malformed || coverage.unavailable) && (
        <p>
          {[
            ["oversized", coverage.oversized],
            ["malformed", coverage.malformed],
            ["unsupported", coverage.unavailable],
          ]
            .filter(([, n]) => n > 0)
            .map(([label, n]) => `${Number(n).toLocaleString()} ${label}`)
            .join(" · ")}
        </p>
      )}
      {(status.error || state === "error") && (
        <p role="alert">{status.error || "Saved-record indexing failed"}</p>
      )}
    </>
  );
}
export function RecordDetails({ record: r }) {
  const fields = [
    ["Redirect", r.redirect],
    ["Fetch duration (ms)", r.duration_ms],
    ["Bytes received", r.bytes_received],
    ["Bytes stored", r.bytes_stored],
    ["Content type", r.content_type],
    ["Language", r.language],
  ].filter(([, v]) => v != null && v !== "" && v !== 0);
  if (!fields.length && !r.error) return null;
  return (
    <details>
      <summary>Details</summary>
      <dl>
        {fields.map(([label, value]) => (
          <div key={label}>
            <dt>{label}</dt>
            <dd>{value}</dd>
          </div>
        ))}
      </dl>
      {r.error && <p>{r.error}</p>}
    </details>
  );
}
