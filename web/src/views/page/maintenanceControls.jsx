import { uuid4 } from "../../util";
import React, { useEffect, useState } from "react";
import { crawlAPI } from "./crawlApi";
import { Field } from "./crawlEditor";

const frontierFormatActions = [
  "frontier_migrate",
  "origin_migrate",
  "origin_restore",
];

// Configuration-only controls; downloads stream through the browser rather
// than collecting the frontier audit in a JavaScript Blob.
export function MaintenanceControls({
  record,
  onError,
  protection = false,
  historyOptions,
}) {
  const [open, setOpen] = useState(false),
    [records, setRecords] = useState([]),
    [selected, setSelected] = useState(""),
    [run, setRun] = useState(""),
    [host, setHost] = useState(""),
    [depth, setDepth] = useState(2),
    [limit, setLimit] = useState(10000),
    [jobs, setJobs] = useState([]),
    [busy, setBusy] = useState(false),
    [storage, setStorage] = useState(null),
    [removal, setRemoval] = useState(null),
    [copyProofs, setCopyProofs] = useState([]),
    [inventoryConfirmed, setInventoryConfirmed] = useState(false);
  const current = record || records.find((r) => r.id === selected),
    cid = current?.id;
  const rid = run || current?.runs?.at(-1)?.id;
  useEffect(() => {
    if (!open || record) return;
    let live = true;
    crawlAPI("list")
      .then((rows) => {
        if (live) {
          setRecords(rows);
          setSelected((s) => s || rows[0]?.id || "");
        }
      })
      .catch((e) => {
        if (live) onError(e.message);
      });
    return () => {
      live = false;
    };
  }, [open, record]);
  useEffect(() => {
    if (!open || !cid) return;
    let live = true,
      timer;
    async function poll() {
      try {
        if (!protection && rid) {
          try {
            const status = await crawlAPI("storage_status", {
              crawl_id: cid,
              run_id: rid,
            });
            if (live) setStorage(status);
          } catch (e) {
            // A storage inspection failure must not hide its operation or
            // prevent cancellation/resume controls from being polled.
            if (live) onError(e.message);
          }
        }
        const ops = await crawlAPI("operations", {
          crawl_id: cid,
          run_id: rid,
        });
        if (live)
          setJobs(
            Object.values(ops).filter(
              (o) =>
                o.maintenance ||
                [
                  "text_prepare",
                  "text_remove",
                  "protection_reassess",
                  "history_convert",
                  "storage_reclaim",
                  "storage_audit",
                  "frontier_migrate",
                  "origin_migrate",
                  "origin_restore",
                ].includes(o.action),
            ),
          );
      } catch (e) {
        if (live) onError(e.message);
      }
      if (live) timer = setTimeout(poll, 2000);
    }
    poll();
    return () => {
      live = false;
      clearTimeout(timer);
    };
  }, [open, cid, rid]);
  const active = jobs.some((o) => ["accepted", "running"].includes(o.state));
  async function submit(action, extra = {}) {
    setBusy(true);
    onError("");
    try {
      const fresh = await crawlAPI("detail", { crawl_id: cid });
      if (!record)
        setRecords((rows) => rows.map((r) => (r.id === cid ? fresh : r)));
      const formatOperation = frontierFormatActions.includes(action);
      const op = await crawlAPI(formatOperation ? "command" : action, {
        crawl_id: cid,
        run_id: rid,
        id: uuid4(),
        host,
        review_depth: depth,
        candidate_limit: limit,
        history: historyOptions || current?.definition?.history || {},
        ...extra,
        ...(formatOperation ? { action } : {}),
        revision: fresh.revision,
      });
      if (action !== "maintenance_cancel") setJobs((rows) => [...rows, op]);
      return op;
    } catch (e) {
      onError(e.message);
    } finally {
      setBusy(false);
    }
  }
  const audit =
    cid && rid
      ? `/crawls/storage_audit/export?${new URLSearchParams({ crawl_id: cid, run_id: rid, revision: String(current.revision), id: uuid4() })}`
      : "";
  return (
    <details onToggle={(e) => setOpen(e.currentTarget.open)}>
      <summary>
        {protection ? "Stored-content reassessment" : "Storage maintenance"}
      </summary>
      {open && (
        <>
          {!record && (
            <Field label="Reassessment crawl">
              <select
                value={selected}
                onChange={(e) => {
                  setSelected(e.target.value);
                  setRun("");
                  setJobs([]);
                }}
              >
                {records.map((r) => (
                  <option key={r.id} value={r.id}>
                    {r.definition.name}
                  </option>
                ))}
              </select>
            </Field>
          )}
          <Field label={protection ? "Reassessment run" : "Maintenance run"}>
            <select value={rid || ""} onChange={(e) => setRun(e.target.value)}>
              {(current?.runs || []).map((r) => (
                <option key={r.id} value={r.id}>
                  {r.id} · {r.state}
                </option>
              ))}
            </select>
          </Field>
          {protection ? (
            <>
              <Field label="Reassessment host">
                <input
                  value={host}
                  onChange={(e) => setHost(e.target.value)}
                  placeholder="All stored hosts"
                />
              </Field>
              <Field label="Related-host review depth">
                <input
                  type="number"
                  min="0"
                  max="3"
                  disabled={!host.trim()}
                  value={depth}
                  onChange={(e) => setDepth(Number(e.target.value))}
                />
              </Field>
              <Field label="Maximum review candidates">
                <input
                  type="number"
                  min="1"
                  max="10000"
                  disabled={!host.trim()}
                  value={limit}
                  onChange={(e) => setLimit(Number(e.target.value))}
                />
              </Field>
              <button
                type="button"
                disabled={!rid || busy || active}
                onClick={() => submit("protection_reassess")}
              >
                Reassess stored history
              </button>
            </>
          ) : (
            <>
              {storage && (
                <dl aria-label="Frontier storage">
                  {Object.entries({
                    Compaction:
                      storage.backend === "origin-first-v1"
                        ? "Automatic"
                        : undefined,
                    "Allocated bytes": storage.disk?.allocated_bytes,
                    "File bytes": storage.disk?.bytes,
                    "Estimated obsolete bytes":
                      storage.disk?.estimated_obsolete_bytes,
                    "Estimated eligible files":
                      storage.disk?.estimated_eligible_files,
                    "Reclaimed bytes (session)":
                      storage.reclamation?.reclaimed_bytes,
                    "Reclamation files (session)": storage.reclamation?.files,
                    "Reclamation duration ns (session)":
                      storage.reclamation?.duration_ns,
                    "Legacy allocated bytes":
                      storage.legacy_storage?.disk?.allocated_bytes,
                    "Legacy estimated obsolete bytes":
                      storage.legacy_storage?.disk?.estimated_obsolete_bytes,
                  })
                    .filter(([, v]) => v !== undefined)
                    .map(([k, v]) => (
                      <React.Fragment key={k}>
                        <dt>{k}</dt>
                        <dd>{v}</dd>
                      </React.Fragment>
                    ))}
                  {storage.disk?.estimate_error && (
                    <dd role="alert">{storage.disk.estimate_error}</dd>
                  )}
                  {storage.reclamation?.error && (
                    <dd role="alert">{storage.reclamation.error}</dd>
                  )}
                </dl>
              )}
              {(storage?.backend !== "origin-first-v1" ||
                storage?.legacy_storage?.present) && (
                <button
                  type="button"
                  disabled={!rid || busy || active}
                  onClick={() => submit("storage_reclaim")}
                >
                  {storage?.backend === "origin-first-v1"
                    ? "Reclaim legacy storage"
                    : "Reclaim obsolete storage"}
                </button>
              )}
              <button
                type="button"
                disabled={!rid || busy || active}
                onClick={() => submit("history_convert")}
              >
                Convert stored history
              </button>
              <button
                type="button"
                disabled={
                  !rid ||
                  busy ||
                  active ||
                  !["paused", "stopped", "completed"].includes(
                    current?.runs?.find((r) => r.id === rid)?.state,
                  )
                }
                onClick={() => submit("text_prepare")}
              >
                Prepare text removal
              </button>
              {rid && !active && (
                <a href={audit} download>
                  Download frontier audit
                </a>
              )}
            </>
          )}
          {removal && (
            <section
              role="dialog"
              aria-modal="true"
              aria-label="Remove text and n-grams"
            >
              <h3>Remove text and n-grams</h3>
              <Field label="Recovery-copy verification">
                <input
                  type="file"
                  accept="application/json,.json"
                  onChange={async (e) => {
                    try {
                      const file = e.target.files?.[0];
                      if (!file) {
                        setCopyProofs([]);
                        return;
                      }
                      if (file.size > 2097152)
                        throw Error("Verification file exceeds 2 MiB");
                      const manifest = JSON.parse(await file.text());
                      if (!Array.isArray(manifest.copies))
                        throw Error("Copy verification manifest required");
                      setCopyProofs(manifest.copies);
                      onError("");
                    } catch (error) {
                      setCopyProofs([]);
                      onError(error.message);
                    }
                  }}
                />
              </Field>
              <label>
                <input
                  type="checkbox"
                  checked={inventoryConfirmed}
                  onChange={(e) => setInventoryConfirmed(e.target.checked)}
                />
                All known project copies verified
              </label>
              <button
                type="button"
                disabled={!inventoryConfirmed || busy || active}
                onClick={async () => {
                  const accepted = await submit("text_remove", {
                    preparation: removal.maintenance.job_id || removal.id,
                    inventory_complete: true,
                    confirm: true,
                    copies: copyProofs,
                  });
                  if (accepted) setRemoval(null);
                }}
              >
                Confirm removal
              </button>
              <button
                type="button"
                disabled={busy}
                onClick={() => setRemoval(null)}
              >
                Cancel removal
              </button>
            </section>
          )}
          <div aria-label="Maintenance operations">
            {jobs.map((job) => (
              <section key={`${job.id}:${job.run_id}`}>
                <strong>
                  {["frontier_migrate", "origin_migrate"].includes(job.action)
                    ? "Frontier migration"
                    : job.action === "origin_restore"
                      ? "Frontier restoration"
                      : job.action}{" "}
                  · {job.state}
                </strong>
                {job.maintenance && (
                  <p>
                    {job.maintenance.phase}
                    {job.action === "protection_reassess" ? (
                      <>
                        {" "}
                        · Records {job.maintenance.records} · Matches{" "}
                        {job.maintenance.blocked} · Reviews{" "}
                        {job.maintenance.reviews} · Unavailable{" "}
                        {job.maintenance.unavailable} · Oversized{" "}
                        {job.maintenance.oversized} · Candidates{" "}
                        {job.maintenance.candidates} · Read bytes{" "}
                        {job.maintenance.offset} / {job.maintenance.limit}
                      </>
                    ) : ["text_prepare", "text_remove"].includes(job.action) ? (
                      <>
                        {" "}
                        · Records {job.maintenance.records} · Compared{" "}
                        {job.maintenance.evaluable} · Unavailable{" "}
                        {job.maintenance.unavailable} · Text outputs{" "}
                        {job.maintenance.text_outputs} · N-gram outputs{" "}
                        {job.maintenance.ngram_outputs}
                        {job.maintenance.record_parity_complete
                          ? " · Record parity complete"
                          : ""}
                        {job.maintenance.shadow_records > 0
                          ? ` · Shadow records ${job.maintenance.shadow_records}`
                          : ""}
                        {" · Destinations "}
                        {job.maintenance.destinations_complete} /{" "}
                        {job.maintenance.destinations_total}
                      </>
                    ) : job.action === "storage_reclaim" ? (
                      <>
                        {" "}
                        · Files {job.maintenance.records} · Reclaimed bytes{" "}
                        {job.maintenance.offset}
                      </>
                    ) : frontierFormatActions.includes(job.action) ? (
                      <>
                        {" · Records "}
                        {job.maintenance.records}
                        {job.maintenance.phase ===
                          "preparing receipt cache" && (
                          <>
                            {" "}
                            · Shard {job.maintenance.source_index + 1} ·
                            Receipts {job.maintenance.offset}
                          </>
                        )}
                      </>
                    ) : job.action === "history_convert" ? (
                      <> · Logical bytes {job.maintenance.offset}</>
                    ) : (
                      <> · Keys {job.maintenance.records}</>
                    )}
                    {job.maintenance.partial ? " · Coverage incomplete" : ""}
                  </p>
                )}
                {job.error && <p role="alert">{job.error}</p>}
                {job.action === "text_prepare" &&
                  job.state === "completed" &&
                  (job.maintenance?.record_parity_complete ||
                    job.maintenance?.shadow_complete) && (
                    <button
                      type="button"
                      disabled={busy || active}
                      onClick={() => {
                        setRemoval(job);
                        setCopyProofs([]);
                        setInventoryConfirmed(false);
                      }}
                    >
                      Remove text and n-grams
                    </button>
                  )}

                {["accepted", "running"].includes(job.state) && (
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() =>
                      submit("maintenance_cancel", { operation_id: job.id })
                    }
                  >
                    Cancel {job.action}
                  </button>
                )}
                {["failed", "cancelled", "interrupted"].includes(job.state) &&
                  [
                    "text_prepare",
                    "text_remove",
                    "protection_reassess",
                    "frontier_migrate",
                    "origin_migrate",
                    "origin_restore",
                  ].includes(job.action) && (
                    <button
                      type="button"
                      disabled={busy || active}
                      onClick={() =>
                        submit(job.action, {
                          ...job.input,
                          resume: job.maintenance?.job_id || job.id,
                          id: uuid4(),
                          run_id: job.run_id,
                        })
                      }
                    >
                      {frontierFormatActions.includes(job.action)
                        ? "Resume"
                        : job.action === "protection_reassess"
                          ? "Resume reassessment"
                          : job.action === "text_prepare"
                            ? "Resume preparation"
                            : "Resume removal"}
                    </button>
                  )}
              </section>
            ))}
          </div>
        </>
      )}
    </details>
  );
}
