import { describe, expect, it } from "vitest";
import { formatEmbeddingValue, matrixColumns, matrixIntensities } from "./embeddingMatrix";

describe("matrixColumns", () => {
  it.each([
    [0, 1],
    [1, 1],
    [384, 24],
    [768, 32],
    [1024, 32],
    [1536, 48],
    [4096, 64],
    [101, 11],
  ])("lays out %i values in %i columns", (length, columns) => {
    expect(matrixColumns(length)).toBe(columns);
  });
});

describe("matrixIntensities", () => {
  it("keeps signs and clamps outliers", () => {
    const intensities = matrixIntensities([...Array(99).fill(-1), 1000]);
    expect(intensities[0]).toBeLessThan(0);
    expect(intensities[99]).toBe(1);
  });

  it("handles a zero vector", () => {
    expect(matrixIntensities([0, 0])).toEqual([0, 0]);
  });
});

describe("formatEmbeddingValue", () => {
  it.each([
    [0, "0"],
    [-0.03561, "-0.0356"],
    [-0.0000206, "-2.06e-5"],
  ])("formats %f as %s", (value, text) => {
    expect(formatEmbeddingValue(value)).toBe(text);
  });
});
