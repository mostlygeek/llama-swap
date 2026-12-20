import { oklabToLinearRgb, seededRandom } from "./embeddingArt";
import { LAKE, LAND_RADIUS, landHeight, type Land, type Tree } from "./embeddingForest";
import { GOLDEN_ANGLE } from "./embeddingPetals";
import type { MeshState } from "./embeddingStage";

type Vec = [number, number, number];

const TRUNK_RINGS = 6;
const TRUNK_SIDES = 7;
const BRANCHES = 16;
const TWIGS = 3;
const LEAVES = 640;
const TREE_VERTICES = TRUNK_RINGS * TRUNK_SIDES + BRANCHES * (1 + TWIGS) * 6 + LEAVES * 4;

const add = (a: Vec, b: Vec, scale = 1): Vec => [a[0] + b[0] * scale, a[1] + b[1] * scale, a[2] + b[2] * scale];
const cross = (a: Vec, b: Vec): Vec => [
  a[1] * b[2] - a[2] * b[1],
  a[2] * b[0] - a[0] * b[2],
  a[0] * b[1] - a[1] * b[0],
];
function unit(v: Vec): Vec {
  const length = Math.hypot(...v) || 1;
  return [v[0] / length, v[1] / length, v[2] / length];
}

function tube(indices: number[], first: number, rings: number, sides: number) {
  for (let ring = 0; ring < rings - 1; ring++) {
    for (let side = 0; side < sides; side++) {
      const a = first + ring * sides + side;
      const b = first + ring * sides + ((side + 1) % sides);
      indices.push(a, a + sides, b, b, a + sides, b + sides);
    }
  }
}

/** The triangles every tree shares, so that any tree can morph into any other. */
export function treeIndices(): Uint32Array {
  const indices: number[] = [];
  tube(indices, 0, TRUNK_RINGS, TRUNK_SIDES);
  let first = TRUNK_RINGS * TRUNK_SIDES;
  for (let i = 0; i < BRANCHES * (1 + TWIGS); i++, first += 6) tube(indices, first, 2, 3);
  for (let i = 0; i < LEAVES; i++, first += 4) {
    indices.push(first, first + 1, first + 3, first, first + 3, first + 2);
  }
  return new Uint32Array(indices);
}

/** Radius of the crown at a height within it, both from 0 to 1. */
function outline(tree: Tree, up: number): number {
  const bulge = Math.max(0.02, Math.min(0.98, tree.bulge));
  const reach = up < bulge ? up / bulge : (1 - up) / (1 - bulge);
  return Math.pow(Math.max(0, reach), tree.softness) * (1 - 0.5 * tree.tiers * ((up * 5) % 1));
}

/** Vertices of a tree standing on the origin. The seed gives it a character that it keeps while morphing. */
export function treeState(tree: Tree, seed: number): MeshState {
  const random = seededRandom(seed);
  const position = new Float32Array(TREE_VERTICES * 3);
  const normal = new Float32Array(TREE_VERTICES * 3);
  const color = new Float32Array(TREE_VERTICES * 3);
  let at = 0;
  const vertex = (p: Vec, n: Vec, c: Vec) => {
    position.set(p, at);
    normal.set(n, at);
    color.set(c, at);
    at += 3;
  };

  const bendX = (random() - 0.5) * 0.16;
  const bendZ = (random() - 0.5) * 0.16;
  const axis = (y: number): Vec => {
    const bend = tree.height * Math.sin((y / tree.height) * 2.2);
    return [bendX * bend, y, bendZ * bend];
  };
  const crownBottom = tree.crownStart * tree.height;
  const crownHeight = tree.height - crownBottom;
  const inCrown = (up: number, turn: number, depth: number): Vec => {
    const y = crownBottom + up * crownHeight;
    const radius = tree.crownRadius * outline(tree, up) * depth;
    const hang = tree.droop * depth * depth * crownHeight * 0.75 * outline(tree, up);
    return add(axis(y), [radius * Math.cos(turn), -hang, radius * Math.sin(turn)]);
  };

  const bark = (shade: number, up: number): Vec =>
    oklabToLinearRgb(0.08 + tree.bark * (0.75 + 0.25 * shade) + 0.35 * tree.snow * up * (1 - tree.bark), 0.018, 0.03);
  for (let ring = 0; ring < TRUNK_RINGS; ring++) {
    const along = ring / (TRUNK_RINGS - 1);
    const center = axis(along * tree.height * 0.94);
    const radius = tree.trunkRadius * (1 - 0.88 * along + 0.7 * Math.pow(1 - along, 8));
    for (let side = 0; side < TRUNK_SIDES; side++) {
      const turn = (side / TRUNK_SIDES) * Math.PI * 2;
      const out: Vec = [Math.cos(turn), 0, Math.sin(turn)];
      vertex(add(center, out, radius), out, bark(random(), 0.2));
    }
  }

  const limb = (from: Vec, to: Vec, thickness: number) => {
    const direction = unit(add(to, from, -1));
    const side = unit(cross(direction, [0.31, 0.2, 0.93]));
    const other = cross(direction, side);
    for (const [end, radius] of [[from, thickness], [to, thickness * 0.3]] as [Vec, number][]) {
      for (let i = 0; i < 3; i++) {
        const turn = (i / 3) * Math.PI * 2;
        const out = add(side.map((value) => value * Math.cos(turn)) as Vec, other, Math.sin(turn));
        vertex(add(end, out, radius), out, bark(0.6, Math.max(0, out[1])));
      }
    }
  };
  for (let branch = 0; branch < BRANCHES; branch++) {
    const up = 0.08 + (0.84 * branch) / BRANCHES;
    const turn = branch * GOLDEN_ANGLE + seed;
    const end = inCrown(up, turn, 0.8);
    const start = axis(Math.max(0.5 * crownBottom, crownBottom + (up - 0.3) * crownHeight * 0.8));
    limb(start, end, tree.trunkRadius * 0.42 * (1 - 0.5 * up));
    for (let twig = 0; twig < TWIGS; twig++) {
      const from = add(start, add(end, start, -1), 0.45 + 0.2 * twig);
      const to = inCrown(Math.min(0.98, up + 0.12 * random()), turn + (twig - 1) * 0.55, 0.98);
      limb(from, to, tree.trunkRadius * 0.16);
    }
  }

  for (let leaf = 0; leaf < LEAVES; leaf++) {
    // Any first part of this sequence covers the crown evenly, so a tree that
    // loses leaves thins out all over.
    const up = 0.01 + 0.98 * ((leaf * 0.7548777 + 0.31) % 1);
    const turn = leaf * 2 * Math.PI * 0.5698403 + seed;
    const depth = 0.62 + 0.4 * random();
    const twist = random() - 0.5;
    const shade = random() - 0.5;
    const grown = Math.max(0, Math.min(1, tree.foliage * LEAVES - leaf));
    const scale = grown * (0.75 + 0.5 * random()) * (0.65 + 0.45 * outline(tree, up));

    const center = inCrown(up, turn, depth);
    const cos = Math.cos(turn);
    const sin = Math.sin(turn);
    // Lit as part of a round crown rather than one by one, which looks soft.
    const out = unit([cos, 1.4 * (up - 0.35), sin]);
    const direction = unit([0.6 * cos - 1.5 * twist * sin, 0.25 - 1.6 * tree.droop, 0.6 * sin + 1.5 * twist * cos]);
    const side = unit(cross(direction, out));
    const length = 0.82 * tree.leafLength * scale;
    const width = 0.8 * tree.leafWidth * scale;

    const light = tree.lightness + 0.1 * shade + 0.1 * (up - 0.5) - 0.45 * (1 - Math.min(1, depth));
    const tint = 1 + 0.25 * shade;
    const green = oklabToLinearRgb(light, tree.a * tint, tree.b * (1 - 0.2 * shade));
    const covered = tree.snow * Math.max(0, Math.min(1, 1.5 * out[1] + 0.35 + shade)) * 0.85;
    const leafColor = green.map((value) => value + (0.88 - value) * covered) as Vec;
    const tip = leafColor.map((value) => Math.min(1, value * 1.25)) as Vec;
    vertex(add(center, direction, -0.35 * length), out, leafColor);
    vertex(add(add(center, side, width), out, 0.25 * width), out, leafColor);
    vertex(add(add(center, side, -width), out, 0.25 * width), out, leafColor);
    vertex(add(center, direction, 0.65 * length), out, tip);
  }
  return { position, normal, color };
}

const LAND_RINGS = 28;
const ROCK_RINGS = 9;
const LAND_SIDES = 84;

export function landIndices(): Uint32Array {
  const indices: number[] = [];
  tube(indices, 0, LAND_RINGS + ROCK_RINGS, LAND_SIDES);
  // Wound the other way round, to face up and outwards.
  for (let i = 0; i < indices.length; i += 3) [indices[i], indices[i + 1]] = [indices[i + 1], indices[i]];
  return new Uint32Array(indices);
}

/** Positions and colors of a floating island: rolling ground on top and rock below. */
export function landMesh(land: Land): Pick<MeshState, "position" | "color"> {
  const count = (LAND_RINGS + ROCK_RINGS) * LAND_SIDES * 3;
  const position = new Float32Array(count);
  const color = new Float32Array(count);
  const ground: Vec = [
    0.7 * land.spring + 0.58 * land.summer + 0.6 * land.autumn + 0.94 * land.winter,
    -0.085 * land.spring - 0.09 * land.summer + 0.025 * land.autumn - 0.005 * land.winter,
    0.1 * land.spring + 0.09 * land.summer + 0.1 * land.autumn - 0.012 * land.winter,
  ];
  let at = 0;
  for (let ring = 0; ring < LAND_RINGS + ROCK_RINGS; ring++) {
    const below = Math.max(0, ring - LAND_RINGS + 1) / ROCK_RINGS;
    for (let side = 0; side < LAND_SIDES; side++) {
      const turn = (side / LAND_SIDES) * Math.PI * 2;
      const rim = 1 + 0.035 * Math.sin(turn * 5 + 1) + 0.025 * Math.sin(turn * 11);
      const crag = Math.sin(turn * 9 + ring * 1.3) * Math.sin(turn * 4 - ring * 2.1);
      const spread = below > 0 ? Math.pow(1 - below, 0.42) * (1 + 0.07 * crag) : ring / (LAND_RINGS - 1);
      const radius = LAND_RADIUS * rim * spread;
      const x = radius * Math.cos(turn);
      const z = radius * Math.sin(turn);
      const y = below > 0 ? -0.03 - 1.05 * below * (1 + 0.18 * crag) : landHeight(land, x, z);
      position.set([x, y, z], at);

      const patch = 0.5 + 0.5 * Math.sin(x * 7 + Math.sin(z * 5)) * Math.sin(z * 8 + 2);
      const shore = land.lake * Math.max(0, 1 - Math.abs(Math.hypot(x - LAKE.x, z - LAKE.z) - 0.4) / 0.12);
      const rgb =
        below > 0
          ? oklabToLinearRgb(0.6 + 0.08 * crag - 0.12 * below, 0.015, 0.035)
          : oklabToLinearRgb(
              ground[0] - 0.06 * patch + 0.06 * shore * (1 - land.winter),
              ground[1] * (1 - 0.7 * shore),
              ground[2] * (1 - 0.3 * shore)
            );
      color.set(rgb, at);
      at += 3;
    }
  }
  return { position, color };
}
