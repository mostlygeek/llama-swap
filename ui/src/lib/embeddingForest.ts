import { seededRandom, textTraits, themeScores, themeWeights } from "./embeddingArt";
import { THEME_PHRASES, type Theme } from "./embeddingSpecies";

export const TREE_COUNT = 32;
const TREE_TRAITS = 3;
export const LAND_RADIUS = 1.7;
export const LAKE = { x: 0.6, z: 0.75, radius: 0.5 };

export interface Tree {
  height: number;
  trunkRadius: number;
  /** Where the crown begins, as a fraction of the height. */
  crownStart: number;
  crownRadius: number;
  /** How far up the crown it is widest, from 0 (a cone) to 1 (an umbrella). */
  bulge: number;
  /** 1 for straight crown outlines, less for rounder ones. */
  softness: number;
  /** Steps in the outline, as on a spruce. */
  tiers: number;
  /** How much the leaves hang. Negative ones reach up. */
  droop: number;
  leafLength: number;
  leafWidth: number;
  /** Lightness of the bark. */
  bark: number;
  /** Share of its leaves the tree has, from 0 to 1. */
  foliage: number;
  snow: number;
  /** Leaf color in OKLab. */
  lightness: number;
  a: number;
  b: number;
}

export interface Land {
  spring: number;
  summer: number;
  autumn: number;
  winter: number;
  hills: number;
  lake: number;
  /** 0 at noon, 1 at nightfall. */
  dusk: number;
}

export interface Forest {
  land: Land;
  trees: Tree[];
}

const KIND_FIELDS = [
  "height", "trunkRadius", "crownStart", "crownRadius", "bulge", "softness", "tiers", "droop",
  "leafLength", "leafWidth", "bark", "evergreen",
] as const;

// Columns are in KIND_FIELDS order.
// prettier-ignore
const KINDS = {
  oak:     [1.00, 0.050, 0.28, 0.40, 0.45, 0.50, 0.0,  0.00, 0.11, 0.050, 0.38, 0],
  maple:   [0.95, 0.042, 0.25, 0.36, 0.40, 0.55, 0.0,  0.00, 0.12, 0.070, 0.36, 0],
  birch:   [1.15, 0.024, 0.30, 0.24, 0.45, 0.60, 0.0,  0.10, 0.09, 0.042, 0.88, 0],
  cherry:  [0.75, 0.045, 0.35, 0.42, 0.60, 0.50, 0.0,  0.12, 0.09, 0.055, 0.32, 0],
  willow:  [1.00, 0.055, 0.42, 0.42, 0.70, 0.40, 0.0,  0.75, 0.17, 0.028, 0.36, 0],
  poplar:  [1.40, 0.030, 0.12, 0.17, 0.35, 0.60, 0.0, -0.10, 0.09, 0.045, 0.50, 0],
  spruce:  [1.30, 0.030, 0.10, 0.32, 0.04, 1.00, 1.0,  0.15, 0.10, 0.028, 0.30, 1],
  pine:    [1.35, 0.035, 0.45, 0.30, 0.35, 0.80, 0.5,  0.05, 0.13, 0.026, 0.42, 1],
  cypress: [1.30, 0.025, 0.06, 0.13, 0.30, 0.70, 0.0, -0.15, 0.09, 0.028, 0.35, 1],
  acacia:  [0.85, 0.035, 0.68, 0.50, 0.55, 0.35, 0.0,  0.00, 0.08, 0.040, 0.40, 0],
  apple:   [0.65, 0.035, 0.30, 0.30, 0.50, 0.50, 0.0,  0.00, 0.09, 0.050, 0.38, 0],
};

type Season = "spring" | "summer" | "autumn" | "winter";

/** Tree kind, season, leaf color (OKLCH, hue in degrees), hills, lake and dusk. */
type Row = [keyof typeof KINDS, Season, [number, number, number], number, number, number];

// prettier-ignore
const FORESTS: Record<Theme, Row> = {
  "feelings and emotions":         ["maple",   "autumn", [0.56, 0.20,  27], 0.3, 0.5, 0.7],
  "family and relationships":      ["oak",     "autumn", [0.72, 0.15,  68], 0.2, 0.3, 0.2],
  "daily chores at home":          ["apple",   "spring", [0.80, 0.14, 122], 0.1, 0.1, 0.0],
  "school and learning":           ["birch",   "autumn", [0.84, 0.16,  95], 0.2, 0.2, 0.1],
  "animals and pets":              ["acacia",  "summer", [0.68, 0.12, 112], 0.1, 0.5, 0.5],
  "health and medicine":           ["birch",   "spring", [0.82, 0.13, 132], 0.2, 0.6, 0.0],
  "sports and games":              ["poplar",  "summer", [0.62, 0.16, 140], 0.1, 0.0, 0.1],
  "food and cooking":              ["apple",   "autumn", [0.68, 0.19,  48], 0.3, 0.1, 0.1],
  "machines and repair":           ["pine",    "autumn", [0.52, 0.11,  48], 0.5, 0.0, 0.5],
  "stories and fantasy":           ["willow",  "spring", [0.70, 0.15, 310], 0.6, 0.7, 0.9],
  "plants and nature":             ["oak",     "summer", [0.58, 0.15, 142], 0.5, 0.6, 0.0],
  "computer programming":          ["spruce",  "winter", [0.52, 0.08, 190], 0.6, 0.4, 1.0],
  "weather and seasons":           ["pine",    "winter", [0.58, 0.07, 215], 0.4, 0.8, 0.3],
  "science and mathematics":       ["cypress", "winter", [0.56, 0.08, 160], 0.3, 0.3, 0.2],
  "customer support and accounts": ["birch",   "winter", [0.85, 0.04,  80], 0.1, 0.3, 0.0],
  "music and art":                 ["cherry",  "spring", [0.82, 0.12, 355], 0.3, 0.6, 0.3],
  "money and business":            ["poplar",  "autumn", [0.84, 0.17,  92], 0.4, 0.1, 0.3],
  "history and war":               ["pine",    "winter", [0.42, 0.06, 130], 0.8, 0.0, 0.8],
  "politics and law":              ["oak",     "autumn", [0.47, 0.14,  18], 0.4, 0.1, 0.4],
  "travel and places":             ["acacia",  "summer", [0.72, 0.15, 122], 0.9, 0.8, 0.2],
  "physics and astronomy":         ["spruce",  "winter", [0.52, 0.12, 280], 0.9, 0.5, 1.0],
};

const ROWS = THEME_PHRASES.map((theme) => {
  const [kind, season, [lightness, chroma, degrees], hills, lake, dusk] = FORESTS[theme];
  const hue = (degrees * Math.PI) / 180;
  const shape = Object.fromEntries(KIND_FIELDS.map((field, i) => [field, KINDS[kind][i]])) as Record<
    (typeof KIND_FIELDS)[number],
    number
  >;
  return {
    tree: { ...shape, lightness, a: chroma * Math.cos(hue), b: chroma * Math.sin(hue) },
    land: {
      spring: Number(season === "spring"),
      summer: Number(season === "summer"),
      autumn: Number(season === "autumn"),
      winter: Number(season === "winter"),
      hills,
      lake,
      dusk,
    },
  };
});

function blend<T extends Record<string, number>>(rows: T[], weights: number[]): T {
  return Object.fromEntries(
    Object.keys(rows[0]).map((key) => [key, rows.reduce((sum, row, i) => sum + weights[i] * row[key], 0)])
  ) as T;
}

/** The forest of an embedding. The land follows its best themes, and every tree picks among them. */
export function embeddingForest(vector: number[], themes: number[][]): Forest {
  const scores = themeScores(vector, themes);
  const traits = textTraits(vector, TREE_COUNT * TREE_TRAITS);
  const random = seededRandom(32);
  const [landWeights] = themeWeights(scores, 1, 0);
  const land = blend(ROWS.map((row) => row.land), landWeights);
  const trees = themeWeights(scores, TREE_COUNT, 0.04).map((weights, i) => {
    const { evergreen, ...tree } = blend(ROWS.map((row) => row.tree), weights);
    const [height, spread, shade] = traits.slice(i * TREE_TRAITS);
    return {
      ...tree,
      height: tree.height * (0.75 + 0.4 * random() + 0.12 * height),
      crownRadius: tree.crownRadius * (0.85 + 0.2 * random() + 0.1 * spread),
      lightness: tree.lightness + 0.04 * shade,
      foliage: 1 - 0.95 * land.winter * (1 - evergreen),
      snow: land.winter,
    };
  });
  return { land, trees };
}

function bump(distance: number): number {
  return Math.exp(-distance * distance);
}

/** Height of the ground. */
export function landHeight(land: Pick<Land, "hills" | "lake">, x: number, z: number): number {
  const radius = Math.hypot(x, z) / LAND_RADIUS;
  const lake = bump(Math.hypot(x - LAKE.x, z - LAKE.z) / (LAKE.radius * 0.72));
  const rolling = 0.5 + 0.25 * Math.sin(x * 3.1 + 1) * Math.cos(z * 2.7) + 0.25 * Math.sin(x * 1.7 - z * 2.3);
  const peak = 1.5 * bump(Math.hypot(x + 0.45, z + 0.55) / 0.65);
  const edge = Math.max(0, 1 - Math.pow(radius, 4));
  return land.hills * 0.42 * (rolling + peak) * edge * (1 - Math.min(1, 1.3 * lake)) - land.lake * 0.22 * lake;
}

/** Where the trees stand: spread evenly, from the middle out, around the lake. */
export const TREE_PLACES: { x: number; z: number }[] = [];
for (let i = 0; TREE_PLACES.length < TREE_COUNT; i++) {
  const distance = 0.9 * LAND_RADIUS * Math.sqrt((i + 0.4) / (TREE_COUNT + 5));
  const x = distance * Math.cos(i * 2.39996);
  const z = distance * Math.sin(i * 2.39996);
  if (Math.hypot(x - LAKE.x, z - LAKE.z) > LAKE.radius + 0.02) TREE_PLACES.push({ x, z });
}
