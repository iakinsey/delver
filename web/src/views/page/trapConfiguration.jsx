import React, { useEffect, useRef, useState } from "react";
import { crawlAPI, words } from "./crawlApi";
import { uuid4 } from "../../util";

// Operator actions live with configuration; the Traps view is a report.
export function TrapConfiguration({ record }) {
  const [open, setOpen] = useState(false),
    [view, setView] = useState(null),
    [after, setAfter] = useState(""),
    [host, setHost] = useState(""),
    [error, setError] = useState(""),
    [busy, setBusy] = useState(false);
  const [operation, setOperation] = useState(null),
    [analysis, setAnalysis] = useState(null),
    [refresh, setRefresh] = useState(0);
  const pending = useRef(null);
  function trackOperation(op) {
    pending.current = op.id;
    setOperation(op);
  }
  useEffect(() => {
    if (!open) return;
    let live = true;
    const abort = new AbortController();
    crawlAPI(
      "traps",
      { crawl_id: record.id, host, after, limit: 50 },
      { signal: abort.signal },
    )
      .then((v) => {
        if (live) setView(v);
      })
      .catch((e) => {
        if (live && !abort.signal.aborted) setError(e.message);
      });
    return () => {
      live = false;
      abort.abort();
    };
  }, [open, record.id, host, after, refresh]);
  useEffect(() => {
    if (!open) return;
    let live = true,
      timer;
    async function poll() {
      try {
        const ops = await crawlAPI("operations", { crawl_id: record.id });
        const values = Object.values(ops);
        const op = values.find(
          (v) =>
            (v.action === "trap_analyze" || v.action === "trap_override") &&
            ["accepted", "running"].includes(v.state),
        );
        if (!live) return;
        if (pending.current && !values.some((v) => v.id === pending.current)) {
          timer = setTimeout(poll, 1000);
          return;
        }
        if (pending.current && !op) {
          const done = values.find((v) => v.id === pending.current);
          if (done?.state === "failed")
            setError(done.error || "Operation failed");
          setRefresh((n) => n + 1);
        }
        pending.current = op?.id || null;
        setOperation(op || null);
        setAnalysis(
          values
            .filter((v) => v.action === "trap_analyze")
            .sort(
              (a, b) =>
                (b.updated || 0) - (a.updated || 0) ||
                (b.analysis?.epoch || 0) - (a.analysis?.epoch || 0),
            )[0] || null,
        );
        timer = setTimeout(poll, 1000);
      } catch (e) {
        if (live) {
          setError(e.message);
          timer = setTimeout(poll, 3000);
        }
      }
    }
    poll();
    return () => {
      live = false;
      clearTimeout(timer);
    };
  }, [open, record.id]);
  async function exempt(f) {
    setBusy(true);
    setError("");
    try {
      const detail = await crawlAPI("detail", { crawl_id: record.id });
      const op = await crawlAPI("trap_override", {
        crawl_id: record.id,
        revision: detail.revision,
        id: uuid4(),
        finding_id: f.id,
        site: f.site,
        exempt: !f.exempt,
        scope: f.pattern === "*" ? "site" : "pattern",
      });
      trackOperation(op);
      setRefresh((n) => n + 1);
    } catch (e) {
      setError(e.message);
    } finally {
      setBusy(false);
    }
  }
  return (
    <details onToggle={(e) => setOpen(e.currentTarget.open)}>
      <summary>Trap overrides</summary>
      <label>
        Host
        <input
          aria-label="Trap override host"
          value={host}
          maxLength={253}
          onChange={(e) => {
            setHost(e.target.value);
            setAfter("");
          }}
        />
      </label>
      <button
        type="button"
        disabled={busy || !!operation}
        onClick={async () => {
          setBusy(true);
          setError("");
          try {
            const detail = await crawlAPI("detail", { crawl_id: record.id });
            const op = await crawlAPI("trap_analyze", {
              crawl_id: record.id,
              revision: detail.revision,
              id: uuid4(),
            });
            trackOperation(op);
          } catch (e) {
            setError(e.message);
          } finally {
            setBusy(false);
          }
        }}
      >
        Analyze stored results
      </button>
      {analysis &&
        ["failed", "cancelled"].includes(analysis.state) &&
        analysis.analysis && (
          <button
            type="button"
            disabled={busy || !!operation}
            onClick={async () => {
              setBusy(true);
              setError("");
              try {
                const detail = await crawlAPI("detail", {
                  crawl_id: record.id,
                });
                trackOperation(
                  await crawlAPI("trap_analyze", {
                    crawl_id: record.id,
                    revision: detail.revision,
                    id: uuid4(),
                    resume: analysis.id,
                  }),
                );
              } catch (e) {
                setError(e.message);
              } finally {
                setBusy(false);
              }
            }}
          >
            Resume analysis
          </button>
        )}
      {operation?.action === "trap_analyze" && (
        <button
          type="button"
          onClick={async () => {
            try {
              const detail = await crawlAPI("detail", { crawl_id: record.id });
              await crawlAPI("trap_cancel", {
                crawl_id: record.id,
                revision: detail.revision,
                operation_id: operation.id,
              });
            } catch (e) {
              setError(e.message);
            }
          }}
        >
          Cancel analysis
        </button>
      )}
      {error && <p role="alert">{error}</p>}
      {operation && <p role="status">{words(operation.state)}</p>}
      {analysis?.error && <p role="alert">{analysis.error}</p>}
      {analysis?.analysis && (
        <dl>
          {[
            ["Records", analysis.analysis.records],
            ["Unavailable", analysis.analysis.unavailable],
            ["Oversized", analysis.analysis.oversized],
            ["Protected", analysis.analysis.protected],
            ["Bytes read", analysis.analysis.offset],
          ].map(([k, v]) => (
            <React.Fragment key={k}>
              <dt>{k}</dt>
              <dd>{(v || 0).toLocaleString()}</dd>
            </React.Fragment>
          ))}
        </dl>
      )}
      {(view?.rows || []).map((f) => (
        <div className="trap-override-row" key={f.id}>
          <code>
            {f.site}
            {f.pattern}
          </code>{" "}
          · {words(f.status)}
          {
            <button
              type="button"
              disabled={busy || !!operation}
              onClick={() => exempt(f)}
            >
              {f.pattern === "*"
                ? "Restore"
                : f.exempt
                  ? "Re-enable"
                  : "Exempt"}
            </button>
          }
        </div>
      ))}
      <button type="button" disabled={!after} onClick={() => setAfter("")}>
        First
      </button>
      <button
        type="button"
        disabled={!view?.next}
        onClick={() => setAfter(view.next)}
      >
        Next
      </button>
    </details>
  );
}
