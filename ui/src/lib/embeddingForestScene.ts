import {
  AdditiveBlending,
  BackSide,
  BufferAttribute,
  BufferGeometry,
  CircleGeometry,
  Color,
  DoubleSide,
  Group,
  InstancedMesh,
  Material,
  Matrix4,
  Mesh,
  MeshPhysicalMaterial,
  MeshStandardMaterial,
  Points,
  PointsMaterial,
  ShaderMaterial,
  SphereGeometry,
  Vector3,
} from "three";
import { oklchToLinearRgb, seededRandom } from "./embeddingArt";
import {
  embeddingForest,
  LAKE,
  LAND_RADIUS,
  landHeight,
  TREE_COUNT,
  TREE_PLACES,
  type Forest,
  type Land,
  type Tree,
} from "./embeddingForest";
import {
  Change,
  createStage,
  ease,
  GROW_MS,
  mix,
  mixFields,
  MORPH_MS,
  MorphMesh,
  withNormals,
  type EmbeddingScene,
  type Subject,
  type World,
} from "./embeddingStage";
import { landIndices, landMesh, treeIndices, treeState } from "./embeddingTrees";

// Trees change one after another from the middle out, so the eye can follow.
const MORPH_STAGGER_MS = 45;
const LAND_MORPH_MS = MORPH_MS + (TREE_COUNT * MORPH_STAGGER_MS) / 2;
const WATER_LEVEL = -0.045;

function oklch(lightness: number, chroma: number, degrees: number): Color {
  return new Color(...oklchToLinearRgb(lightness, chroma, (degrees * Math.PI) / 180));
}

type Seasonal = { spring: Color; summer: Color; autumn: Color; winter: Color };

const SKY_TOP: Seasonal = {
  spring: oklch(0.7, 0.09, 245),
  summer: oklch(0.62, 0.12, 248),
  autumn: oklch(0.62, 0.07, 255),
  winter: oklch(0.66, 0.04, 250),
};
const SKY_HORIZON: Seasonal = {
  spring: oklch(0.9, 0.05, 350),
  summer: oklch(0.92, 0.05, 200),
  autumn: oklch(0.86, 0.1, 72),
  winter: oklch(0.91, 0.02, 250),
};
const DUSK_TOP = oklch(0.17, 0.06, 280);
const DUSK_HORIZON = oklch(0.4, 0.12, 320);
/** Flowers in spring and summer, fallen leaves in autumn and frost in winter. */
const GROUND_COVER: Seasonal[] = [
  { spring: oklch(0.85, 0.12, 355), summer: oklch(0.88, 0.16, 98), autumn: oklch(0.62, 0.19, 40), winter: oklch(0.97, 0, 0) },
  { spring: oklch(0.96, 0.02, 100), summer: oklch(0.66, 0.16, 135), autumn: oklch(0.75, 0.16, 75), winter: oklch(0.9, 0.02, 240) },
  { spring: oklch(0.88, 0.15, 98), summer: oklch(0.65, 0.2, 25), autumn: oklch(0.5, 0.15, 25), winter: oklch(0.97, 0, 0) },
];

function seasonColor(colors: Seasonal, land: Land): Color {
  const color = new Color(0, 0, 0);
  for (const season of ["spring", "summer", "autumn", "winter"] as const) {
    color.add(colors[season].clone().multiplyScalar(land[season]));
  }
  return color;
}

/** Leaves keep the normal of their crown on both sides, and let some light through. */
function treeMaterial(): MeshStandardMaterial {
  const material = new MeshStandardMaterial({ vertexColors: true, side: DoubleSide, roughness: 0.85 });
  material.onBeforeCompile = (shader) => {
    shader.fragmentShader = shader.fragmentShader
      .replace("#include <normal_fragment_begin>", "#include <normal_fragment_begin>\nnormal = normalize(vNormal);")
      .replace(
        "#include <emissivemap_fragment>",
        "#include <emissivemap_fragment>\ntotalEmissiveRadiance += vColor.rgb * 0.13;"
      );
  };
  return material;
}

const treeIndex = treeIndices();

/** One place in the forest. A tree grows there first and can then become any other tree. */
class StandingTree {
  readonly body: MorphMesh;
  private change: Change;

  constructor(
    tree: Tree,
    private readonly place: number,
    now: number,
    material: Material
  ) {
    const bare = treeState({ ...tree, foliage: 0 }, place + 1);
    this.body = new MorphMesh(treeIndex, bare, treeState(tree, place + 1), material);
    this.change = new Change(now + (0.35 + (0.2 * place) / TREE_COUNT) * GROW_MS, 0.45 * GROW_MS, true);
  }

  become(tree: Tree, now: number) {
    this.body.become(treeState(tree, this.place + 1));
    this.change = new Change(now + this.place * MORPH_STAGGER_MS);
  }

  update(land: Land, grown: number, now: number) {
    this.body.set(this.change.at(now));
    const { x, z } = TREE_PLACES[this.place];
    const delay = 0.1 + (0.35 * this.place) / TREE_COUNT;
    this.body.mesh.position.set(x, landHeight(land, x, z) - 0.015, z);
    this.body.mesh.scale.setScalar(Math.max(0.001, ease(grown, delay, delay + 0.4)));
  }
}

function buildSky() {
  const material = new ShaderMaterial({
    side: BackSide,
    depthWrite: false,
    uniforms: { top: { value: new Color() }, horizon: { value: new Color() } },
    vertexShader: `
      varying vec3 screen;
      void main() {
        gl_Position = projectionMatrix * modelViewMatrix * vec4(position, 1.0);
        screen = gl_Position.xyw;
      }`,
    fragmentShader: `
      uniform vec3 top;
      uniform vec3 horizon;
      varying vec3 screen;
      void main() {
        // A backdrop rather than a real sky, which would be out of view from above.
        vec2 at = screen.xy / screen.z;
        float glow = smoothstep(1.5, 0.0, length(at * vec2(0.75, 1.0) + vec2(0.0, 0.35)));
        gl_FragColor = vec4(mix(top, horizon, glow), 1.0);
        #include <colorspace_fragment>
      }`,
  });
  const mesh = new Mesh(new SphereGeometry(16, 32, 24), material);
  mesh.renderOrder = -1;
  return { mesh, top: material.uniforms.top.value as Color, horizon: material.uniforms.horizon.value as Color };
}

function buildLights(count: number, size: number, color: number, place: (random: () => number) => Vector3) {
  const random = seededRandom(count);
  const geometry = new BufferGeometry();
  const points = Array.from({ length: count }, () => place(random).toArray()).flat();
  geometry.setAttribute("position", new BufferAttribute(new Float32Array(points), 3));
  const material = new PointsMaterial({ size, color, transparent: true, depthWrite: false, blending: AdditiveBlending });
  return new Points(geometry, material);
}

function buildForest({ scene, sky: skyLight, sun }: World): Subject<Forest> {
  const random = seededRandom(7);
  const sky = buildSky();
  const stars = buildLights(500, 0.07, 0xffffff, (r) => {
    const turn = r() * Math.PI * 2;
    const up = 2 * r() - 1;
    const out = Math.sqrt(1 - up * up);
    return new Vector3(out * Math.cos(turn), up, out * Math.sin(turn)).multiplyScalar(15);
  });
  const fireflies = buildLights(70, 0.035, 0xffd27a, (r) => {
    const turn = r() * Math.PI * 2;
    const out = LAND_RADIUS * 0.95 * Math.sqrt(r());
    return new Vector3(out * Math.cos(turn), 0.15 + 0.6 * r(), out * Math.sin(turn));
  });

  const island = new Group();
  const material = treeMaterial();
  const landMaterial = new MeshStandardMaterial({ vertexColors: true, roughness: 0.95 });
  const landIndex = landIndices();
  const landState = (land: Land) => {
    const { position, color } = landMesh(land);
    return withNormals(landIndex, position, color);
  };
  const waterMaterial = new MeshPhysicalMaterial({ roughness: 0.12, metalness: 0.15, clearcoat: 1 });
  const water = new Mesh(new CircleGeometry(LAKE.radius * 1.25, 48), waterMaterial);
  water.rotation.x = -Math.PI / 2;
  water.position.set(LAKE.x, WATER_LEVEL, LAKE.z);
  water.receiveShadow = true;

  const coverSpots = Array.from({ length: 420 }, () => {
    const turn = random() * Math.PI * 2;
    const out = LAND_RADIUS * 0.96 * Math.sqrt(random());
    return { x: out * Math.cos(turn), z: out * Math.sin(turn), size: 0.008 + 0.009 * random() };
  }).filter(({ x, z }) => Math.hypot(x - LAKE.x, z - LAKE.z) > LAKE.radius);
  const cover = new InstancedMesh(
    new SphereGeometry(1, 6, 4),
    new MeshStandardMaterial({ roughness: 0.9 }),
    coverSpots.length
  );
  cover.frustumCulled = false;
  island.add(water, cover);
  scene.add(sky.mesh, stars, fireflies, island);

  let ground: MorphMesh | null = null;
  let trees: StandingTree[] = [];
  let from: Land;
  let to: Land;
  let land: Land;
  let landChange: Change;
  let start = 0;

  function setAtmosphere() {
    sky.top.copy(seasonColor(SKY_TOP, land)).lerp(DUSK_TOP, land.dusk);
    sky.horizon.copy(seasonColor(SKY_HORIZON, land)).lerp(DUSK_HORIZON, land.dusk);
    stars.material.opacity = land.dusk * land.dusk;
    fireflies.material.opacity = land.dusk * (1 - land.winter);
    sun.intensity = mix(3.3, 1.7, land.dusk);
    sun.color.setRGB(1, mix(0.9, 0.68, land.dusk), mix(0.75, 0.8, land.dusk));
    skyLight.intensity = mix(1.5, 1.1, land.dusk);
    skyLight.color.copy(sky.horizon).lerp(new Color(1, 1, 1), 0.4);
    waterMaterial.color.copy(sky.top).lerp(oklch(0.9, 0.03, 230), 0.75 * land.winter);
    waterMaterial.emissive.copy(sky.horizon).multiplyScalar(0.18);
  }

  function placeCover(grown: number) {
    const matrix = new Matrix4();
    const colors = GROUND_COVER.map((seasonal) => seasonColor(seasonal, land));
    const shown = ease(grown, 0.4, 0.9);
    coverSpots.forEach(({ x, z, size }, i) => {
      const scale = Math.max(0.0001, size * shown);
      matrix.makeScale(scale, scale * 0.6, scale).setPosition(x, landHeight(land, x, z) + scale * 0.4, z);
      cover.setMatrixAt(i, matrix);
      cover.setColorAt(i, colors[i % colors.length]);
    });
    cover.instanceMatrix.needsUpdate = true;
    cover.instanceColor!.needsUpdate = true;
  }

  return {
    show(forest, now) {
      if (!ground) {
        start = now;
        from = to = land = forest.land;
        landChange = new Change(now);
        ground = new MorphMesh(landIndex, landState(land), landState(land), landMaterial);
        trees = forest.trees.map((tree, i) => new StandingTree(tree, i, now, material));
        island.add(ground.mesh, ...trees.map((tree) => tree.body.mesh));
        return now + GROW_MS;
      }
      from = land;
      to = forest.land;
      landChange = new Change(now, LAND_MORPH_MS);
      ground.become(landState(to));
      trees.forEach((tree, i) => tree.become(forest.trees[i], now));
      return now + Math.max(LAND_MORPH_MS, MORPH_MS + TREE_COUNT * MORPH_STAGGER_MS);
    },
    update(now) {
      const grown = Math.min(1, (now - start) / GROW_MS);
      const changed = landChange.at(now);
      land = mixFields(from, to, changed);
      ground!.set(changed);
      island.scale.setScalar(Math.max(0.001, ease(grown, 0, 0.35)));
      for (const tree of trees) tree.update(land, grown, now);
      placeCover(grown);
      setAtmosphere();
    },
  };
}

export function createScene(canvas: HTMLCanvasElement, still: boolean): EmbeddingScene {
  return createStage(canvas, still, {
    center: new Vector3(0, 0.15, 0),
    radius: 1.95,
    elevation: 0.5,
    describe: embeddingForest,
    build: buildForest,
  });
}
