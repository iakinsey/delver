import React from "react";

const labels = {
  pending: "Cleanup pending",
  running: "Cleanup active",
  failed: "Cleanup failed",
  waiting_for_recovery: "Local cleanup complete · Waiting for recovery copies",
};

export default function CleanupStatus({ rows = [] }) {
  if (!rows.length) return null;
  return (
    <div aria-label="Protection cleanup" className="cleanup-status">
      {rows.map((row) => {
        const p = row.progress;
        const elapsed = p?.started
          ? Math.max(0, Math.floor((Date.now() - Date.parse(p.started)) / 1000))
          : null;
        return (
          <div key={row.id}>
            <span role="status">{labels[row.state] || row.state}</span>
            {p && row.state === "running" && (
              <dl>
                <dt>Phase</dt>
                <dd>{p.phase}</dd>
                {p.destination && (
                  <>
                    <dt>Destination</dt>
                    <dd>{p.destination}</dd>
                  </>
                )}
                {p.phase_started &&
                  Number.isFinite(Date.parse(p.phase_started)) && (
                    <>
                      <dt>Phase elapsed</dt>
                      <dd>
                        {Math.max(
                          0,
                          Math.floor(
                            (Date.now() - Date.parse(p.phase_started)) / 1000,
                          ),
                        )}
                        s
                      </dd>
                    </>
                  )}
                <dt>Records scanned</dt>
                <dd>{Number(p.processed || 0).toLocaleString()}</dd>
                {Number.isFinite(elapsed) && (
                  <>
                    <dt>Elapsed</dt>
                    <dd>{elapsed}s</dd>
                  </>
                )}
                {p.updated && Number.isFinite(Date.parse(p.updated)) && (
                  <>
                    <dt>Last progress</dt>
                    <dd>
                      <time dateTime={p.updated}>
                        {new Date(p.updated).toLocaleTimeString()}
                      </time>
                    </dd>
                  </>
                )}
              </dl>
            )}
            {row.error && <p role="alert">{row.error}</p>}
          </div>
        );
      })}
    </div>
  );
}
