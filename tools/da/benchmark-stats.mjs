export function median(values) {
  const sorted = values.toSorted((a, b) => a - b);
  const mid = Math.floor(sorted.length / 2);
  return sorted.length % 2 ? sorted[mid] : (sorted[mid - 1] + sorted[mid]) / 2;
}

// The archived reports round binary measurements to nearest, ties to even.
// Supply extra decimal places so Intl doesn't round the shortest decimal first.
export function decimal(
  value,
  minimumFractionDigits,
  maximumFractionDigits = minimumFractionDigits,
) {
  return new Intl.NumberFormat("en-US", {
    useGrouping: false,
    minimumFractionDigits,
    maximumFractionDigits,
    roundingMode: "halfEven",
  }).format(value.toPrecision(20));
}
