import React from "react";
import { words } from "./crawlApi";
export function RunHistory({ runs, onView, onReport }) {
  return (
    <section className="crawl-panel">
      <h2>Run history</h2>
      <ul>
        {[...runs].reverse().map((r) => (
          <li key={r.id}>
            {new Date(r.created * 1000).toLocaleString()} · version {r.version}{" "}
            · {words(r.state)}
            {r.continued > 0 ? ` · continued ${r.continued} time(s)` : ""}{" "}
            <button onClick={() => onView(r.id)}>View</button>
            {onReport && <button onClick={() => onReport(r.id)}>Search</button>}
            <details>
              <summary>Configuration</summary>
              <pre>
                {JSON.stringify(
                  r.configuration_snapshot || {
                    definition: r.definition,
                    pipeline: r.expert,
                  },
                  null,
                  2,
                )}
              </pre>
              <p>
                {r.expert
                  ? "Custom pipeline"
                  : `${words(r.definition.strategy)}; ${words(r.definition.scope)}; ${r.definition.termination.when_drained ? "drain" : "revisit interval: " + r.definition.revisit}`}
              </p>
            </details>
          </li>
        ))}
      </ul>
    </section>
  );
}
