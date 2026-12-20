import { CurvePath, LineCurve3, QuadraticBezierCurve3, Vector3 } from "three";
import { seededRandom, textTraits, themeProjection, themeWeights } from "./embeddingArt";
import type { Land } from "./embeddingForest";
import { THEME_PHRASES, type Theme } from "./embeddingSpecies";

export const CITY_HALF_SIZE = 1.55;
export const STREET_EDGE = 1.51;
export const CAR_COUNT = 12;

// Local positions and a height multiplier within each block.
const parcels = [
  [
    [0.25, 0.27, 0.48],
    [0.73, 0.28, 0.75],
    [0.49, 0.73, 0.88],
  ],
  [
    [0.26, 0.27, 0.82],
    [0.73, 0.28, 1.05],
    [0.45, 0.73, 0.61],
  ],
  [
    [0.28, 0.3, 0.62],
    [0.68, 0.69, 0.56],
  ],
  [
    [0.27, 0.3, 0.82],
    [0.72, 0.27, 0.49],
    [0.48, 0.72, 0.78],
  ],
  [
    [0.28, 0.29, 1.12],
    [0.73, 0.3, 0.85],
    [0.51, 0.74, 0.98],
  ],
  [
    [0.27, 0.29, 0.74],
    [0.72, 0.28, 0.45],
    [0.52, 0.74, 0.58],
  ],
  [
    [0.28, 0.3, 0.37],
    [0.72, 0.68, 0.28],
  ],
  [], // The front block holds the public park.
  [
    [0.29, 0.3, 0.44],
    [0.72, 0.68, 0.29],
  ],
];
const heightMultipliers = parcels.flatMap((lots) => lots.map(([, , height]) => height));
export const BUILDING_COUNT = heightMultipliers.length;

export const MAX_BUILDING_WINDOWS = 64;

export const WEATHER_KINDS = ["clear", "rain", "snow", "fog"] as const;
export const TIME_KINDS = ["morning", "afternoon", "evening", "night"] as const;
export type WeatherKind = (typeof WEATHER_KINDS)[number];
export type TimeKind = (typeof TIME_KINDS)[number];
export type WeatherWeights = Record<WeatherKind, number>;
export type TimeWeights = Record<TimeKind, number>;

export interface Building {
  height: number;
  width: number;
  depth: number;
  windows: number;
  lightness: number;
  a: number;
  b: number;
}

export interface Car {
  /** Zero is a sedan and one is a truck; intermediate values are the morph. */
  truck: number;
  lightness: number;
  a: number;
  b: number;
}

export interface City {
  /** The flat, urban top of the same kind of floating island as the forest. */
  road: RoadShape;
  land: Land;
  weather: WeatherWeights;
  time: TimeWeights;
  buildings: Building[];
  cars: Car[];
}

const STREET_STYLES = {
  boulevard: { xShift: -0.65, zShift: -0.16, xSpacing: 0.92, zSpacing: 0.82 },
  hillside: { xShift: 0.57, zShift: 0.8, xSpacing: -0.75, zSpacing: 0.2 },
  waterfront: { xShift: 0.07, zShift: -0.82, xSpacing: 0.38, zSpacing: -0.78 },
  downtown: { xShift: 0.88, zShift: 0.27, xSpacing: -0.15, zSpacing: 0.51 },
  oldTown: { xShift: -0.88, zShift: 0.88, xSpacing: -0.6, zSpacing: -0.55 },
};

interface CityTheme {
  streets: keyof typeof STREET_STYLES;
  weather: WeatherKind;
  time: TimeKind;
  height: number;
  windows: number;
  /** OKLCH lightness, chroma and hue for the buildings. */
  color: [number, number, number];
  /** OKLCH lightness, chroma and hue, followed by the truck tendency. */
  car: [number, number, number, number];
}

// Each theme is a small city rather than a random projection. The weights are
// blended below, so a vector between two themes gets a city between them.
const CITY_THEMES = {
  "feelings and emotions": {
    streets: "hillside",
    weather: "clear",
    time: "afternoon",
    height: 0.72,
    windows: 28,
    color: [0.72, 0.13, 350],
    car: [0.68, 0.16, 350, 0.1],
  },
  "family and relationships": {
    streets: "waterfront",
    weather: "clear",
    time: "morning",
    height: 0.62,
    windows: 22,
    color: [0.78, 0.1, 65],
    car: [0.72, 0.12, 65, 0.15],
  },
  "daily chores at home": {
    streets: "oldTown",
    weather: "rain",
    time: "morning",
    height: 0.52,
    windows: 18,
    color: [0.7, 0.08, 105],
    car: [0.62, 0.08, 105, 0.25],
  },
  "school and learning": {
    streets: "boulevard",
    weather: "clear",
    time: "afternoon",
    height: 0.68,
    windows: 30,
    color: [0.8, 0.1, 95],
    car: [0.74, 0.1, 95, 0.1],
  },
  "animals and pets": {
    streets: "hillside",
    weather: "clear",
    time: "morning",
    height: 0.48,
    windows: 16,
    color: [0.68, 0.12, 120],
    car: [0.7, 0.12, 120, 0.2],
  },
  "health and medicine": {
    streets: "waterfront",
    weather: "fog",
    time: "morning",
    height: 0.58,
    windows: 24,
    color: [0.84, 0.06, 145],
    car: [0.78, 0.06, 145, 0.15],
  },
  "sports and games": {
    streets: "boulevard",
    weather: "clear",
    time: "afternoon",
    height: 0.55,
    windows: 20,
    color: [0.62, 0.16, 145],
    car: [0.58, 0.18, 145, 0.2],
  },
  "food and cooking": {
    streets: "oldTown",
    weather: "rain",
    time: "afternoon",
    height: 0.5,
    windows: 18,
    color: [0.7, 0.17, 45],
    car: [0.66, 0.16, 45, 0.25],
  },
  "machines and repair": {
    streets: "downtown",
    weather: "rain",
    time: "afternoon",
    height: 0.72,
    windows: 30,
    color: [0.52, 0.1, 55],
    car: [0.48, 0.08, 55, 0.85],
  },
  "stories and fantasy": {
    streets: "oldTown",
    weather: "fog",
    time: "evening",
    height: 0.9,
    windows: 38,
    color: [0.66, 0.14, 305],
    car: [0.56, 0.16, 305, 0.35],
  },
  "plants and nature": {
    streets: "waterfront",
    weather: "clear",
    time: "morning",
    height: 0.46,
    windows: 14,
    color: [0.6, 0.14, 140],
    car: [0.68, 0.1, 140, 0.15],
  },
  "computer programming": {
    streets: "downtown",
    weather: "fog",
    time: "night",
    height: 1.15,
    windows: 58,
    color: [0.5, 0.1, 255],
    car: [0.42, 0.1, 255, 0.55],
  },
  "weather and seasons": {
    streets: "hillside",
    weather: "snow",
    time: "afternoon",
    height: 0.75,
    windows: 32,
    color: [0.82, 0.04, 220],
    car: [0.76, 0.04, 220, 0.3],
  },
  "science and mathematics": {
    streets: "downtown",
    weather: "clear",
    time: "night",
    height: 1.0,
    windows: 48,
    color: [0.56, 0.09, 175],
    car: [0.5, 0.1, 175, 0.45],
  },
  "customer support and accounts": {
    streets: "boulevard",
    weather: "rain",
    time: "morning",
    height: 0.6,
    windows: 26,
    color: [0.82, 0.05, 85],
    car: [0.72, 0.06, 85, 0.2],
  },
  "music and art": {
    streets: "waterfront",
    weather: "clear",
    time: "evening",
    height: 0.82,
    windows: 36,
    color: [0.8, 0.12, 355],
    car: [0.7, 0.18, 355, 0.25],
  },
  "money and business": {
    streets: "boulevard",
    weather: "clear",
    time: "afternoon",
    height: 1.3,
    windows: 62,
    color: [0.76, 0.1, 90],
    car: [0.42, 0.06, 90, 0.75],
  },
  "history and war": {
    streets: "oldTown",
    weather: "fog",
    time: "evening",
    height: 0.88,
    windows: 34,
    color: [0.46, 0.07, 35],
    car: [0.38, 0.06, 35, 0.8],
  },
  "politics and law": {
    streets: "boulevard",
    weather: "clear",
    time: "afternoon",
    height: 1.05,
    windows: 46,
    color: [0.62, 0.1, 25],
    car: [0.46, 0.08, 25, 0.6],
  },
  "travel and places": {
    streets: "waterfront",
    weather: "clear",
    time: "morning",
    height: 0.66,
    windows: 24,
    color: [0.74, 0.12, 125],
    car: [0.68, 0.14, 125, 0.35],
  },
  "physics and astronomy": {
    streets: "hillside",
    weather: "clear",
    time: "night",
    height: 1.2,
    windows: 54,
    color: [0.52, 0.1, 285],
    car: [0.4, 0.1, 285, 0.5],
  },
} satisfies Record<Theme, CityTheme>;

function oneHot<T extends string>(values: readonly T[], selected: T): Record<T, number> {
  return Object.fromEntries(values.map((value) => [value, value === selected ? 1 : 0])) as Record<T, number>;
}

function color(lightness: number, chroma: number, degrees: number) {
  const hue = (degrees * Math.PI) / 180;
  return { lightness, a: chroma * Math.cos(hue), b: chroma * Math.sin(hue) };
}

const ROWS = THEME_PHRASES.map((theme) => {
  const row = CITY_THEMES[theme];
  return {
    road: STREET_STYLES[row.streets],
    weather: oneHot(WEATHER_KINDS, row.weather),
    time: oneHot(TIME_KINDS, row.time),
    building: {
      height: row.height,
      windows: row.windows,
      ...color(...row.color),
    },
    car: { truck: row.car[3], ...color(row.car[0], row.car[1], row.car[2]) },
  };
});

function blend<T extends Record<string, number>>(rows: T[], weights: number[]): T {
  return Object.fromEntries(
    Object.keys(rows[0]).map((key) => [key, rows.reduce((sum, row, i) => sum + weights[i] * row[key], 0)])
  ) as T;
}

/** Stable indices let towers and vehicles follow the changing street plan. */
export function embeddingCity(vector: number[], themes: number[][]): City {
  const { scores, direction } = themeProjection(vector, themes);
  const [atmosphereWeights] = themeWeights(
    scores.map((score) => score * 1.5),
    1,
    0
  );
  const weather = blend(
    ROWS.map((row) => row.weather),
    atmosphereWeights
  );
  const time = blend(
    ROWS.map((row) => row.time),
    atmosphereWeights
  );
  const land: Land = {
    spring: weather.fog,
    summer: weather.clear,
    autumn: weather.rain,
    winter: weather.snow,
    hills: 0,
    lake: 0,
    dusk: time.evening + time.night,
  };

  const [xShift, zShift, xSpacing, zSpacing, ...traits] = textTraits(direction, 4 + BUILDING_COUNT * 4 + CAR_COUNT * 3);
  // The theme sets the street style. Centered projections distinguish quotes within a theme.
  const streetStyle = blend(
    ROWS.map((row) => row.road),
    atmosphereWeights
  );
  const road = {
    xShift: 0.74 * streetStyle.xShift + 0.53 * xShift,
    zShift: 0.78 * streetStyle.zShift + 0.46 * zShift,
    xSpacing: 0.78 * streetStyle.xSpacing + 0.51 * xSpacing,
    zSpacing: 0.78 * streetStyle.zSpacing + 0.48 * zSpacing,
  };
  const random = seededRandom(73);
  const buildings = themeWeights(scores, BUILDING_COUNT, 0.04).map((weights, i) => {
    const style = blend(
      ROWS.map((row) => row.building),
      weights
    );
    const [height, windows, hue, shade] = traits.slice(i * 4, i * 4 + 4);
    return {
      ...style,
      height: Math.min(
        1.52,
        heightMultipliers[i] * (0.08 + 0.99 * style.height ** 1.4) * (0.75 + 0.48 * random() + 0.19 * height)
      ),
      width: 0.145 + style.height * 0.065 + 0.035 * random(),
      depth: 0.135 + style.height * 0.06 + 0.03 * random(),
      windows: Math.max(4, Math.min(MAX_BUILDING_WINDOWS, style.windows * (0.78 + 0.16 * random() + 0.16 * windows))),
      lightness: Math.max(0.35, Math.min(0.92, style.lightness + 0.04 * shade)),
      a: style.a + 0.012 * hue,
      b: style.b + 0.012 * hue,
    };
  });
  const cars = themeWeights(scores, CAR_COUNT, 0.04).map((weights, i) => {
    const style = blend(
      ROWS.map((row) => row.car),
      weights
    );
    const first = BUILDING_COUNT * 4 + i * 3;
    const [truck, hue, shade] = traits.slice(first, first + 3);
    return {
      truck: style.truck + 0.4 * truck > 0.5 ? 1 : 0,
      lightness: Math.max(0.3, Math.min(0.9, 0.46 + 0.4 * style.lightness + 0.15 * shade)),
      a: style.a + 0.14 * hue,
      b: style.b + 0.14 * shade,
    };
  });
  return { road, land, weather, time, buildings, cars };
}

export interface RoadShape {
  xShift: number;
  zShift: number;
  xSpacing: number;
  zSpacing: number;
}

function gridAxis(shift: number, spacing: number) {
  const offset = 0.21 * shift;
  const distance = 0.44 + 0.145 * spacing;
  return [-1.31, offset - distance, offset + distance, 1.31].map((center, i) => ({
    center,
    halfWidth: i === 0 || i === 3 ? 0.11 : 0.128 + (i === 1 ? 1 : -1) * spacing * 0.018,
  }));
}

function blockRoute(left: number, right: number, north: number, south: number) {
  const corners = [
    new Vector3(left, 0, north),
    new Vector3(right, 0, north),
    new Vector3(right, 0, south),
    new Vector3(left, 0, south),
  ];
  const radius = 0.145;
  const entries = corners.map((corner, i) =>
    corner.clone().lerp(corners[(i + 3) % 4], radius / corner.distanceTo(corners[(i + 3) % 4]))
  );
  const exits = corners.map((corner, i) =>
    corner.clone().lerp(corners[(i + 1) % 4], radius / corner.distanceTo(corners[(i + 1) % 4]))
  );
  const path = new CurvePath<Vector3>();
  corners.forEach((corner, i) => {
    path.add(new QuadraticBezierCurve3(entries[i], corner, exits[i]));
    path.add(new LineCurve3(exits[i], entries[(i + 1) % 4]));
  });
  return path;
}

export function streetPlan(shape: RoadShape) {
  const columns = gridAxis(shape.xShift, shape.xSpacing);
  const rows = gridAxis(shape.zShift, shape.zSpacing);
  const blocks = parcels.map((lots, i) => {
    const col = i % 3;
    const row = Math.floor(i / 3);
    return {
      left: columns[col].center + columns[col].halfWidth,
      right: columns[col + 1].center - columns[col + 1].halfWidth,
      north: rows[row].center + rows[row].halfWidth,
      south: rows[row + 1].center - rows[row + 1].halfWidth,
      lots,
    };
  });
  const lots = blocks.flatMap(({ left, right, north, south, lots }) =>
    lots.map(([u, v]) => {
      const x = left + (right - left) * u;
      const z = north + (south - north) * v;
      const center = new Vector3(x, 0.014, z);
      const spacing = Math.min(
        ...lots
          .filter(([otherU, otherV]) => u !== otherU || v !== otherV)
          .map(([otherU, otherV]) => Math.hypot((u - otherU) * (right - left), (v - otherV) * (south - north)) / 2)
      );
      return { center, radius: Math.min(spacing, x - left, right - x, z - north, south - z) - 0.01 };
    })
  );
  // Three cars circulate around each corner block, covering both street axes.
  const routes = [0, 2, 6, 8].map((block) => {
    const row = Math.floor(block / 3);
    const col = block % 3;
    return blockRoute(columns[col].center, columns[col + 1].center, rows[row].center, rows[row + 1].center);
  });
  return { columns, rows, blocks, lots, routes };
}
export type StreetPlan = ReturnType<typeof streetPlan>;

export function carPose(plan: StreetPlan, index: number, seconds: number) {
  const route = plan.routes[index % plan.routes.length];
  const progress = Math.floor(index / plan.routes.length) / (CAR_COUNT / plan.routes.length) + seconds / 13;
  const t = progress - Math.floor(progress);
  const point = route.getPoint(t);
  // CurvePath.getPoint already uses distance along the full road.
  const tangent = route.getTangent(t);
  return {
    x: point.x + tangent.z * 0.04,
    z: point.z - tangent.x * 0.04,
    rotation: Math.atan2(tangent.x, tangent.z),
  };
}
