/** Columns for a near-square grid, preferring a width that leaves no partial last row. */
export function matrixColumns(length: number): number {
  const root = Math.ceil(Math.sqrt(length));
  for (let columns = root; columns <= root * 2; columns++) {
    if (length % columns === 0) return columns;
  }
  return Math.max(1, root);
}

/**
 * Maps values to -1..1 for coloring. Full color is 2.5 times the RMS rather
 * than the maximum, because embedding models often have a few huge dimensions
 * that would wash out all the others.
 */
export function matrixIntensities(vector: number[]): number[] {
  const limit = 2.5 * Math.sqrt(vector.reduce((sum, value) => sum + value * value, 0) / vector.length) || 1;
  return vector.map((value) => Math.max(-1, Math.min(1, value / limit)));
}

export function formatEmbeddingValue(value: number): string {
  if (value === 0) return "0";
  // Too small for four decimals to show anything. Exponents stay short enough
  // to fit the numbers grid.
  return Math.abs(value) < 0.0001 ? value.toExponential(2) : value.toFixed(4);
}
