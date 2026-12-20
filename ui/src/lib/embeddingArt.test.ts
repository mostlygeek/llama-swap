import { describe, expect, it } from "vitest";
import { bouquetFlowers, FLOWER_COUNT, oklchToLinearRgb, themeWeights } from "./embeddingArt";
import { THEME_PHRASES } from "./embeddingSpecies";
import { petalColors, petalIndices, petalPositions } from "./embeddingPetals";

function wave(length: number, frequency: number): number[] {
  return Array.from({ length }, (_, i) => Math.sin((i + 1) * frequency));
}

function distance(a: number[], b: number[]): number {
  return Math.hypot(...a.map((value, i) => value - b[i]));
}

const themes = THEME_PHRASES.map((_, i) => wave(768, 0.31 + i * 0.1));

describe("bouquetFlowers", () => {
  it("depends only on the vector's direction", () => {
    const vector = wave(768, 1.3);
    const scaled = bouquetFlowers(vector.map((value) => value * 40), themes);
    bouquetFlowers(vector, themes).forEach((flower, i) => expect(flower.hue).toBeCloseTo(scaled[i].hue, 6));
  });

  it("grows similar flowers for similar vectors", () => {
    const noise = wave(768, 2.77);
    const near = (theme: number[], amount: number) => theme.map((value, i) => value + noise[i] * amount);
    const vector = near(themes[3], 0.5);
    const similar = near(themes[3], 0.7);
    const other = near(themes[10], 0.5);
    for (const key of ["petals", "hue", "width"] as const) {
      const pick = (v: number[]) => bouquetFlowers(v, themes).map((flower) => flower[key]);
      expect(distance(pick(vector), pick(similar))).toBeLessThan(distance(pick(vector), pick(other)) / 3);
    }
  });

  it("rejects themes from a model with other dimensions", () => {
    expect(() => bouquetFlowers([1, 2, 3], themes)).toThrow("dimensions");
  });

  it.each([0, 1, 4096])("gives drawable flowers for vectors of %i values", (length) => {
    const sized = THEME_PHRASES.map((_, i) => wave(length, 0.31 + i * 0.1));
    for (const vector of [wave(length, 0.7), new Array(length).fill(0)]) {
      const flowers = bouquetFlowers(vector, sized);
      expect(flowers).toHaveLength(FLOWER_COUNT);
      for (const flower of flowers) {
        const positions = petalPositions(flower, 1);
        expect(positions.every((value) => Math.abs(value) < 2)).toBe(true);
        expect(petalColors(flower.petals, flower)).toHaveLength(positions.length);
        expect(petalIndices().every((index) => index < positions.length / 3)).toBe(true);
      }
    }
  });
});

describe("themeWeights", () => {
  it("changes gradually where two species tie", () => {
    const weights = (lead: number) => themeWeights([lead, 0, -1, -1]).map(([first]) => first);
    const before = weights(0);
    weights(0.0001).forEach((weight, i) => expect(Math.abs(weight - before[i])).toBeLessThan(0.01));
    weights(1).forEach((weight) => expect(weight).toBeGreaterThan(0.99));
  });
});

describe("petalPositions", () => {
  it("adds a petal without a jump", () => {
    const flower = bouquetFlowers(wave(768, 1.3), themes)[0];
    const before = petalPositions({ ...flower, petals: 20 }, 1);
    const after = petalPositions({ ...flower, petals: 20.001 }, 1);
    const moved = before.map((value, i) => Math.abs(value - after[i]));
    expect(Math.max(...moved)).toBeLessThan(0.01);
  });
});

describe("oklchToLinearRgb", () => {
  it("maps white and stays in gamut", () => {
    for (const channel of oklchToLinearRgb(1, 0, 0)) expect(channel).toBeCloseTo(1, 3);
    for (const channel of oklchToLinearRgb(0.7, 0.4, 2)) {
      expect(channel).toBeGreaterThanOrEqual(0);
      expect(channel).toBeLessThanOrEqual(1);
    }
  });
});
