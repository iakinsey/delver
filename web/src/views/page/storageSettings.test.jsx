import { expect, it } from "vitest";
import { reclamationSettings } from "./storageSettings";
it("resolves omitted and historical zero storage blocks without masking edits", () => {
  for (const value of [
    undefined,
    {},
    { interval: "0s", budget: "0s", max_files: 0 },
  ])
    expect(reclamationSettings(value)).toEqual({
      interval: "30s",
      budget: "2s",
      max_files: 32,
    });
  const edited = { interval: "", budget: "2s", max_files: 0 };
  expect(reclamationSettings(edited)).toEqual(edited);
});
