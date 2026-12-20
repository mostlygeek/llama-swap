import { describe, expect, it } from "vitest";
import { embeddingForest, LAKE, landHeight, TREE_COUNT, TREE_PLACES } from "./embeddingForest";
import { THEME_PHRASES } from "./embeddingSpecies";
import { landIndices, landMesh, treeIndices, treeState } from "./embeddingTrees";

function wave(length: number, frequency: number): number[] {
  return Array.from({ length }, (_, i) => Math.sin((i + 1) * frequency));
}

const themes = THEME_PHRASES.map((_, i) => wave(768, 0.31 + i * 0.1));
const noise = wave(768, 2.77);
const near = (theme: string, amount: number) =>
  themes[THEME_PHRASES.findIndex((phrase) => phrase === theme)].map((value, i) => value + noise[i] * amount);

describe("embeddingForest", () => {
  it("follows the theme's season and gives similar vectors similar forests", () => {
    const forest = embeddingForest(near("music and art", 0.5), themes);
    const similar = embeddingForest(near("music and art", 0.7), themes);
    const other = embeddingForest(near("physics and astronomy", 0.5), themes);
    expect(forest.land.spring).toBeGreaterThan(0.9);
    expect(other.land.winter).toBeGreaterThan(0.9);
    const apart = (a: typeof forest, b: typeof forest) =>
      a.trees.reduce((sum, tree, i) => sum + Math.abs(tree.height - b.trees[i].height), 0);
    expect(apart(forest, similar)).toBeLessThan(apart(forest, other) / 3);
  });

  it("bares only the trees that shed leaves in winter", () => {
    const bare = embeddingForest(near("customer support and accounts", 0.3), themes);
    const evergreen = embeddingForest(near("physics and astronomy", 0.3), themes);
    const foliage = ({ trees }: typeof bare) => trees.reduce((sum, tree) => sum + tree.foliage, 0) / trees.length;
    expect(foliage(bare)).toBeLessThan(0.2);
    expect(foliage(evergreen)).toBeGreaterThan(0.9);
  });

  it.each([0, 1, 4096])("gives a drawable forest for vectors of %i values", (length) => {
    const sized = THEME_PHRASES.map((_, i) => wave(length, 0.31 + i * 0.1));
    for (const vector of [wave(length, 0.7), new Array(length).fill(0)]) {
      const { land, trees } = embeddingForest(vector, sized);
      expect(trees).toHaveLength(TREE_COUNT);
      const states = [
        { ...treeState(trees[0], 1), indices: treeIndices() },
        { ...landMesh(land), indices: landIndices() },
      ];
      for (const { position, color, indices } of states) {
        expect(position.every((value) => Math.abs(value) < 3)).toBe(true);
        expect(color.every((value) => value >= 0 && value <= 1)).toBe(true);
        expect(indices.every((index) => index < position.length / 3)).toBe(true);
      }
    }
  });
});

describe("landHeight", () => {
  it("keeps trees out of the water", () => {
    const land = { hills: 0.5, lake: 1 };
    expect(landHeight(land, LAKE.x, LAKE.z)).toBeLessThan(-0.15);
    for (const { x, z } of TREE_PLACES) expect(landHeight(land, x, z)).toBeGreaterThan(-0.045);
  });
});
