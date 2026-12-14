import React from "react";
import { Field } from "./crawlEditor";
export const trapDefaults = {
  enabled: true,
  automatic: true,
  site_window: 20,
  family_window: 100,
  similarity: 0.7,
  redundancy: 0.8,
  novelty: 0.05,
  minimum_samples: 5,
  minimum_links: 8,
  fresh_links: 0.5,
  cross_site_links: 0.5,
};
export const expandedTrapDefaults = {
  version: 1,
  enabled: true,
  url_expansion: true,
  content_variants: true,
  ancestry: true,
  navigation: true,
  distribution: true,
  window: 20,
  minimum_samples: 5,
  content_similarity: 0.95,
  redundancy: 0.9,
  maximum_novelty: 0.1,
  new_url_fraction: 0.5,
};
export const surveyDefaults = {
  pattern_budget: 20,
  site_budget: 40,
  family_budget: 100,
  family_sites: 20,
  exploration_percent: 30,
  no_new_evidence: 10,
};
export function TrapSettings({ value, onChange, survey = false }) {
  const settings = value || { ...trapDefaults, enabled: false };
  const set = (key, v) => onChange({ ...settings, [key]: v });
  const expanded =
    settings.expanded?.version === 1
      ? settings.expanded
      : { ...expandedTrapDefaults, enabled: false };
  const surveyValue = settings.survey?.pattern_budget
    ? settings.survey
    : surveyDefaults;
  const setExpanded = (key, v) => set("expanded", { ...expanded, [key]: v });
  return (
    <details>
      <summary>Trap detection</summary>
      <label className="crawl-check">
        <input
          type="checkbox"
          checked={settings.enabled}
          onChange={(e) => set("enabled", e.target.checked)}
        />
        Detect crawler traps
      </label>
      {settings.enabled && (
        <>
          <label className="crawl-check">
            <input
              type="checkbox"
              checked={settings.automatic}
              onChange={(e) => set("automatic", e.target.checked)}
            />
            Automatically exclude detected traps
          </label>
          <h3>Pattern detection</h3>
          <label className="crawl-check">
            <input
              type="checkbox"
              checked={expanded.enabled}
              onChange={(e) => setExpanded("enabled", e.target.checked)}
            />
            Expanded trap detection
          </label>
          {expanded.enabled && (
            <>
              {[
                ["URL expansion", "url_expansion"],
                ["Content-equivalent URL variants", "content_variants"],
                ["Repeated traversal ancestry", "ancestry"],
                ["Navigation cycles (observe only)", "navigation"],
                ["Distribution anomalies (observe only)", "distribution"],
              ].map(([label, key]) => (
                <label className="crawl-check" key={key}>
                  <input
                    type="checkbox"
                    checked={expanded[key]}
                    onChange={(e) => setExpanded(key, e.target.checked)}
                  />
                  {label}
                </label>
              ))}
              <div className="crawl-pair">
                {[
                  ["Pattern observation window", "window", 4, 100, 1],
                  [
                    "Samples per pattern confirmation window",
                    "minimum_samples",
                    2,
                    50,
                    1,
                  ],
                  [
                    "Pattern content similarity",
                    "content_similarity",
                    0.5,
                    1,
                    0.01,
                  ],
                  ["Pattern redundancy", "redundancy", 0.5, 1, 0.01],
                  ["Minimum new URL fraction", "new_url_fraction", 0, 1, 0.01],
                  [
                    "Maximum pattern discovery novelty",
                    "maximum_novelty",
                    0,
                    0.5,
                    0.01,
                  ],
                ].map(([label, key, min, max, step]) => (
                  <Field key={key} label={label}>
                    <input
                      required
                      type="number"
                      min={min}
                      max={max}
                      step={step}
                      value={expanded[key]}
                      onChange={(e) =>
                        setExpanded(
                          key,
                          e.target.value === "" ? "" : Number(e.target.value),
                        )
                      }
                    />
                  </Field>
                ))}
              </div>
            </>
          )}
          {survey && (
            <>
              <h3>Trap survey</h3>
              <div className="crawl-pair">
                {[
                  ["Probe deliveries per pattern", "pattern_budget", 1, 4096],
                  ["Probe deliveries per site", "site_budget", 1, 4096],
                  ["Probe deliveries per family", "family_budget", 1, 4096],
                  ["Sampled sites per family", "family_sites", 1, 256],
                  ["Exploration share (%)", "exploration_percent", 1, 99],
                  [
                    "Observations without new characterization",
                    "no_new_evidence",
                    1,
                    1000,
                  ],
                ].map(([label, key, min, max]) => (
                  <Field key={key} label={label}>
                    <input
                      required
                      type="number"
                      min={min}
                      max={max}
                      value={surveyValue[key]}
                      onChange={(e) =>
                        set("survey", {
                          ...surveyValue,
                          [key]:
                            e.target.value === "" ? "" : Number(e.target.value),
                        })
                      }
                    />
                  </Field>
                ))}
              </div>
            </>
          )}
          <h3>Cross-site detection</h3>
          <div className="crawl-pair">
            {[
              ["Site observation window", "site_window", 3, 200, 1],
              ["Family observation window", "family_window", 3, 1000, 1],
              ["Structure similarity", "similarity", 0.5, 1, 0.01],
              ["Link pattern redundancy", "redundancy", 0.5, 1, 0.01],
              ["Maximum discovery novelty", "novelty", 0, 0.5, 0.01],
              ["Minimum fresh-link fraction", "fresh_links", 0, 1, 0.01],
              [
                "Minimum cross-site link fraction",
                "cross_site_links",
                0,
                1,
                0.01,
              ],
              ["Samples per confirmation window", "minimum_samples", 2, 100, 1],
              ["Minimum links per page", "minimum_links", 2, 10000, 1],
            ].map(([label, key, min, max, step]) => (
              <Field key={key} label={label}>
                <input
                  required
                  type="number"
                  min={min}
                  max={max}
                  step={step}
                  value={settings[key]}
                  onChange={(e) =>
                    set(
                      key,
                      e.target.value === "" ? "" : Number(e.target.value),
                    )
                  }
                />
              </Field>
            ))}
          </div>
        </>
      )}
    </details>
  );
}
