import {
  AdditiveBlending,
  BackSide,
  BoxGeometry,
  BufferAttribute,
  BufferGeometry,
  Color,
  Fog,
  Group,
  InstancedMesh,
  Matrix4,
  Mesh,
  MeshBasicMaterial,
  MeshStandardMaterial,
  Points,
  PointsMaterial,
  CylinderGeometry,
  ExtrudeGeometry,
  IcosahedronGeometry,
  Shape,
  ShaderMaterial,
  SphereGeometry,
  Vector3,
} from "three";
import { oklabToLinearRgb, seededRandom } from "./embeddingArt";
import {
  CITY_HALF_SIZE,
  STREET_EDGE,
  streetPlan,
  type RoadShape,
  type StreetPlan,
  BUILDING_COUNT,
  MAX_BUILDING_WINDOWS,
  carPose,
  embeddingCity,
  type Building,
  type Car,
  type City,
  type TimeWeights,
  type WeatherWeights,
} from "./embeddingCity";
import type { Land } from "./embeddingForest";
import { LAND_RADIUS } from "./embeddingForest";
import { landIndices, landMesh } from "./embeddingTrees";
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

const MORPH_STAGGER_MS = 35;
const CITY_MORPH_MS = MORPH_MS + (BUILDING_COUNT * MORPH_STAGGER_MS) / 2;
const CENTER = new Vector3(0, 0.35, 0);
const ROAD_Y = 0.025;
const RAIN_COUNT = 230;
const SNOW_COUNT = 150;
const WHITE = new Color(1, 1, 1);

const SKY_WEATHER = {
  clear: { top: new Color(0x86b9dc), horizon: new Color(0xe4f3fa) },
  rain: { top: new Color(0x465c6a), horizon: new Color(0x9caeb6) },
  snow: { top: new Color(0x8da7bf), horizon: new Color(0xe4eef5) },
  fog: { top: new Color(0x768a92), horizon: new Color(0xc8d2d4) },
};
const SKY_TIME = {
  morning: { top: new Color(0x83b6d3), horizon: new Color(0xffe3bd) },
  afternoon: { top: new Color(0x6aaad6), horizon: new Color(0xe1f1f8) },
  evening: { top: new Color(0x586b96), horizon: new Color(0xeeb190) },
  night: { top: new Color(0x152036), horizon: new Color(0x374960) },
};

function blendPalette<K extends string>(
  palettes: Record<K, { top: Color; horizon: Color }>,
  weights: Record<K, number>
) {
  const top = new Color(0, 0, 0);
  const horizon = new Color(0, 0, 0);
  for (const key of Object.keys(palettes) as K[]) {
    top.add(palettes[key].top.clone().multiplyScalar(weights[key]));
    horizon.add(palettes[key].horizon.clone().multiplyScalar(weights[key]));
  }
  return { top, horizon };
}

function buildSky() {
  const uniforms = {
    zenith: { value: new Color() },
    horizon: { value: new Color() },
    night: { value: 0 },
    overcast: { value: 0 },
  };
  const material = new ShaderMaterial({
    side: BackSide,
    depthWrite: false,
    uniforms,
    vertexShader: `
      varying vec3 screen;
      void main() {
        gl_Position = projectionMatrix * modelViewMatrix * vec4(position, 1.0);
        screen = gl_Position.xyw;
        screen.x *= projectionMatrix[1][1] / projectionMatrix[0][0];
      }`,
    fragmentShader: `
      uniform vec3 zenith, horizon;
      uniform float night, overcast;
      varying vec3 screen;

      float cloud(vec2 p) {
        return 1.0 - smoothstep(0.72, 1.3, dot(p, p));
      }

      void main() {
        vec2 p = screen.xy / screen.z;
        vec3 sky = mix(horizon, zenith, smoothstep(-0.65, 1.1, p.y));
        float clouds = 0.;
        for (int i = 0; i < 6; i++) {
          float index = float(i);
          float x = index * 0.72 - 1.76;
          float y = 0.45 + 0.3 * sin(index * 2.3);
          vec2 center = vec2(x, y);
          clouds = max(clouds, cloud((p - center) / vec2(0.26, 0.079)));
          clouds = max(clouds, cloud((p - center - vec2(0.07, 0.058)) / vec2(0.16, 0.096)));
        }
        vec3 cloudColor = mix(vec3(1., 0.98, 0.93), horizon, 0.42 + overcast * 0.44);
        sky = mix(sky, cloudColor, clouds * (1. - night * 0.78) * 0.54);
        gl_FragColor = vec4(sky, 1.0);
        #include <colorspace_fragment>
      }`,
  });
  const mesh = new Mesh(new SphereGeometry(16, 32, 24), material);
  mesh.renderOrder = -1;
  return { mesh, ...uniforms };
}

function buildStars() {
  const random = seededRandom(19);
  const positions = Array.from({ length: 500 }, () => {
    const turn = random() * Math.PI * 2;
    const up = 2 * random() - 1;
    const out = Math.sqrt(1 - up * up);
    return new Vector3(out * Math.cos(turn), up, out * Math.sin(turn)).multiplyScalar(15).toArray();
  }).flat();
  const geometry = new BufferGeometry();
  geometry.setAttribute("position", new BufferAttribute(new Float32Array(positions), 3));
  const material = new PointsMaterial({
    size: 0.065,
    color: 0xffffff,
    transparent: true,
    opacity: 0,
    depthWrite: false,
    blending: AdditiveBlending,
  });
  return new Points(geometry, material);
}

function buildRoads() {
  const group = new Group();
  const instanceGeometry = new BoxGeometry();
  const asphalt = new InstancedMesh(
    instanceGeometry,
    new MeshStandardMaterial({ color: 0x414951, roughness: 0.87 }),
    8
  );
  const sidewalks = new InstancedMesh(
    instanceGeometry,
    new MeshStandardMaterial({ color: 0xc7bca8, roughness: 0.72 }),
    9
  );
  const markings = new InstancedMesh(instanceGeometry, new MeshBasicMaterial({ color: 0xdcc36d }), 256);
  const crosswalks = new InstancedMesh(instanceGeometry, new MeshBasicMaterial({ color: 0xece7d8 }), 80);
  const curbs = new InstancedMesh(instanceGeometry, new MeshStandardMaterial({ color: 0xa69f90 }), 80);
  const meshes = [asphalt, sidewalks, markings, crosswalks, curbs];
  for (const mesh of meshes) {
    mesh.frustumCulled = false;
    group.add(mesh);
  }
  asphalt.receiveShadow = sidewalks.receiveShadow = true;
  const matrix = new Matrix4();
  const frontLawn = new Color(0xa9bd88);

  function update({ columns, rows, blocks }: StreetPlan) {
    for (const mesh of meshes) mesh.count = 0;
    function place(mesh: InstancedMesh, x: number, z: number, width: number, depth: number, y: number, height = 0.002) {
      matrix.makeScale(width, height, depth).setPosition(x, y, z);
      mesh.setMatrixAt(mesh.count++, matrix);
    }
    for (const [index, { left, right, north, south, lots }] of blocks.entries()) {
      if (lots.length === 0) continue;
      place(
        sidewalks,
        (left + right) / 2,
        (north + south) / 2,
        right - left - 0.028,
        south - north - 0.028,
        0.009,
        0.01
      );
      sidewalks.setColorAt(sidewalks.count - 1, index >= 6 ? frontLawn : WHITE);
    }
    sidewalks.instanceColor!.needsUpdate = true;
    function paintAxis(streets: StreetPlan["rows"], cross: StreetPlan["rows"], alongX: boolean) {
      const ends = [{ center: -STREET_EDGE, halfWidth: 0 }, ...cross, { center: STREET_EDGE, halfWidth: 0 }];
      streets.forEach(({ center, halfWidth }, streetIndex) => {
        function strip(mesh: InstancedMesh, from: number, to: number, across: number, width: number, y: number) {
          const middle = (from + to) / 2;
          const length = to - from;
          if (alongX) place(mesh, middle, center + across, length, width, y);
          else place(mesh, center + across, middle, width, length, y);
        }
        strip(asphalt, -STREET_EDGE, STREET_EDGE, 0, halfWidth * 2, ROAD_Y + (alongX ? 0 : 0.001));
        for (let i = 0; i < ends.length - 1; i++) {
          const from = ends[i].center + ends[i].halfWidth;
          const to = ends[i + 1].center - ends[i + 1].halfWidth;
          strip(curbs, from, to, -halfWidth + 0.006, 0.009, ROAD_Y + 0.003);
          strip(curbs, from, to, halfWidth - 0.006, 0.009, ROAD_Y + 0.003);
          for (let dash = from + 0.065; dash + 0.048 < to - 0.055; dash += 0.112) {
            strip(markings, dash, dash + 0.048, 0, 0.008, ROAD_Y + 0.003);
          }
        }
        if (streetIndex === 0 || streetIndex === streets.length - 1) return;
        for (const junction of cross.slice(1, -1)) {
          for (const side of [-1, 1]) {
            const at = junction.center + side * (junction.halfWidth + 0.035);
            for (let stripe = -2; stripe <= 2; stripe++) {
              strip(crosswalks, at - 0.019, at + 0.019, stripe * halfWidth * 0.34, 0.012, ROAD_Y + 0.004);
            }
          }
        }
      });
    }
    paintAxis(rows, columns, true);
    paintAxis(columns, rows, false);
    for (const mesh of meshes) mesh.instanceMatrix.needsUpdate = true;
  }
  return { group, update };
}

function buildLandscaping() {
  const group = new Group();
  const trunk = new InstancedMesh(
    new CylinderGeometry(0.012, 0.017, 1, 6),
    new MeshStandardMaterial({ color: 0x71523c }),
    24
  );
  const foliage = new MeshStandardMaterial({ color: 0xffffff, roughness: 1 });
  const crowns = new InstancedMesh(new IcosahedronGeometry(1, 1), foliage, 24);
  const paths = new InstancedMesh(new BoxGeometry(), new MeshStandardMaterial({ color: 0xdac5a3 }), 2);
  const gravel = new Mesh(new BoxGeometry(), new MeshStandardMaterial({ color: 0xccc4ac }));
  const basin = new Mesh(new CylinderGeometry(1, 1, 0.027, 24), paths.material);
  const water = new Mesh(
    new CylinderGeometry(0.82, 0.82, 0.004, 24),
    new MeshStandardMaterial({ color: 0x6caabd, metalness: 0.12, roughness: 0.25 })
  );
  for (const mesh of [trunk, crowns, paths]) {
    mesh.frustumCulled = false;
    mesh.castShadow = mesh !== paths;
    mesh.receiveShadow = true;
  }
  group.add(trunk, crowns, paths, gravel, basin, water);
  const matrix = new Matrix4();
  const greens = [0x5d8c40, 0x6e9a49, 0x43744a, 0x7aa953].map((hex) => new Color(hex));

  function update({ blocks }: StreetPlan) {
    let count = 0;
    function tree(x: number, z: number, size: number) {
      trunk.setMatrixAt(count, matrix.makeScale(size, 0.12 * size, size).setPosition(x, 0.074 * size, z));
      const color = greens[count % greens.length];
      crowns.setMatrixAt(
        count,
        matrix
          .makeRotationY(count * 2.4)
          .scale(new Vector3(0.064, 0.09, 0.064).multiplyScalar(size))
          .setPosition(x, 0.155 * size, z)
      );
      crowns.setColorAt(count++, color);
    }

    for (const { left, right, north, south, lots } of blocks) {
      if (lots.length) {
        const setback = Math.min(0.065, (right - left) * 0.18, (south - north) * 0.18);
        const size = Math.min(0.9, (right - left) * 2.1, (south - north) * 2.1);
        tree(left + setback, north + setback, size);
        tree(right - setback, south - setback, size * 0.89);
        continue;
      }
      const width = right - left,
        depth = south - north;
      const x = (left + right) / 2,
        z = (north + south) / 2;
      const radius = Math.min(0.1, width * 0.22, depth * 0.22);
      gravel.scale.set(radius * 2.4, 0.006, radius * 2.4);
      gravel.position.set(x, 0.021, z);
      basin.position.set(x, 0.04, z);
      basin.scale.set(radius, 1, radius);
      water.position.set(x, 0.055, z);
      water.scale.set(radius, 1, radius);
      paths.setMatrixAt(0, matrix.makeScale(width - 0.04, 0.004, 0.064).setPosition(x, 0.016, z));
      paths.setMatrixAt(1, matrix.makeScale(0.064, 0.004, depth - 0.04).setPosition(x, 0.016, z));
      const size = Math.min(1.16, width * 2, depth * 2);
      for (const offsetX of [-0.31, 0.31]) {
        for (const offsetZ of [-0.32, 0.32]) {
          tree(x + width * offsetX, z + depth * offsetZ, size);
        }
      }
    }
    trunk.count = crowns.count = count;
    trunk.instanceMatrix.needsUpdate = crowns.instanceMatrix.needsUpdate = paths.instanceMatrix.needsUpdate = true;
    crowns.instanceColor!.needsUpdate = true;
  }
  return { group, update, foliage };
}

const facades = [0xc18e72, 0xc5b6a1, 0x90acb0, 0xd1bc93, 0x9caba2, 0xb38e77].map((hex) => new Color(hex));
function buildMaterials() {
  return {
    window: new MeshBasicMaterial(),
    frames: new MeshStandardMaterial({ color: 0xb5afa1, roughness: 0.82 }),
    flatRoof: new MeshStandardMaterial({ color: 0xa6a497, roughness: 0.8 }),
    brickRoof: new MeshStandardMaterial({ color: 0x9e573f, roughness: 0.93 }),
    slateRoof: new MeshStandardMaterial({ color: 0x53626a, roughness: 0.92 }),
    storefront: new MeshStandardMaterial({ color: 0x477e72, roughness: 0.8 }),
  };
}
type BuildingMaterials = ReturnType<typeof buildMaterials>;

class CityBuilding {
  readonly group = new Group();
  private readonly body: Mesh<BoxGeometry, MeshStandardMaterial>;
  private readonly windows: InstancedMesh;
  private readonly house: boolean;
  private readonly facade: Color;
  private from: Building;
  private to: Building;
  private current: Building;
  private change: Change;
  private settled = false;

  constructor(
    building: Building,
    private readonly index: number,
    now: number,
    materials: BuildingMaterials
  ) {
    this.from = this.to = this.current = building;
    this.change = new Change(now);
    this.house = index >= BUILDING_COUNT - 4;
    this.facade = facades[index % facades.length];
    this.body = new Mesh(new BoxGeometry(), new MeshStandardMaterial({ roughness: 0.82 }));
    this.body.position.y = 0.5;
    this.body.castShadow = this.body.receiveShadow = true;
    this.group.add(this.body);

    function detail(geometry: BoxGeometry | ExtrudeGeometry, material: MeshStandardMaterial, y: number, z = 0) {
      const mesh = new Mesh(geometry, material);
      mesh.position.set(0, y, z);
      mesh.castShadow = true;
      return mesh;
    }
    if (this.house) {
      const gable = new Shape();
      gable.moveTo(-0.55, 0);
      gable.lineTo(0.55, 0);
      gable.lineTo(0, 0.36);
      gable.closePath();
      const roof = new ExtrudeGeometry(gable, { depth: 1.1, bevelEnabled: false });
      this.group.add(
        detail(roof, index % 2 ? materials.brickRoof : materials.slateRoof, 0.97, -0.55),
        detail(new BoxGeometry(1.08, 0.045, 1.08), materials.frames, 0.98),
        detail(new BoxGeometry(0.24, 0.35, 0.025), materials.slateRoof, 0.175, 0.51)
      );
    } else {
      this.group.add(
        detail(new BoxGeometry(1.07, 0.034, 1.07), materials.frames, 0.975),
        detail(new BoxGeometry(0.67, 0.075, 0.53), materials.flatRoof, 1.025),
        detail(new BoxGeometry(1.06, 0.045, 1.06), materials.frames, 0.1)
      );
      if (index % 3 === 1) {
        this.group.add(
          detail(new BoxGeometry(0.64, 0.1, 0.025), materials.slateRoof, 0.055, 0.51),
          detail(new BoxGeometry(0.79, 0.035, 0.11), materials.storefront, 0.11, 0.53)
        );
      }
      if (index % 3 === 0) {
        this.group.add(detail(new BoxGeometry(0.36, 0.095, 0.27), materials.flatRoof, 1.1, -0.15));
      }
    }
    this.windows = new InstancedMesh(new BoxGeometry(), materials.window, this.house ? 16 : MAX_BUILDING_WINDOWS);
    this.windows.frustumCulled = false;
    this.group.add(this.windows);
    const random = seededRandom(index + 52);
    for (let i = 0; i < this.windows.count; i++) {
      this.windows.setColorAt(i, WHITE.clone().multiplyScalar(random() < 0.32 ? 0.16 : 0.48 + 0.5 * random()));
    }
  }

  become(building: Building, now: number) {
    this.from = this.current;
    this.to = building;
    this.change = new Change(now + this.index * MORPH_STAGGER_MS);
    this.settled = false;
  }

  update(grown: number, now: number, lot: StreetPlan["lots"][number]) {
    this.group.position.copy(lot.center);
    const progress = this.change.at(now);
    const b = this.settled ? this.current : mixFields(this.from, this.to, progress);
    const fit = Math.min(1, (lot.radius * 2) / (1.12 * Math.hypot(b.width, b.depth)));
    this.group.scale.x = b.width * fit;
    this.group.scale.z = b.depth * fit;
    const delay = 0.12 + (0.38 * this.index) / BUILDING_COUNT;
    const growth = Math.max(0.001, ease(grown, delay, delay + 0.48));
    const height = this.house ? Math.min(b.height * 0.9, Math.min(b.width, b.depth) * fit * 1.6) : b.height;
    this.group.scale.y = height * growth;
    if (this.settled) return;
    this.settled = progress === 1 && growth === 1;
    this.current = b;
    this.body.material.color.setRGB(...oklabToLinearRgb(b.lightness, b.a, b.b)).lerp(this.facade, 0.77);

    const matrix = new Matrix4();
    const count = this.windows.count;
    const windowCount = this.house ? 5 + b.windows / 6 : b.windows;
    for (let i = 0; i < count; i++) {
      const rank = (i * 37) % count;
      const visible = Math.max(0.001, Math.min(1, windowCount - rank));
      const along = (i % 2 ? 1 : -1) * 0.21;
      const side = (i % 4 < 2 ? 1 : -1) * 0.5;
      const front = i % 8 < 4;
      const y = this.house ? 0.48 + Math.floor(i / 8) * 0.28 : 0.16 + Math.floor(i / 8) * 0.108;
      const width = (this.house ? 0.22 : this.index % 3 === 2 ? 0.4 : 0.29) * visible;
      const paneHeight = (this.house ? 0.16 : 0.062) * visible;
      matrix
        .makeScale(front ? width : 0.02, paneHeight, front ? 0.02 : width)
        .setPosition(front ? along : side, y, front ? side : along);
      this.windows.setMatrixAt(i, matrix);
    }
    this.windows.instanceMatrix.needsUpdate = true;
  }
}

class CityCar {
  readonly group = new Group();
  private readonly body: Mesh<BoxGeometry, MeshStandardMaterial>;
  private readonly cabin: Mesh<BoxGeometry, MeshStandardMaterial>;
  private readonly cargo: Mesh<BoxGeometry, MeshStandardMaterial>;
  private readonly headlights = new Mesh(
    new BoxGeometry(0.066, 0.015, 0.009),
    new MeshBasicMaterial({ color: 0xfff2ca })
  );
  private readonly tail = new Mesh(new BoxGeometry(0.066, 0.014, 0.009), new MeshBasicMaterial({ color: 0xa5342d }));
  private readonly wheels: InstancedMesh;
  private from: Car;
  private to: Car;
  private current: Car;
  private change: Change;

  constructor(
    car: Car,
    private readonly index: number,
    now: number,
    wheelMaterial: MeshStandardMaterial
  ) {
    this.from = this.to = this.current = car;
    this.change = new Change(now + index * 25, 0.45 * GROW_MS, true);
    this.body = new Mesh(new BoxGeometry(1, 1, 1), new MeshStandardMaterial({ roughness: 0.35, metalness: 0.25 }));
    this.cabin = new Mesh(
      new BoxGeometry(1, 1, 1),
      new MeshStandardMaterial({
        color: 0x54707f,
        roughness: 0.2,
        metalness: 0.35,
      })
    );
    this.cargo = new Mesh(new BoxGeometry(1, 1, 1), this.body.material);
    this.wheels = new InstancedMesh(new BoxGeometry(1, 1, 1), wheelMaterial, 4);
    this.wheels.frustumCulled = false;
    this.group.add(this.headlights, this.tail, this.body, this.cabin, this.cargo, this.wheels);
  }

  become(car: Car, now: number) {
    this.from = this.current;
    this.to = car;
    this.change = new Change(now + this.index * 25);
  }

  update(grown: number, now: number, plan: StreetPlan) {
    this.current = mixFields(this.from, this.to, this.change.at(now));
    const car = this.current;
    const seconds = Number.isFinite(now) ? now / 1000 : 0;
    const pose = carPose(plan, this.index, seconds);
    this.group.position.set(pose.x, ROAD_Y, pose.z);
    this.group.rotation.y = pose.rotation;
    this.group.scale.setScalar(Math.max(0.001, 0.69 * ease(grown, 0.25 + this.index * 0.02, 0.65 + this.index * 0.02)));

    const truck = car.truck;
    const length = mix(0.16, 0.24, truck);
    const width = mix(0.085, 0.115, truck);
    const bodyHeight = mix(0.045, 0.065, truck);
    const cabinLength = mix(0.075, 0.065, truck);
    const cabinHeight = mix(0.035, 0.06, truck);
    const bodyY = 0.029 + bodyHeight / 2;
    this.body.scale.set(width, bodyHeight, length);
    this.body.position.y = bodyY;
    this.headlights.position.set(0, bodyY, length / 2);
    this.tail.position.set(0, bodyY, -length / 2);
    this.body.material.color.setRGB(...oklabToLinearRgb(car.lightness, car.a, car.b));
    this.body.material.emissive.copy(this.body.material.color).multiplyScalar(0.12);
    this.cabin.scale.set(width * 0.82, cabinHeight, cabinLength);
    this.cabin.position.set(0, bodyY + bodyHeight / 2 + cabinHeight / 2, mix(-0.015, 0.065, truck));
    const cargoHeight = 0.085 * truck;
    this.cargo.scale.set(width * 0.88, Math.max(0.0001, cargoHeight), length * 0.42);
    this.cargo.position.set(0, bodyY + bodyHeight / 2 + cargoHeight / 2, -length * 0.22);
    this.cargo.visible = truck > 0.02;

    const matrix = new Matrix4();
    const wheelWidth = mix(0.018, 0.023, truck);
    const wheelHeight = mix(0.045, 0.055, truck);
    for (let wheel = 0; wheel < 4; wheel++) {
      const x = (wheel % 2 === 0 ? -1 : 1) * width * 0.48;
      const z = (wheel < 2 ? 1 : -1) * length * 0.3;
      matrix.makeScale(wheelWidth, wheelHeight, mix(0.035, 0.04, truck)).setPosition(x, 0.025, z);
      this.wheels.setMatrixAt(wheel, matrix);
    }
    this.wheels.instanceMatrix.needsUpdate = true;
  }
}

function buildCity({ scene, sky: skyLight, sun }: World): Subject<City> {
  const sky = buildSky();
  const stars = buildStars();
  const island = new Group();
  let roads: ReturnType<typeof buildRoads>;
  let plan: StreetPlan;
  let fromRoad: RoadShape;
  let toRoad: RoadShape;
  let road: RoadShape;
  const landscaping = buildLandscaping();
  island.add(landscaping.group);
  const grass = new MeshStandardMaterial({ color: 0x719751, roughness: 1 });
  const earth = new MeshStandardMaterial({ color: 0x8d7056, roughness: 1 });
  const deck = new Mesh(new BoxGeometry(CITY_HALF_SIZE * 2, 0.13, CITY_HALF_SIZE * 2), [
    earth,
    earth,
    grass,
    earth,
    earth,
    earth,
  ]);
  deck.position.y = -0.061;
  deck.receiveShadow = true;
  island.add(deck);
  const fog = new Fog(0xffffff, 12, 22);
  scene.fog = fog;

  const landIndex = landIndices();
  const landState = (land: Land) => {
    const { position, color } = landMesh(land);
    for (let i = 0; i < position.length; i += 3) {
      // Reshape the rock layers so the cliffs follow the square deck.
      const x = position[i];
      const z = position[i + 2];
      const square = Math.hypot(x, z) / (Math.max(Math.abs(x), Math.abs(z)) || 1);
      const scale = (square * (CITY_HALF_SIZE - 0.1)) / LAND_RADIUS;
      position[i] *= scale;
      position[i + 2] *= scale;
      position[i + 1] *= 1.23;
    }
    return withNormals(landIndex, position, color);
  };
  const landMaterial = new MeshStandardMaterial({
    vertexColors: true,
    color: 0x9e876d,
    roughness: 0.95,
  });
  const materials = buildMaterials();
  const nightGlass = new Color(0xffcc81);
  const summerGrass = grass.color.clone();
  const snowGrass = new Color(0xe4edf3);
  const wheelMaterial = new MeshStandardMaterial({
    color: 0x171820,
    roughness: 0.9,
  });

  const rainRandom = seededRandom(101);
  const rainDrops = Array.from({ length: RAIN_COUNT }, () => ({
    x: (rainRandom() - 0.5) * CITY_HALF_SIZE * 2,
    z: (rainRandom() - 0.5) * CITY_HALF_SIZE * 2,
    y: rainRandom() * 2.5,
    speed: 1.1 + rainRandom() * 0.8,
  }));
  const rain = new InstancedMesh(
    new BoxGeometry(1, 1, 1),
    new MeshBasicMaterial({
      color: 0x9fc5e8,
      transparent: true,
      opacity: 0,
      depthWrite: false,
    }),
    RAIN_COUNT
  );
  rain.frustumCulled = false;
  const snowRandom = seededRandom(103);
  const snowDrops = Array.from({ length: SNOW_COUNT }, () => ({
    x: (snowRandom() - 0.5) * CITY_HALF_SIZE * 2,
    z: (snowRandom() - 0.5) * CITY_HALF_SIZE * 2,
    y: snowRandom() * 2.5,
    speed: 0.12 + snowRandom() * 0.18,
    phase: snowRandom() * Math.PI * 2,
  }));
  const snowPositions = new Float32Array(SNOW_COUNT * 3);
  const snowGeometry = new BufferGeometry();
  snowGeometry.setAttribute("position", new BufferAttribute(snowPositions, 3));
  const snow = new Points(
    snowGeometry,
    new PointsMaterial({
      size: 0.045,
      color: 0xffffff,
      transparent: true,
      opacity: 0,
      depthWrite: false,
    })
  );
  snow.frustumCulled = false;
  scene.add(sky.mesh, stars, island, rain, snow);

  let ground: MorphMesh | null = null;
  let buildings: CityBuilding[] = [];
  let cars: CityCar[] = [];
  let changing = false;
  let fromWeather: WeatherWeights;
  let toWeather: WeatherWeights;
  let weather: WeatherWeights;
  // Keep the fog bank over the island as the camera zooms.
  scene.onBeforeRender = (_renderer, _scene, camera) => {
    const distance = camera.position.distanceTo(CENTER);
    fog.near = distance + mix(4, -1.8, weather.fog);
    fog.far = distance + mix(14, 1.8, weather.fog);
  };
  let fromTime: TimeWeights;
  let toTime: TimeWeights;
  let time: TimeWeights;
  let cityChange: Change;
  let start = 0;

  function setAtmosphere() {
    const weatherSky = blendPalette(SKY_WEATHER, weather);
    const timeSky = blendPalette(SKY_TIME, time);
    const overcast = 1 - weather.clear;
    const cloud = overcast * (0.68 - 0.44 * time.night);
    sky.zenith.value.copy(timeSky.top).lerp(weatherSky.top, cloud);
    sky.horizon.value.copy(timeSky.horizon).lerp(weatherSky.horizon, cloud);
    sky.overcast.value = overcast;
    sky.night.value = time.night;
    const daylight = time.morning * 0.85 + time.afternoon + time.evening * 0.5 + time.night * 0.12;
    sun.intensity = mix(0.18, 2.85, daylight) * (1 - 0.55 * weather.rain - 0.35 * weather.snow - 0.45 * weather.fog);
    sun.color.setRGB(1, mix(0.96, 0.83, time.evening), mix(0.86, 0.64, time.evening));
    skyLight.intensity = mix(0.82, 1.65, daylight) * (1 - 0.25 * overcast);
    skyLight.color.copy(sky.horizon.value).lerp(WHITE, 0.35);
    stars.material.opacity = Math.max(0, time.night * time.night + time.evening * 0.15 - overcast * 0.5);
    const night = Math.min(1, time.night + time.evening * 0.5);
    materials.window.color.set(0x567787).lerp(nightGlass, night);
    grass.color.copy(summerGrass).lerp(snowGrass, weather.snow * 0.84);
    landscaping.foliage.color.copy(WHITE).lerp(snowGrass, weather.snow * 0.67);
    fog.color.copy(sky.horizon.value);
  }

  function updateWeather(now: number, grown: number) {
    const seconds = Number.isFinite(now) ? now / 1000 : 0;
    const shown = ease(grown, 0.35, 0.85);
    rain.visible = weather.rain * shown > 0.005;
    rain.material.opacity = weather.rain * shown * 0.65;
    if (rain.visible) {
      const matrix = new Matrix4();
      rainDrops.forEach((drop, i) => {
        const y = 2.5 - ((drop.y + seconds * drop.speed) % 2.5);
        matrix.makeScale(0.006, 0.13, 0.006).setPosition(drop.x, y, drop.z);
        rain.setMatrixAt(i, matrix);
      });
      rain.instanceMatrix.needsUpdate = true;
    }
    snow.visible = weather.snow * shown > 0.005;
    snow.material.opacity = weather.snow * shown * 0.85;
    if (snow.visible) {
      snowDrops.forEach((drop, i) => {
        const y = 2.5 - ((drop.y + seconds * drop.speed) % 2.5);
        snowPositions[i * 3] = drop.x + Math.sin(seconds * 0.8 + drop.phase) * 0.08;
        snowPositions[i * 3 + 1] = y;
        snowPositions[i * 3 + 2] = drop.z;
      });
      snowGeometry.getAttribute("position").needsUpdate = true;
    }
  }

  return {
    show(city, now) {
      if (!ground) {
        start = now;
        fromRoad = toRoad = road = city.road;
        plan = streetPlan(road);
        roads = buildRoads();
        roads.update(plan);
        landscaping.update(plan);
        island.add(roads.group);
        changing = true;
        fromWeather = toWeather = weather = city.weather;
        fromTime = toTime = time = city.time;
        cityChange = new Change(now);
        const initial = landState(city.land);
        ground = new MorphMesh(landIndex, initial, initial, landMaterial);
        buildings = city.buildings.map((building, i) => new CityBuilding(building, i, now, materials));
        cars = city.cars.map((car, i) => new CityCar(car, i, now, wheelMaterial));
        island.add(ground.mesh, ...buildings.map((building) => building.group), ...cars.map((car) => car.group));
        return now + GROW_MS;
      }
      changing = true;
      fromRoad = road;
      toRoad = city.road;
      fromWeather = weather;
      toWeather = city.weather;
      fromTime = time;
      toTime = city.time;
      cityChange = new Change(now, CITY_MORPH_MS);
      ground.become(landState(city.land));
      buildings.forEach((building, i) => building.become(city.buildings[i], now));
      cars.forEach((car, i) => car.become(city.cars[i], now));
      return now + Math.max(CITY_MORPH_MS, MORPH_MS + BUILDING_COUNT * MORPH_STAGGER_MS);
    },
    update(now) {
      const grown = Math.min(1, (now - start) / GROW_MS);
      if (changing) {
        const changed = cityChange.at(now);
        if (road !== toRoad) {
          road = changed === 1 ? toRoad : mixFields(fromRoad, toRoad, changed);
          plan = streetPlan(road);
          roads.update(plan);
          landscaping.update(plan);
        }
        weather = mixFields(fromWeather, toWeather, changed);
        time = mixFields(fromTime, toTime, changed);
        ground!.set(changed);
        setAtmosphere();
        changing = changed < 1;
      }
      island.scale.setScalar(Math.max(0.001, ease(grown, 0, 0.35)));
      buildings.forEach((building, i) => building.update(grown, now, plan.lots[i]));
      for (const car of cars) car.update(grown, now, plan);
      updateWeather(now, grown);
    },
  };
}

export function createScene(canvas: HTMLCanvasElement, still: boolean): EmbeddingScene {
  return createStage(canvas, still, {
    center: CENTER,
    radius: 2.19,
    azimuth: 0.46,
    elevation: 0.76,
    describe: embeddingCity,
    build: buildCity,
    animate: true,
  });
}
