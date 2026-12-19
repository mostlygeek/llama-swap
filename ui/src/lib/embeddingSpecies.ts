export interface Species {
  /** Radius of the open flower head. */
  size: number;
  /** Fractional while blending: the outermost petal is only partly grown. */
  petals: number;
  /** Angles between the flower's axis and its innermost and outermost petals, in radians. */
  innerAngle: number;
  openAngle: number;
  /** Size of the innermost petals relative to the outermost. */
  innerScale: number;
  /** Petal half-width relative to its length. */
  width: number;
  /** -1 for pointed petals, 1 for round ones. */
  roundness: number;
  curl: number;
  cup: number;
  ruffle: number;
  centerRadius: number;
  /** 0 for a golden center, 1 for a nearly black one. */
  centerDarkness: number;
  /**
   * OKLCH hue in degrees, from 250 (blue) through 360 (pink) to 460 (yellow).
   * Not wrapped, so blending two species never detours through green.
   */
  hue: number;
  /** Hue change in radians towards the petal tips. */
  tipHueShift: number;
  lightness: number;
  chroma: number;
}

const FIELDS = [
  "size", "petals", "innerAngle", "openAngle", "innerScale", "width", "roundness", "curl", "cup", "ruffle",
  "centerRadius", "centerDarkness", "hue", "tipHueShift", "lightness", "chroma",
] as const;

// Columns are in FIELDS order.
// prettier-ignore
const TABLE = {
  redRose:          [0.54, 30, 0.12, 1.15, 0.55, 0.50,  1.0,  0.3, 0.6, 0.03, 0.07, 0.0, 385,  0.0, 0.50, 0.210],
  blushRose:        [0.56, 34, 0.12, 1.20, 0.55, 0.50,  1.0,  0.3, 0.6, 0.04, 0.07, 0.0, 365,  0.2, 0.82, 0.080],
  pinkPeony:        [0.64, 48, 0.10, 1.25, 0.60, 0.42,  0.8, -0.1, 0.6, 0.14, 0.06, 0.0, 350,  0.1, 0.72, 0.150],
  whitePeony:       [0.62, 46, 0.10, 1.30, 0.60, 0.42,  0.8,  0.0, 0.5, 0.12, 0.07, 0.0, 440, -0.3, 0.93, 0.030],
  sunflower:        [0.66, 30, 1.15, 1.50, 0.85, 0.16, -0.7,  0.1, 0.3, 0.02, 0.32, 1.0, 445, -0.2, 0.83, 0.180],
  daisy:            [0.50, 24, 1.25, 1.50, 0.95, 0.15,  0.6,  0.1, 0.2, 0.01, 0.20, 0.0, 440,  0.0, 0.96, 0.015],
  coralGerbera:     [0.58, 38, 0.90, 1.50, 0.60, 0.13,  0.4,  0.1, 0.2, 0.01, 0.16, 0.6, 395,  0.2, 0.68, 0.200],
  orangeDahlia:     [0.62, 48, 0.15, 1.60, 0.40, 0.20, -0.4,  0.2, 0.9, 0.00, 0.06, 0.0, 410,  0.4, 0.68, 0.190],
  burgundyDahlia:   [0.62, 46, 0.15, 1.55, 0.40, 0.24, -0.3,  0.2, 0.8, 0.00, 0.06, 0.0, 372, -0.2, 0.42, 0.160],
  magentaDahlia:    [0.60, 44, 0.20, 1.60, 0.45, 0.17, -0.8,  0.4, 0.8, 0.00, 0.06, 0.0, 340,  0.3, 0.60, 0.230],
  pinkLotus:        [0.62, 18, 0.50, 1.20, 0.70, 0.34, -0.8, -0.5, 0.7, 0.00, 0.14, 0.0, 350,  0.3, 0.80, 0.120],
  cornflower:       [0.52, 26, 0.70, 1.40, 0.50, 0.22, -0.2,  0.3, 0.3, 0.20, 0.10, 0.5, 262,  0.3, 0.55, 0.200],
  blueDelphinium:   [0.54, 20, 0.40, 1.35, 0.60, 0.42,  0.9,  0.1, 0.1, 0.06, 0.08, 0.0, 255,  0.4, 0.72, 0.120],
  violetAnemone:    [0.56, 14, 1.00, 1.40, 0.90, 0.45,  0.7, -0.2, 0.3, 0.05, 0.15, 1.0, 300,  0.2, 0.50, 0.200],
  whiteAnemone:     [0.56, 14, 1.00, 1.40, 0.90, 0.45,  0.8, -0.2, 0.3, 0.04, 0.15, 1.0, 320,  0.0, 0.95, 0.012],
  lilacRanunculus:  [0.52, 48, 0.08, 1.10, 0.50, 0.50,  1.0, -0.3, 0.7, 0.02, 0.05, 0.0, 308,  0.1, 0.78, 0.110],
  yellowRanunculus: [0.52, 48, 0.08, 1.10, 0.50, 0.50,  1.0, -0.3, 0.7, 0.02, 0.05, 0.0, 450, -0.2, 0.87, 0.170],
  poppy:            [0.60, 13, 0.80, 1.25, 0.90, 0.60,  0.9, -0.3, 0.5, 0.16, 0.14, 1.0, 392,  0.1, 0.60, 0.240],
  carnation:        [0.54, 48, 0.20, 1.35, 0.60, 0.30,  0.5,  0.1, 0.2, 0.22, 0.05, 0.0, 355,  0.2, 0.66, 0.200],
  peachLily:        [0.68, 13, 0.50, 1.35, 0.90, 0.28, -0.9,  0.9, 0.5, 0.04, 0.08, 0.3, 420, -0.4, 0.80, 0.120],
  purpleIris:       [0.60, 15, 0.30, 1.60, 0.90, 0.40,  0.3,  1.0, 0.4, 0.12, 0.08, 0.0, 290,  0.5, 0.48, 0.190],
};

/**
 * What each species stands for. A text grows the species whose theme its
 * embedding is closest to, so texts about the same thing share flowers. The
 * forest uses the same themes, in the same order.
 */
export const THEMES = {
  redRose: "feelings and emotions",
  blushRose: "family and relationships",
  pinkPeony: "daily chores at home",
  whitePeony: "school and learning",
  sunflower: "animals and pets",
  daisy: "health and medicine",
  coralGerbera: "sports and games",
  orangeDahlia: "food and cooking",
  burgundyDahlia: "machines and repair",
  magentaDahlia: "stories and fantasy",
  pinkLotus: "plants and nature",
  cornflower: "computer programming",
  blueDelphinium: "weather and seasons",
  violetAnemone: "science and mathematics",
  whiteAnemone: "customer support and accounts",
  lilacRanunculus: "music and art",
  yellowRanunculus: "money and business",
  poppy: "history and war",
  carnation: "politics and law",
  peachLily: "travel and places",
  purpleIris: "physics and astronomy",
} as const satisfies Record<keyof typeof TABLE, string>;
export type Theme = (typeof THEMES)[keyof typeof THEMES];

const ROWS: number[][] = Object.values(TABLE);
export const THEME_PHRASES: Theme[] = (Object.keys(TABLE) as (keyof typeof TABLE)[]).map((species) => THEMES[species]);

/** The flower partway between species. Weights are in table order and sum to 1. */
export function blendSpecies(weights: number[]): Species {
  const blended = {} as Species;
  FIELDS.forEach((field, column) => {
    blended[field] = ROWS.reduce((sum, row, i) => sum + weights[i] * row[column], 0);
  });
  return blended;
}
