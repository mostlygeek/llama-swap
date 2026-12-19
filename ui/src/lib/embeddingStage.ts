import {
  ACESFilmicToneMapping,
  BufferAttribute,
  BufferGeometry,
  DirectionalLight,
  HemisphereLight,
  InstancedMesh,
  type Material,
  Mesh,
  PCFShadowMap,
  PerspectiveCamera,
  Points,
  Scene,
  Vector3,
  WebGLRenderer,
} from "three";
import { OrbitControls } from "three/addons/controls/OrbitControls.js";

/** How long a scene takes to grow the first time, and one part of it to change after that. */
export const GROW_MS = 3200;
export const MORPH_MS = 1400;

export function ease(progress: number, from: number, to: number): number {
  const t = Math.max(0, Math.min(1, (progress - from) / (to - from)));
  return 1 - Math.pow(1 - t, 3);
}

export function mix(from: number, to: number, amount: number): number {
  return from + (to - from) * amount;
}

/** Mixes two objects whose fields are all numbers. */
export function mixFields<T extends object>(from: T, to: T, amount: number): T {
  const mixed = { ...to };
  for (const key of Object.keys(to) as (keyof T)[]) {
    mixed[key] = mix(from[key] as number, to[key] as number, amount) as T[keyof T];
  }
  return mixed;
}

/** The timing of a change from one state to another. */
export class Change {
  constructor(
    private readonly start: number,
    private readonly length = MORPH_MS,
    private readonly growing = false
  ) {}

  /** How far it has come, from 0 to 1. */
  at(now: number): number {
    const time = Math.max(0, Math.min(1, (now - this.start) / this.length));
    return this.growing ? ease(time, 0, 1) : time * time * (3 - 2 * time);
  }
}

/** Vertex data, three numbers per vertex. */
export interface MeshState {
  position: Float32Array;
  normal: Float32Array;
  color: Float32Array;
}

export function withNormals(index: Uint32Array, position: Float32Array, color: Float32Array): MeshState {
  const geometry = new BufferGeometry();
  geometry.setIndex(new BufferAttribute(index, 1));
  geometry.setAttribute("position", new BufferAttribute(position, 3));
  geometry.computeVertexNormals();
  return { position, normal: geometry.getAttribute("normal").array as Float32Array, color };
}

/** A mesh that the GPU morphs between two states with the same triangles. */
export class MorphMesh {
  readonly mesh: Mesh;
  private amount = 0;

  constructor(
    private readonly index: Uint32Array,
    private from: MeshState,
    private to: MeshState,
    material: Material
  ) {
    this.mesh = new Mesh(this.geometry(), material);
    this.mesh.castShadow = this.mesh.receiveShadow = true;
  }

  /** Starts over from whatever is visible right now towards a new state. */
  become(next: MeshState) {
    const { from, to, amount } = this;
    const blend = (name: keyof MeshState) => from[name].map((value, i) => mix(value, to[name][i], amount));
    this.from = { position: blend("position"), normal: blend("normal"), color: blend("color") };
    this.to = next;
    // three.js uploads morph targets once per geometry, so this takes a new one.
    this.mesh.geometry.dispose();
    this.mesh.geometry = this.geometry();
    this.set(0);
  }

  set(amount: number) {
    this.amount = amount;
    this.mesh.morphTargetInfluences![0] = 1 - amount;
  }

  private geometry(): BufferGeometry {
    const geometry = new BufferGeometry();
    geometry.setIndex(new BufferAttribute(this.index, 1));
    for (const name of ["position", "normal", "color"] as const) {
      geometry.setAttribute(name, new BufferAttribute(this.to[name], 3));
      geometry.morphAttributes[name] = [new BufferAttribute(this.from[name], 3)];
    }
    return geometry;
  }
}

/** What is on stage. T describes one state of it. */
export interface Subject<T> {
  /** Starts growing, or changing into the next state. Returns when that will be done. */
  show(next: T, now: number): number;
  update(now: number): void;
}

export interface World {
  scene: Scene;
  sky: HemisphereLight;
  sun: DirectionalLight;
}

export interface EmbeddingScene {
  /** Grows the picture the first time, and turns the one on display into the next after that. */
  show(vector: number[], themes: number[][]): void;
  handleKeyDown(event: KeyboardEvent): void;
  /** Releases the GPU resources. */
  dispose(): void;
}

interface StageOptions<T> {
  center: Vector3;
  radius: number;
  /** Height of the camera relative to its distance. */
  elevation: number;
  azimuth?: number;
  /** Keep updating after the initial grow and morphs, for moving traffic or weather. */
  animate?: boolean;
  describe(vector: number[], themes: number[][]): T;
  build(world: World): Subject<T>;
}

/** A lit stage on the canvas, rotatable by dragging. Throws if WebGL is unavailable. */
export function createStage<T>(canvas: HTMLCanvasElement, still: boolean, options: StageOptions<T>): EmbeddingScene {
  const renderer = new WebGLRenderer({ canvas, antialias: true, alpha: true });
  renderer.toneMapping = ACESFilmicToneMapping;
  renderer.toneMappingExposure = 1.15;
  renderer.shadowMap.enabled = true;
  renderer.shadowMap.type = PCFShadowMap;
  // The light never moves, so shadows only change along with the subject.
  renderer.shadowMap.autoUpdate = false;

  const scene = new Scene();
  const sky = new HemisphereLight(0xdfe6ff, 0x3a2a3a, 1.3);
  const sun = new DirectionalLight(0xfff1dc, 3.4);
  sun.position.set(2.2, 4, 3);
  sun.castShadow = true;
  sun.shadow.mapSize.set(1024, 1024);
  Object.assign(sun.shadow.camera, { left: -2.2, right: 2.2, top: 2.2, bottom: -2.2, near: 1, far: 9 });
  sun.shadow.normalBias = 0.025;
  sun.shadow.radius = 4;
  const rim = new DirectionalLight(0x9db4ff, 2);
  rim.position.set(-3, 1, -3);
  scene.add(sky, sun, rim);
  const subject = options.build({ scene, sky, sun });

  const camera = new PerspectiveCamera(30, 1, 0.1, 40);
  const distance = options.radius / Math.sin((camera.fov * Math.PI) / 360);
  const azimuth = options.azimuth ?? 0;
  camera.position.set(Math.sin(azimuth), options.elevation, Math.cos(azimuth)).setLength(distance).add(options.center);

  const controls = new OrbitControls(camera, canvas);
  controls.target.copy(options.center);
  controls.enablePan = false;
  controls.minDistance = distance * 0.35;
  controls.maxDistance = distance * 1.5;
  controls.enableDamping = !still;
  controls.autoRotate = !still;
  controls.autoRotateSpeed = 1.2;
  controls.addEventListener("start", () => (controls.autoRotate = false));

  // Redraw only after a change: an idle view should not drain a phone.
  let dirty = true;
  controls.addEventListener("change", () => (dirty = true));
  function restoreContext() {
    dirty = true;
    renderer.shadowMap.needsUpdate = true;
  }
  canvas.addEventListener("webglcontextrestored", restoreContext);

  function handleKeyDown(event: KeyboardEvent) {
    if (event.altKey || event.ctrlKey || event.metaKey) return;
    const angle = Math.PI / 18;
    const zoom = 0.9;
    let move: () => void;
    switch (event.key) {
      case "ArrowLeft": move = () => controls.rotateLeft(angle); break;
      case "ArrowRight": move = () => controls.rotateLeft(-angle); break;
      case "ArrowUp": move = () => controls.rotateUp(angle); break;
      case "ArrowDown": move = () => controls.rotateUp(-angle); break;
      case "=":
      case "+": move = () => controls.dollyIn(zoom); break;
      case "-": move = () => controls.dollyOut(zoom); break;
      default: return;
    }
    event.preventDefault();
    controls.autoRotate = false;
    move();
  }

  let requested: T | null = null;
  let shown = false;
  let settled = 0;
  let animating = false;
  let previousFrame: number | undefined;
  function render(now: number) {
    const elapsed = previousFrame === undefined ? 0 : (now - previousFrame) / 1000;
    previousFrame = now;
    if (requested) {
      settled = Math.max(settled, subject.show(requested, now));
      requested = null;
      shown = animating = true;
    }
    if (!shown) return;
    const continuous = options.animate === true && !still;
    if (animating || continuous) {
      const time = still ? Infinity : now;
      subject.update(time);
      if (animating) renderer.shadowMap.needsUpdate = true;
      animating = time < settled;
      dirty = true;
    }
    controls.update(elapsed);
    if (!dirty) return;
    dirty = false;
    renderer.render(scene, camera);
  }

  const resizing = new ResizeObserver(() => {
    const { clientWidth: width, clientHeight: height } = canvas;
    if (width === 0 || height === 0) return;
    camera.aspect = width / height;
    // The field of view is vertical, so a portrait canvas has to zoom out.
    camera.zoom = Math.min(1, camera.aspect * 1.2);
    camera.updateProjectionMatrix();
    renderer.setPixelRatio(Math.min(window.devicePixelRatio, 2));
    renderer.setSize(width, height, false);
    dirty = true;
  });
  resizing.observe(canvas);

  // Playground tabs stay mounted while hidden, so stop drawing when unseen.
  let disposed = false;
  const visibility = new IntersectionObserver((entries) => {
    const entry = entries.at(-1);
    if (disposed || !entry) return;
    if (!entry.isIntersecting) previousFrame = undefined;
    renderer.setAnimationLoop(entry.isIntersecting ? render : null);
  });
  visibility.observe(canvas);

  return {
    show(vector, themes) {
      requested = options.describe(vector, themes);
    },
    handleKeyDown,
    dispose() {
      if (disposed) return;
      disposed = true;
      renderer.setAnimationLoop(null);
      resizing.disconnect();
      visibility.disconnect();
      canvas.removeEventListener("webglcontextrestored", restoreContext);
      controls.dispose();
      const geometries = new Set<BufferGeometry>();
      const materials = new Set<Material>();
      scene.traverse((object) => {
        if (!(object instanceof Mesh || object instanceof Points)) return;
        geometries.add(object.geometry);
        const assigned = Array.isArray(object.material) ? object.material : [object.material];
        for (const material of assigned) materials.add(material);
        if (object instanceof InstancedMesh) object.dispose();
      });
      for (const geometry of geometries) geometry.dispose();
      for (const material of materials) material.dispose();
      sun.dispose();
      renderer.dispose();
      // Browsers cap live WebGL contexts and free them lazily.
      renderer.forceContextLoss();
    },
  };
}
