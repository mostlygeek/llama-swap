import { describe, expect, it } from "vitest";
import {
  BUILDING_COUNT,
  CAR_COUNT,
  CITY_HALF_SIZE,
  MAX_BUILDING_WINDOWS,
  streetPlan,
  carPose,
  embeddingCity,
} from "./embeddingCity";
import { mixFields } from "./embeddingStage";
import { THEME_PHRASES } from "./embeddingSpecies";
import { landIndices, landMesh } from "./embeddingTrees";

function wave(length: number, frequency: number): number[] {
  return Array.from({ length }, (_, i) => Math.sin((i + 1) * frequency));
}

const themes = THEME_PHRASES.map((_, i) => wave(768, 0.31 + i * 0.1));
const noise = wave(768, 2.77);
const near = (theme: string, amount: number) =>
  themes[THEME_PHRASES.findIndex((phrase) => phrase === theme)].map((value, i) => value + noise[i] * amount);

describe("embeddingCity", () => {
  it("follows the theme's weather and time of day", () => {
    const snowy = embeddingCity(near("weather and seasons", 0.5), themes);
    const night = embeddingCity(near("physics and astronomy", 0.5), themes);
    expect(snowy.weather.snow).toBeGreaterThan(0.9);
    expect(night.time.night).toBeGreaterThan(0.9);
  });

  it("varies buildings and cars while keeping their slots", () => {
    const city = embeddingCity(near("money and business", 0.5), themes);
    const other = embeddingCity(near("plants and nature", 0.5), themes);
    expect(city.buildings).toHaveLength(BUILDING_COUNT);
    expect(city.cars).toHaveLength(CAR_COUNT);
    expect(city.buildings.some((building, i) => Math.abs(building.height - other.buildings[i].height) > 0.1)).toBe(
      true
    );
    expect(city.buildings.some((building, i) => Math.abs(building.windows - other.buildings[i].windows) > 2)).toBe(
      true
    );
    expect(city.cars.some((car, i) => Math.abs(car.truck - other.cars[i].truck) > 0.1)).toBe(true);
  });

  it.each([0, 1, 4096])("gives a drawable city for vectors of %i values", (length) => {
    const sized = THEME_PHRASES.map((_, i) => wave(length, 0.31 + i * 0.1));
    for (const vector of [wave(length, 0.7), new Array(length).fill(0)]) {
      const city = embeddingCity(vector, sized);
      expect(city.buildings).toHaveLength(BUILDING_COUNT);
      expect(city.cars).toHaveLength(CAR_COUNT);
      expect(Object.values(city.weather).reduce((sum, value) => sum + value, 0)).toBeCloseTo(1, 6);
      expect(Object.values(city.time).reduce((sum, value) => sum + value, 0)).toBeCloseTo(1, 6);
      for (const building of city.buildings) {
        expect(building.height).toBeGreaterThan(0);
        expect(building.windows).toBeGreaterThanOrEqual(4);
        expect(building.windows).toBeLessThanOrEqual(MAX_BUILDING_WINDOWS);
        expect(Object.values(building).every(Number.isFinite)).toBe(true);
      }
      for (const car of city.cars) {
        expect(car.truck).toBeGreaterThanOrEqual(0);
        expect(car.truck).toBeLessThanOrEqual(1);
        expect(Object.values(car).every(Number.isFinite)).toBe(true);
      }
      const { position, color } = landMesh(city.land);
      expect(position.every((value) => Number.isFinite(value) && Math.abs(value) < 3)).toBe(true);
      expect(color.every((value) => value >= 0 && value <= 1)).toBe(true);
      expect(landIndices().every((index) => index < position.length / 3)).toBe(true);
    }
  });
});

describe("streetPlan", () => {
  it("moves intersections and changes block sizes for different embeddings", () => {
    const common = wave(768, 2.77);
    const biased = themes.map((vector) => vector.map((value, i) => value + 4 * common[i]));
    const grid = (theme: string) => {
      const i = THEME_PHRASES.findIndex((phrase) => phrase === theme);
      return streetPlan(embeddingCity(biased[i], biased).road);
    };
    const business = grid("money and business");
    const nature = grid("plants and nature");
    expect(grid("money and business").columns).toEqual(business.columns);
    const shifts = business.columns.map((street, i) => Math.abs(street.center - nature.columns[i].center));
    shifts.push(...business.rows.map((street, i) => Math.abs(street.center - nature.rows[i].center)));
    expect(Math.max(...shifts)).toBeGreaterThan(0.15);
  });

  it("keeps lots inside city blocks and clear of streets during morphs", () => {
    const shapes = themes.map((vector) => embeddingCity(vector, themes).road);
    shapes.forEach((shape, index) => {
      for (const t of [0, 0.25, 0.5, 0.75]) {
        const plan = streetPlan(mixFields(shape, shapes[(index + 1) % shapes.length], t));
        expect(plan.lots).toHaveLength(BUILDING_COUNT);
        for (const { center, radius } of plan.lots) {
          expect(Math.max(Math.abs(center.x), Math.abs(center.z)) + radius).toBeLessThan(CITY_HALF_SIZE);
          expect(radius).toBeGreaterThan(0.025);
          for (const street of plan.columns) {
            expect(Math.abs(center.x - street.center)).toBeGreaterThan(street.halfWidth + radius);
          }
          for (const street of plan.rows) {
            expect(Math.abs(center.z - street.center)).toBeGreaterThan(street.halfWidth + radius);
          }
        }
      }
    });
  });
});

describe("carPose", () => {
  it("keeps turning traffic on the grid and repeats after a lap", () => {
    const plan = streetPlan(embeddingCity(themes[0], themes).road);
    for (let i = 0; i < CAR_COUNT; i++) {
      const start = carPose(plan, i, 0);
      const lap = carPose(plan, i, 13);
      expect(lap.x).toBeCloseTo(start.x);
      expect(lap.z).toBeCloseTo(start.z);
      for (let step = 0; step < 100; step++) {
        const pose = carPose(plan, i, (13 * step) / 100);
        const onStreet =
          plan.columns.some((street) => Math.abs(pose.x - street.center) < street.halfWidth) ||
          plan.rows.some((street) => Math.abs(pose.z - street.center) < street.halfWidth);
        expect(onStreet).toBe(true);
        expect(Math.max(Math.abs(pose.x), Math.abs(pose.z))).toBeLessThan(CITY_HALF_SIZE);
      }
    }
  });
});
