const defaults = { interval: "30s", budget: "2s", max_files: 32 };
// Older guided snapshots serialize a newly added storage block as zero values.
// This is the same all-zero default accepted by the backend; edited partial
// values remain visible for validation.
export function reclamationSettings(value) {
  if (
    !value ||
    ((!value.interval || value.interval === "0s") &&
      (!value.budget || value.budget === "0s") &&
      !value.max_files)
  )
    return { ...defaults };
  return value;
}
