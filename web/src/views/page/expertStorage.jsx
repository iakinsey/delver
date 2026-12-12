import { reclamationSettings } from "./storageSettings";
import React, { useState } from "react";
import { crawlAPI } from "./crawlApi";
import { Field } from "./crawlEditor";
export function ExpertStorage({
  pipeline,
  onApply,
  onError,
  disabled,
  onBusy,
}) {
  const [draft, setDraft] = useState({ reclamation: {}, history: {} }),
    [busy, setBusy] = useState(false);
  let document;
  try {
    document = JSON.parse(pipeline);
  } catch {
    return null;
  }
  const resources = (document.resources || []).filter(
      (r) => r.type === "frontier_store" || r.type === "origin_backlog",
    ),
    writers = (document.workers || []).filter(
      (r) => r.type === "jsonl_sink" || r.type === "frontier_next_processor",
    ),
    sinks = writers.filter(
      (r) =>
        r.type === "frontier_next_processor" ||
        !writers.some(
          (other) =>
            other.type === "frontier_next_processor" &&
            other.parameters?.path === r.parameters?.path,
        ),
    );
  function edit(kind, r, field, value) {
    setDraft((d) => ({
      ...d,
      [kind]: {
        ...d[kind],
        [r.name]: {
          ...(kind === "reclamation"
            ? { interval: "30s", budget: "2s", max_files: 32 }
            : { enabled: false, segment_bytes: 8388608 }),
          ...(kind === "reclamation"
            ? reclamationSettings(r.parameters?.reclamation)
            : {
                ...r.parameters?.history,
                segment_bytes: r.parameters?.history?.segment_bytes || 8388608,
              }),
          ...d[kind][r.name],
          [field]: value,
        },
      },
    }));
  }
  async function apply() {
    setBusy(true);
    onBusy?.(true);
    onError("");
    try {
      const result = await crawlAPI("patch_storage", {
        configuration_json: pipeline,
        ...draft,
      });
      onApply(result.configuration_json);
      setDraft({ reclamation: {}, history: {} });
    } catch (e) {
      onError(e.message);
    } finally {
      setBusy(false);
      onBusy?.(false);
    }
  }
  return (
    <fieldset disabled={disabled || busy}>
      <legend>Storage</legend>
      <label>
        <input
          type="checkbox"
          checked={
            draft.retain_text_content ??
            document.config?.retain_text_content ??
            false
          }
          onChange={(e) =>
            setDraft((d) => ({ ...d, retain_text_content: e.target.checked }))
          }
        />
        Retain text content and n-grams
      </label>
      {resources.map((r) => (
        <section key={r.name}>
          <h4>{r.name}</h4>
          {[
            ["interval", "Reclamation interval", "30s"],
            ["budget", "Reclamation work budget", "2s"],
            ["max_files", "Reclamation files per pass", 32],
          ].map(([key, label, fallback]) => (
            <Field key={key} label={`${label}: ${r.name}`}>
              <input
                required
                type={key === "max_files" ? "number" : "text"}
                min={key === "max_files" ? 1 : undefined}
                max={key === "max_files" ? 128 : undefined}
                value={
                  draft.reclamation[r.name]?.[key] ??
                  reclamationSettings(r.parameters?.reclamation)?.[key] ??
                  fallback
                }
                onChange={(e) =>
                  edit(
                    "reclamation",
                    r,
                    key,
                    key === "max_files"
                      ? Number(e.target.value)
                      : e.target.value,
                  )
                }
              />
            </Field>
          ))}
        </section>
      ))}
      {sinks.map((r) => (
        <section key={r.name}>
          <label>
            <input
              type="checkbox"
              checked={
                draft.history[r.name]?.enabled ??
                r.parameters?.history?.enabled ??
                false
              }
              onChange={(e) => edit("history", r, "enabled", e.target.checked)}
            />
            Compress closed history segments: {r.name}
          </label>
          <Field label={`History segment size (MiB): ${r.name}`}>
            <input
              type="number"
              step="any"
              required
              min="1"
              max="64"
              value={
                (draft.history[r.name]?.segment_bytes ??
                  (r.parameters?.history?.segment_bytes || 8388608)) / 1048576
              }
              onChange={(e) =>
                edit(
                  "history",
                  r,
                  "segment_bytes",
                  Number(e.target.value) * 1048576,
                )
              }
            />
          </Field>
        </section>
      ))}
      <button
        type="button"
        disabled={
          busy ||
          (draft.retain_text_content === undefined &&
            !Object.keys(draft.history).length &&
            !Object.keys(draft.reclamation).length)
        }
        onClick={apply}
      >
        Apply storage settings
      </button>
    </fieldset>
  );
}
