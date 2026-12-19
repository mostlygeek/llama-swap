import { oklchToLinearRgb, type Flower } from "./embeddingArt";

const ROWS = 12;
const COLUMNS = 8;
/**
 * Every flower has this many petals, the surplus folded away to nothing. With
 * the same mesh for all of them, any flower can morph into any other.
 */
export const PETAL_SLOTS = 48;
// Each petal turns by the golden angle from the last, as in real flowers. It
// also lets a petal be added without moving any of the others.
export const GOLDEN_ANGLE = Math.PI * (3 - Math.sqrt(5));

export type PetalShape = Pick<
  Flower,
  "petals" | "innerAngle" | "openAngle" | "innerScale" | "width" | "roundness" | "curl" | "cup" | "ruffle" | "centerRadius"
>;

/** Vertex positions of a whorl of petals around +y. Openness runs 0 (bud) to 1 (full bloom). */
export function petalPositions(shape: PetalShape, openness: number): Float32Array {
  const positions = new Float32Array(PETAL_SLOTS * (ROWS + 1) * (COLUMNS + 1) * 3);
  const tipPower = 0.75 - 0.25 * shape.roundness;
  const fullness = 3.5 + 2 * shape.roundness;
  let offset = 0;

  for (let petal = 0; petal < PETAL_SLOTS; petal++) {
    // 0 for the innermost petal, 1 for the outermost.
    const age = Math.min(1, (petal + 0.5) / shape.petals);
    const grown = Math.max(0, Math.min(1, shape.petals - petal));
    const length = grown * (shape.innerScale + (1 - shape.innerScale) * Math.pow(age, 0.7));
    const turn = petal * GOLDEN_ANGLE;
    const cos = Math.cos(turn);
    const sin = Math.sin(turn);
    const angle = (shape.innerAngle + (shape.openAngle - shape.innerAngle) * Math.pow(age, 0.8)) * (0.18 + 0.82 * openness);
    // Young petals still fold over the center while old ones roll back.
    const bend = (-1.1 * (1 - age) * Math.max(0, 1 - shape.innerAngle) + shape.curl * age) * openness - 0.5 * (1 - openness);

    let radius = shape.centerRadius * (0.35 + 0.65 * age);
    let height = 0;
    for (let row = 0; row <= ROWS; row++) {
      const along = row / ROWS;
      const direction = angle + bend * (along - 0.35);
      if (row > 0) {
        radius += (Math.sin(direction) * length) / ROWS;
        height += (Math.cos(direction) * length) / ROWS;
      }
      const halfWidth =
        shape.width * length * 1.25 * Math.pow(along + 0.05, 0.75) *
        Math.pow(Math.max(0, 1 - Math.pow(along, fullness)), tipPower);
      for (let column = 0; column <= COLUMNS; column++) {
        const across = (column / COLUMNS) * 2 - 1;
        const wave = Math.sin(across * 5 + petal * 2.4) * Math.abs(across) * along * along;
        const lift = shape.cup * across * across * halfWidth + shape.ruffle * length * wave;
        const outward = radius - Math.cos(direction) * lift;
        const sideways = across * halfWidth;
        positions[offset++] = outward * cos - sideways * sin;
        positions[offset++] = height + Math.sin(direction) * lift;
        positions[offset++] = outward * sin + sideways * cos;
      }
    }
  }
  return positions;
}

/** Triangles matching petalPositions. */
export function petalIndices(): Uint32Array {
  const indices = new Uint32Array(PETAL_SLOTS * ROWS * COLUMNS * 6);
  const stride = COLUMNS + 1;
  let offset = 0;
  for (let petal = 0; petal < PETAL_SLOTS; petal++) {
    const first = petal * (ROWS + 1) * stride;
    for (let row = 0; row < ROWS; row++) {
      for (let column = 0; column < COLUMNS; column++) {
        const a = first + row * stride + column;
        indices.set([a, a + stride, a + 1, a + 1, a + stride, a + stride + 1], offset);
        offset += 6;
      }
    }
  }
  return indices;
}

/** Linear RGB per vertex: deep at the heart of the flower, pale along petal edges. */
export function petalColors(
  petals: number,
  color: Pick<Flower, "hue" | "tipHueShift" | "lightness" | "chroma">
): Float32Array {
  const colors = new Float32Array(PETAL_SLOTS * (ROWS + 1) * (COLUMNS + 1) * 3);
  let offset = 0;
  for (let petal = 0; petal < PETAL_SLOTS; petal++) {
    const age = Math.min(1, (petal + 0.5) / petals);
    for (let row = 0; row <= ROWS; row++) {
      const along = row / ROWS;
      for (let column = 0; column <= COLUMNS; column++) {
        const across = (column / COLUMNS) * 2 - 1;
        const edge = Math.max(Math.pow(along, 5), along * Math.pow(Math.abs(across), 4));
        const vein = column % 2 === 0 ? 0.015 : -0.015;
        const lightness = color.lightness - 0.26 * Math.pow(1 - along, 1.5) - 0.07 * (1 - age) + 0.11 * edge + vein;
        const chroma = color.chroma * (1 - 0.3 * edge);
        const hue = (color.hue * Math.PI) / 180 + color.tipHueShift * (along - 0.4);
        colors.set(oklchToLinearRgb(lightness, chroma, hue), offset);
        offset += 3;
      }
    }
  }
  return colors;
}
