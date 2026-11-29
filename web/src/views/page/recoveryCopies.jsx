import React, { useState, useEffect } from "react";
import { Field } from "./crawlEditor";

export function RecoveryCopies({ state, call, onState, onError }) {
  const [digest, setDigest] = useState("");
  useEffect(() => {
    let live = true;
    call("recovery_status")
      .then((p) => {
        if (live) setDigest(p.digest);
      })
      .catch((e) => {
        if (live) onError(e.message);
      });
    return () => {
      live = false;
    };
  }, [state.revision]);
  const [copy, setCopy] = useState({
    id: "",
    host: "",
    path: "",
    format: "tar",
    sha256: "",
  });
  const [busy, setBusy] = useState(false);
  async function perform(action, data) {
    setBusy(true);
    onError("");
    try {
      onState(await call(action, { revision: state.revision, ...data }));
    } catch (e) {
      onError(e.message);
    } finally {
      setBusy(false);
    }
  }
  async function proof(id, file) {
    if (!file) return;
    try {
      if (file.size > 65536) throw new Error("Proof exceeds 64 KiB");
      const value = JSON.parse(await file.text());
      await perform("recovery_verify", { id, proof: value });
    } catch (e) {
      onError(e.message);
    }
  }
  return (
    <details>
      <summary>Recovery copies</summary>
      <a href="/workspace/protection/recovery-policy" download>
        Download recovery policy
      </a>
      <div className="crawl-table-scroll">
        <table>
          <thead>
            <tr>
              {["ID", "Host", "Path", "Format", "Verification", "Proof"].map(
                (s) => (
                  <th key={s}>{s}</th>
                ),
              )}
            </tr>
          </thead>
          <tbody>
            {(state.recovery_copies || []).map((c) => (
              <tr key={c.id}>
                <td>{c.id}</td>
                <td>{c.host}</td>
                <td>{c.path}</td>
                <td>{c.format}</td>
                <td>
                  {c.removed
                    ? "Removed"
                    : c.verified_policy && c.verified_policy === digest
                      ? `Verified · ${c.verified_policy}`
                      : "Pending"}
                </td>
                <td>
                  <Field label={`Verification proof ${c.id}`}>
                    <input
                      disabled={busy}
                      type="file"
                      accept="application/json,.json"
                      onChange={(e) => proof(c.id, e.target.files?.[0])}
                    />
                  </Field>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          perform("recovery_register", { copy });
        }}
      >
        {[
          ["id", "Copy ID"],
          ["host", "Copy host"],
          ["path", "Copy path"],
          ["sha256", "Copy SHA256"],
        ].map(([key, label]) => (
          <Field key={key} label={label}>
            <input
              required
              disabled={busy}
              value={copy[key]}
              pattern={key === "sha256" ? "[a-f0-9]{64}" : undefined}
              onChange={(e) =>
                setCopy((c) => ({ ...c, [key]: e.target.value }))
              }
            />
          </Field>
        ))}
        <Field label="Copy format">
          <select
            disabled={busy}
            value={copy.format}
            onChange={(e) => setCopy((c) => ({ ...c, format: e.target.value }))}
          >
            {[
              "jsonl",
              "report-sqlite",
              "sqlite-gzip",
              "directory",
              "frontier",
              "tar",
            ].map((f) => (
              <option key={f}>{f}</option>
            ))}
          </select>
        </Field>
        <button disabled={busy} type="submit">
          Register recovery copy
        </button>
      </form>
    </details>
  );
}
