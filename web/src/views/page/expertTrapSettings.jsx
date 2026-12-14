import React, { useState } from "react";
import { crawlAPI } from "./crawlApi";
import { TrapSettings } from "./trapSettings";
export function ExpertTrapSettings({
  pipeline,
  onApply,
  onError,
  onBusy,
  disabled,
}) {
  const [draft, setDraft] = useState({}),
    [busy, setBusy] = useState(false);
  let resources, document;
  try {
    document = JSON.parse(pipeline);
    resources =
      document.resources?.filter(
        (r) => r.type === "frontier_store" || r.type === "origin_frontier",
      ) || [];
  } catch {
    return null;
  }
  if (!resources.length) return null;
  return (
    <section>
      {resources.map((r) => (
        <div key={r.name}>
          <h3>{r.name}</h3>
          <TrapSettings
            survey={
              r.type === "origin_frontier" &&
              r.parameters?.strategy === "trap_survey"
            }
            value={
              draft[r.name] ??
              (r.type === "origin_frontier"
                ? document.config?.traps
                : r.parameters?.traps)
            }
            onChange={(v) => setDraft((old) => ({ ...old, [r.name]: v }))}
          />
        </div>
      ))}
      {Object.keys(draft).length > 0 && (
        <button
          type="button"
          disabled={disabled || busy}
          onClick={async () => {
            setBusy(true);
            onBusy?.(true);
            try {
              const result = await crawlAPI("patch_traps", {
                configuration_json: pipeline,
                settings: draft,
              });
              onApply(result.configuration_json);
              setDraft({});
            } catch (e) {
              onError(e.message);
            } finally {
              setBusy(false);
              onBusy?.(false);
            }
          }}
        >
          Apply trap settings
        </button>
      )}
    </section>
  );
}
