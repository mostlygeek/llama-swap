import { blendSpecies, type Species } from "./embeddingSpecies";

/**
 * Turns an embedding into the description of a flower bouquet.
 *
 * Every species stands for a theme. The embedding is compared with the same
 * model's embeddings of those themes, and each flower grows the species that
 * fits best. Comparing with meaningful directions keeps related texts together
 * far better than random projections of the vector do.
 */

export const FLOWER_COUNT = 12;
const FLOWER_TRAITS = 4;
// How decisively the best species wins. Finite, so that a tie between two
// species gives a hybrid instead of a jump from one to the other.
const DECISIVENESS = 30;
// How much each flower leans towards species of its own. Without it, all the
// flowers in a bouquet would be the same.
const VARIETY = 0.05;

export type Flower = Species;

export function seededRandom(seed: number): () => number {
  return () => {
    seed = (seed + 0x6d2b79f5) | 0;
    let t = Math.imul(seed ^ (seed >>> 15), 1 | seed);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function normalize(vector: number[]): number[] {
  const norm = Math.hypot(...vector) || 1;
  return vector.map((value) => value / norm);
}

function dot(a: number[], b: number[]): number {
  return a.reduce((sum, value, i) => sum + value * b[i], 0);
}

/**
 * The direction of the text from the average theme and its similarity to each
 * theme. Centering removes a component common to the model's embeddings.
 */
export function themeProjection(vector: number[], themes: number[][]) {
  if (themes.some((theme) => theme.length !== vector.length)) {
    throw new Error("The themes were embedded with a different number of dimensions");
  }
  const units = themes.map(normalize);
  const average = vector.map((_, i) => units.reduce((sum, unit) => sum + unit[i], 0) / units.length);
  const centered = (unit: number[]) => normalize(unit.map((value, i) => value - average[i]));
  const text = centered(normalize(vector));
  return { scores: units.map((unit) => dot(centered(unit), text)), direction: text };
}

export function themeScores(vector: number[], themes: number[][]): number[] {
  return themeProjection(vector, themes).scores;
}

/**
 * How much of each theme goes into each of the parts. Every part leans towards
 * themes of its own, by as much as the variety says.
 */
export function themeWeights(scores: number[], parts = FLOWER_COUNT, variety = VARIETY): number[][] {
  const random = seededRandom(995);
  return Array.from({ length: parts }, () => {
    const leaning = scores.map((score) => score - variety * Math.log(-Math.log(0.0005 + 0.999 * random())));
    const best = Math.max(...leaning);
    const weights = leaning.map((value) => Math.exp(DECISIVENESS * (value - best)));
    const total = weights.reduce((sum, weight) => sum + weight, 0);
    return weights.map((weight) => weight / total);
  });
}

/** Values in [-1, 1] that are unique to the text, for small differences between parts. */
export function textTraits(vector: number[], count: number): number[] {
  const unit = normalize(vector);
  const random = seededRandom(1511);
  return Array.from({ length: count }, () =>
    Math.sin(unit.reduce((sum, value) => sum + (random() < 0.5 ? value : -value), 0))
  );
}

/**
 * The bouquet's flowers, from the middle outwards. Themes are the embeddings
 * of THEME_PHRASES by the model that made the vector.
 */
export function bouquetFlowers(vector: number[], themes: number[][]): Flower[] {
  const traits = textTraits(vector, FLOWER_COUNT * FLOWER_TRAITS);
  return themeWeights(themeScores(vector, themes)).map((weights, i) => {
    const species = blendSpecies(weights);
    const [size, openness, hue, lightness] = traits.slice(i * FLOWER_TRAITS);
    return {
      ...species,
      size: species.size * (1 + 0.1 * size),
      openAngle: species.openAngle + 0.12 * openness,
      hue: species.hue + 9 * hue,
      lightness: species.lightness + 0.03 * lightness,
    };
  });
}

/** OKLCH keeps brightness even across hues, so no embedding gets a murky palette. */
export function oklchToLinearRgb(lightness: number, chroma: number, hue: number): [number, number, number] {
  return oklabToLinearRgb(lightness, chroma * Math.cos(hue), chroma * Math.sin(hue));
}

/** OKLab has no hue angle, so colors can be blended field by field. */
export function oklabToLinearRgb(lightness: number, a: number, b: number): [number, number, number] {
  const l = (lightness + 0.3963377774 * a + 0.2158037573 * b) ** 3;
  const m = (lightness - 0.1055613458 * a - 0.0638541728 * b) ** 3;
  const s = (lightness - 0.0894841775 * a - 1.291485548 * b) ** 3;
  const clamp = (value: number) => Math.max(0, Math.min(1, value));
  return [
    clamp(4.0767416621 * l - 3.3077115913 * m + 0.2309699292 * s),
    clamp(-1.2684380046 * l + 2.6097574011 * m - 0.3413193965 * s),
    clamp(-0.0041960863 * l - 0.7034186147 * m + 1.707614701 * s),
  ];
}
