import {
  CatmullRomCurve3,
  Color,
  DoubleSide,
  Group,
  InstancedMesh,
  Material,
  Matrix4,
  Mesh,
  MeshPhysicalMaterial,
  MeshStandardMaterial,
  Quaternion,
  SphereGeometry,
  TorusGeometry,
  TubeGeometry,
  Vector3,
} from "three";
import { bouquetFlowers, FLOWER_COUNT, oklchToLinearRgb, type Flower } from "./embeddingArt";
import { GOLDEN_ANGLE, petalColors, petalIndices, petalPositions, type PetalShape } from "./embeddingPetals";
import {
  Change,
  createStage,
  ease,
  GROW_MS,
  mixFields,
  MORPH_MS,
  MorphMesh,
  withNormals,
  type EmbeddingScene,
  type MeshState,
  type Subject,
  type World,
} from "./embeddingStage";

// Flowers change one after another from the middle out, so the eye can follow.
const MORPH_STAGGER_MS = 90;
const UP = new Vector3(0, 1, 0);
/** Where the stems are tied together. */
const TIE = new Vector3(0, -1.45, 0);
/** Runs from 0 to 1 as the bouquet grows. */
type Grow = (progress: number) => void;

/** Evenly spread direction on a dome; spread is the angle its rim reaches from the top. */
function domeDirection(index: number, count: number, spread: number): Vector3 {
  const tilt = spread * Math.sqrt((index + 0.15) / count);
  const turn = index * GOLDEN_ANGLE;
  return new Vector3(Math.sin(tilt) * Math.cos(turn), Math.cos(tilt), Math.sin(tilt) * Math.sin(turn));
}

/** Matte petals that glow at grazing angles, as thin petals do with light behind them. */
function petalMaterial(): MeshPhysicalMaterial {
  const material = new MeshPhysicalMaterial({
    vertexColors: true,
    side: DoubleSide,
    roughness: 0.6,
    sheen: 0.6,
    sheenRoughness: 0.45,
    sheenColor: new Color(1, 0.92, 0.95),
  });
  material.onBeforeCompile = (shader) => {
    shader.fragmentShader = shader.fragmentShader.replace(
      "#include <emissivemap_fragment>",
      `#include <emissivemap_fragment>
      float grazing = 1.0 - abs(dot(normal, normalize(vViewPosition)));
      totalEmissiveRadiance += vColor.rgb * (0.1 + 0.55 * grazing * grazing * grazing);`
    );
  };
  return material;
}

const petalIndex = petalIndices();

/** Openness runs 0 (bud) to 1 (full bloom). */
function petalState(shape: PetalShape, color: Float32Array, openness: number): MeshState {
  return withNormals(petalIndex, petalPositions(shape, openness), color);
}

/** One flower on its stem. It blooms from a bud first and can then become any other flower. */
class FlowerHead {
  readonly group = new Group();
  private readonly head = new Group();
  private readonly bloom: MorphMesh;
  private readonly stem: Mesh<TubeGeometry>;
  private readonly stamens = new InstancedMesh(new SphereGeometry(1, 8, 6), new MeshStandardMaterial({ roughness: 0.5 }), 60);
  private readonly growDelay: number;

  private from: Flower;
  private to: Flower;
  private change: Change;
  private changed = 0;

  constructor(
    flower: Flower,
    private readonly index: number,
    now: number,
    petalMaterial: Material,
    stemMaterial: Material
  ) {
    const direction = domeDirection(index, FLOWER_COUNT, 1.22);
    // Alternate depths, so heads nest between each other instead of colliding.
    const base = direction.clone().multiplyScalar(0.82 + 0.1 * (index % 3));
    this.growDelay = 0.2 + 0.25 * (index / FLOWER_COUNT);
    this.change = new Change(now + (this.growDelay + 0.1) * GROW_MS, 0.45 * GROW_MS, true);

    const colors = petalColors(flower.petals, flower);
    this.from = this.to = flower;
    this.bloom = new MorphMesh(petalIndex, petalState(flower, colors, 0), petalState(flower, colors, 1), petalMaterial);
    this.head.position.copy(base);
    this.head.quaternion.setFromUnitVectors(UP, direction);
    // Stamens are placed anew as they change, which would leave stale bounds.
    this.stamens.frustumCulled = false;
    this.head.add(this.bloom.mesh, this.stamens);

    const tail = new Vector3(-direction.x, 0, -direction.z).multiplyScalar(0.38).add(new Vector3(0, -2.05, 0));
    const curve = new CatmullRomCurve3([
      tail,
      TIE.clone().add(new Vector3(direction.x, 0, direction.z).multiplyScalar(0.09)),
      base.clone().multiplyScalar(0.45).add(new Vector3(0, -0.45, 0)),
      base,
    ]);
    this.stem = new Mesh(new TubeGeometry(curve, 32, 0.022, 7), stemMaterial);
    this.stem.castShadow = this.stem.receiveShadow = true;
    this.group.add(this.head, this.stem);
  }

  /** Starts changing into another flower from whatever is visible right now. */
  become(flower: Flower, now: number) {
    this.from = mixFields(this.from, this.to, this.changed);
    this.to = flower;
    this.bloom.become(petalState(flower, petalColors(flower.petals, flower), 1));
    this.change = new Change(now + this.index * MORPH_STAGGER_MS);
  }

  /** Brings the flower to its state at a point in time. */
  update(grown: number, now: number) {
    this.changed = this.change.at(now);
    this.bloom.set(this.changed);
    const flower = mixFields(this.from, this.to, this.changed);
    const size = flower.size * ease(grown, this.growDelay, this.growDelay + 0.35);
    this.head.scale.setScalar(Math.max(0.001, size));
    const stemIndices = this.stem.geometry.index!.count;
    this.stem.geometry.setDrawRange(0, Math.floor((ease(grown, 0, 0.4) * stemIndices) / 6) * 6);
    this.placeStamens(flower.centerRadius, flower.centerDarkness);
  }

  private placeStamens(centerRadius: number, dark: number) {
    const { stamens } = this;
    const matrix = new Matrix4();
    const size = 0.006 + 0.085 * centerRadius;
    for (let i = 0; i < stamens.count; i++) {
      const radius = centerRadius * Math.sqrt(i / stamens.count);
      const turn = i * GOLDEN_ANGLE;
      const height = 0.15 * (1 - 0.5 * (i / stamens.count));
      matrix.makeScale(size, size, size).setPosition(radius * Math.cos(turn), height, radius * Math.sin(turn));
      stamens.setMatrixAt(i, matrix);
    }
    stamens.instanceMatrix.needsUpdate = true;
    stamens.material.color.setRGB(...oklchToLinearRgb(0.83 - 0.58 * dark, 0.16 - 0.11 * dark, 1.5 - 0.5 * dark));
    stamens.material.emissive.setRGB(...oklchToLinearRgb(0.6 - 0.45 * dark, 0.14 - 0.1 * dark, 1.2));
    stamens.material.emissiveIntensity = 0.5;
  }
}

function buildLeaves(material: Material) {
  const shape: PetalShape = {
    petals: 34,
    innerAngle: 0.12,
    openAngle: 1.95,
    innerScale: 0.85,
    width: 0.22,
    roundness: -0.6,
    curl: 0.7,
    cup: 0.5,
    ruffle: 0.03,
    centerRadius: 0.1,
  };
  const colors = petalColors(shape.petals, { hue: 143, tipHueShift: -0.25, lightness: 0.5, chroma: 0.1 });
  const leaves = new MorphMesh(petalIndex, petalState(shape, colors, 0), petalState(shape, colors, 1), material);
  leaves.mesh.position.y = -0.15;
  const grow: Grow = (progress) => {
    leaves.mesh.scale.setScalar(Math.max(0.001, 1.42 * ease(progress, 0.15, 0.6)));
    leaves.set(ease(progress, 0.2, 0.75));
  };
  return { group: leaves.mesh, grow };
}

/** Sprigs of tiny white blossoms that fill the gaps between the flowers. */
function buildFiller(stemMaterial: Material) {
  const group = new Group();
  const sprigs = 30;
  const perSprig = 7;
  const blossoms = new InstancedMesh(
    new SphereGeometry(0.018, 8, 6),
    new MeshStandardMaterial({ color: 0xffffff, emissive: 0xfff0f5, emissiveIntensity: 0.25, roughness: 0.7 }),
    sprigs * perSprig
  );
  const twigs = new InstancedMesh(new TubeGeometry(new CatmullRomCurve3([new Vector3(), UP]), 1, 0.005, 4), stemMaterial, sprigs * perSprig);
  const matrix = new Matrix4();
  for (let sprig = 0; sprig < sprigs; sprig++) {
    const direction = domeDirection(sprig + 5, sprigs, 1.5);
    const root = direction.clone().multiplyScalar(0.85);
    const tip = direction.clone().multiplyScalar(1.16 + 0.1 * Math.sin(sprig * 2.1));
    for (let i = 0; i < perSprig; i++) {
      const at = sprig * perSprig + i;
      const spread = domeDirection(i, perSprig, 1.7).multiplyScalar(0.12);
      const end = tip.clone().add(spread.applyQuaternion(new Quaternion().setFromUnitVectors(UP, direction)));
      const size = 0.7 + 0.5 * Math.abs(Math.sin(at * 1.7));
      blossoms.setMatrixAt(at, matrix.makeScale(size, size, size).setPosition(end));
      const twig = end.clone().sub(root);
      const turn = new Quaternion().setFromUnitVectors(UP, twig.clone().normalize());
      twigs.setMatrixAt(at, matrix.compose(root, turn, new Vector3(1, twig.length(), 1)));
    }
  }
  group.add(blossoms, twigs);
  const grow: Grow = (progress) => group.scale.setScalar(Math.max(0.001, ease(progress, 0.45, 0.95)));
  return { group, grow };
}

function ribbonColor(flower: Flower): Color {
  return new Color(...oklchToLinearRgb(0.72, flower.chroma * 0.8, (flower.hue * Math.PI) / 180));
}

function buildRibbon(material: Material) {
  const group = new Group();
  for (let i = 0; i < 5; i++) {
    const band = new Mesh(new TorusGeometry(0.135, 0.032, 10, 48), material);
    band.position.y = TIE.y - 0.08 + i * 0.04;
    band.rotation.set(Math.PI / 2 + 0.12 * Math.sin(i * 2), 0, 0);
    group.add(band);
  }
  const grow: Grow = (progress) => group.scale.setScalar(Math.max(0.001, ease(progress, 0.1, 0.35)));
  return { group, grow };
}

function buildBouquet({ scene }: World): Subject<Flower[]> {
  const petals = petalMaterial();
  const stems = new MeshStandardMaterial({ color: new Color(...oklchToLinearRgb(0.5, 0.1, 2.35)), roughness: 0.6 });
  const ribbon = new MeshPhysicalMaterial({ roughness: 0.3, sheen: 1, sheenRoughness: 0.3, side: DoubleSide });
  const greenery = [buildLeaves(petals), buildFiller(stems), buildRibbon(ribbon)];
  for (const { group } of greenery) scene.add(group);

  let heads: FlowerHead[] = [];
  let start = 0;
  const ribbonFrom = new Color();
  const ribbonTo = new Color();
  let ribbonChange: Change;

  return {
    show(flowers, now) {
      ribbonTo.copy(ribbonColor(flowers[0]));
      ribbonChange = new Change(now);
      if (heads.length === 0) {
        start = now;
        ribbonFrom.copy(ribbonTo);
        heads = flowers.map((flower, i) => new FlowerHead(flower, i, now, petals, stems));
        for (const { group } of heads) scene.add(group);
        return now + GROW_MS;
      }
      ribbonFrom.copy(ribbon.color);
      heads.forEach((head, i) => head.become(flowers[i], now));
      return now + MORPH_MS + FLOWER_COUNT * MORPH_STAGGER_MS;
    },
    update(now) {
      const grown = Math.min(1, (now - start) / GROW_MS);
      for (const { grow } of greenery) grow(grown);
      for (const head of heads) head.update(grown, now);
      ribbon.color.lerpColors(ribbonFrom, ribbonTo, ribbonChange.at(now));
    },
  };
}

export function createScene(canvas: HTMLCanvasElement, still: boolean): EmbeddingScene {
  return createStage(canvas, still, {
    center: new Vector3(0, -0.2, 0),
    radius: 1.85,
    elevation: 0.55,
    describe: bouquetFlowers,
    build: buildBouquet,
  });
}
