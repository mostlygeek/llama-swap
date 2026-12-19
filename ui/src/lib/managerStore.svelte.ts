import type { EditForm, EditReview } from "./modelEditor";
import { createContext } from "svelte";
import { ManagerSession, provideManagerSession } from "./managerSession.svelte";
import {
  active,
  auxiliary,
  bytes,
  estimateQuery,
  firstShard,
  hfInput,
  localFile,
  localTarget,
  quantName,
  suggestedName,
  sampleTask,
  type Estimate,
  type Hit,
  type Local,
  type Placement,
  type Repo,
  type Status,
  type Task,
} from "./manager";

type Action = "register" | "move" | "delete";
type Plan = { estimate?: Estimate; diff: string; configSha: string; planSha: string; gpuModels?: { id: string; uuid: string; pool: string; capacityMiB: number; fits: boolean }[] };
type GPUConversionPreview = { diff: string; configSha: string; planSha: string };

const [getManager, setManager] = createContext<ManagerStore>();
export const useManager = getManager;
export function provideManager(store: ManagerStore) {
  provideManagerSession(store);
  return setManager(store);
}

export class ManagerStore extends ManagerSession {
  status = $state<Status>();
  tasks = $state<Task[]>([]);
  files = $state<Local[]>([]);
  disks = $derived(this.status?.dirs ?? []);
  templates = $derived(this.status?.templates ?? []);
  margin = $derived(this.status?.freeMarginPercent ?? 0);
  running = $derived(this.tasks.filter(active));
  models = $derived(this.files.filter((f) => firstShard(f.path)));
  pending = $derived(this.models.filter((f) => !f.registered?.length));
  registered = $derived(this.status?.registered ?? []);
  editor = $state<EditForm>();
  edit(id: string) {
    return this.run(async () => {
      this.editor = await this.api<EditForm>("edit?" + new URLSearchParams({ id }));
    });
  }
  reviewEdit(changes: Record<string, string>, confirmDivergent: boolean, reviewed: (result: EditReview) => void) {
    return this.run(async () => {
      const { id, base } = this.editor!;
      reviewed(await this.api<EditReview>("edit/preview", { id, base, changes, confirmDivergent }));
    });
  }
  applyEdit(changes: Record<string, string>, preview: string, confirmDivergent: boolean) {
    const { id, base } = this.editor!;
    return this.queue("edit/apply", { id, base, changes, preview, confirmDivergent });
  }
  previewGPUSet(id: string, mode: "auto" | "fixed", gpuPools: Record<string,string> = {}, reviewed: (plan: GPUConversionPreview) => void) {
    return this.run(async () => { reviewed(await this.api<GPUConversionPreview>("gpu-set/convert", { id, mode, stage: "preview", ...(mode === "auto" ? { gpuPools } : {}) })); });
  }
  convertGPUSet(id: string, mode: "auto" | "fixed", review: GPUConversionPreview, gpuPools: Record<string,string> = {}) {
    return this.queue("gpu-set/convert", { id, mode, stage: "apply", configSha: review.configSha, planSha: review.planSha, ...(mode === "auto" ? { gpuPools } : {}) });
  }
  tab = $state("search");
  dir = $state("");
  disk = $derived(this.disks.find((d) => d.id === this.dir));
  template = $state("");
  tpl = $derived(this.templates.find((t) => t.name === this.template));
  ctx = $state(8192);
  kv = $state("q8_0");
  gpu = $state("");
  gpuPools = $state<Record<string,string>>({});
  policy = $state<Placement["policy"]>("gpu");
  reserve = $state(5);
  placement = $derived({ policy: this.policy, reserve: this.policy === "manual" ? 0 : this.reserve });
  invalid = $derived(
    !this.tpl ||
      !Number.isInteger(this.placement.reserve) ||
      this.placement.reserve < 0 ||
      this.placement.reserve > 100 ||
      !Number.isInteger(this.ctx) ||
      this.ctx < 512 ||
      this.ctx > this.tpl.maxCtx ||
      !this.tpl.kvTypes.includes(this.kv),
  );

  query = $state("");
  sort = $state("downloads");
  hits = $state<Hit[]>();
  repo = $state<Repo>();
  filter = $state("");
  showAux = $state(false);
  mmproj = $state("");
  projection = $derived(this.repo?.quants?.find((q) => q.name === this.mmproj));
  estimates = $state<Record<string, Estimate>>({});
  estimating = $state("");

  action = $state<Action>();
  selected = $state<Local>();
  target = $state("");
  name = $state("");
  reasoning = $state("");
  projector = $state("");
  plan = $state<Plan>();
  registration = $derived(this.selected && localFile(this.selected, this.disks));
  localProjectors = $derived(
    this.files
      .filter((f) => f.mmproj && f.dir === this.selected?.dir)
      .flatMap((f) => {
        const p = localFile(f, this.disks);
        const same = (a: string, b?: string) => a.replace(/[^/]*$/, "") === b?.replace(/[^/]*$/, "");
        return p && p.repo === this.registration?.repo && (p.repo || same(p.file, this.registration?.file))
          ? [p.file]
          : [];
      }),
  );
  registrationKey = $derived(
    this.registration?.repo
      ? estimateQuery(
          this.registration.repo,
          this.registration.file,
          this.template,
          this.ctx,
          this.kv,
          quantName(this.projector),
          this.placement,
        )
      : "",
  );
  checkedContext = $state<number>();
  checkContext() {
    const key = this.registrationKey;
    if (!key || this.invalid) return;
    return this.run(async () => {
      this.checkedContext = (await this.fetchEstimate(key)).trainCtx;
    });
  }

  private body = $derived({
    ...this.registration,
    ...this.placement,
    ...(this.gpu ? { gpu: this.gpu, gpuPools: this.gpuPools } : {}),
    name: this.name,
    template: this.template,
    ctx: this.ctx,
    kvType: this.kv,
    mmproj: this.projector,
    extra: this.reasoning ? ["--reasoning", this.reasoning] : [],
  });

  private sampledAt = 0;
  private updateTasks(list: Task[]) {
    const now = performance.now();
    const previous = new Map(this.tasks.map((t) => [t.id, t]));
    this.tasks = list.map((t) => sampleTask(t, previous.get(t.id), now - this.sampledAt));
    this.sampledAt = now;
    this.watchTasks(() => this.running.length > 0, () => this.poll());
  }

  private async poll() {
    const seen = this.tasks;
    const list = (await this.api<Task[]>("tasks")) ?? [];
    if (this.loading || seen !== this.tasks) return;
    if (list.some(active)) this.updateTasks(list);
    else await this.refresh(list);
  }

  mount() {
    this.restore(true);
    return () => this.dispose();
  }

  override lock() {
    super.lock();
    this.editor = undefined;
    this.query = "";
    this.close();
    this.status = this.repo = this.hits = undefined;
    this.tasks = [];
    this.files = [];
    this.estimates = {};
    this.tab = "search";
  }

  defaults(id: string) {
    this.template = id;
    const tpl = this.templates.find((t) => t.name === id);
    this.ctx = tpl?.defaultCtx ?? 8192;
    this.kv = tpl?.kvTypes[0] ?? "q8_0";
  }

  protected async refresh(knownTasks?: Task[]) {
    const seen = this.tasks;
    const [s, files, tasks] = await Promise.all([
      this.api<Status>("status"),
      this.api<Local[]>("local"),
      knownTasks ?? this.api<Task[]>("tasks"),
    ]);
    if (seen !== this.tasks) return;
    this.status = s;
    if (!s.dirs?.some((d) => d.id === this.dir)) this.dir = s.dirs?.find((d) => !d.error)?.id ?? "";
    if (!s.templates?.some((t) => t.name === this.template)) this.defaults(s.templates?.[0]?.name ?? "");
    this.files = files ?? [];
    this.updateTasks(tasks ?? []);
  }
  update() {
    return this.run(() => this.refresh());
  }
  search(text = this.query) {
    return this.run(async () => {
      const { query, repo, quant, revision } = hfInput(text);
      if (!repo) {
        this.hits = (await this.api<Hit[]>("search?" + new URLSearchParams({ q: query, sort: this.sort }))) ?? [];
        return;
      }
      const info = await this.api<Repo>("repo?" + new URLSearchParams({ repo }));
      // Only the default branch is listed: a link to another revision would
      // estimate and download that branch's files instead.
      if (revision && revision !== "main" && !info.sha.startsWith(revision)) {
        throw new Error(`Links to revision ${revision} are not supported. Use a link to the main branch or ${repo}.`);
      }
      this.repo = info;
      this.filter = quant ?? "";
      this.showAux = auxiliary(this.filter);
      this.mmproj = "";
      this.estimates = {};
    });
  }

  private async fetchEstimate(key: string) {
    const result = await this.api<Estimate>("estimate?" + key);
    this.estimates[key] = result;
    return result;
  }

  estimateKey(quant: string) {
    // The revision binds the estimate and download to the file list shown.
    const sha = new URLSearchParams({ sha: this.repo!.sha });
    return estimateQuery(this.repo!.repo, quant, this.template, this.ctx, this.kv, this.mmproj, this.placement) + "&" + sha;
  }
  estimate(quant: string) {
    return this.run(async () => {
      const key = this.estimateKey(quant);
      this.estimating = quant;
      try {
        await this.fetchEstimate(key);
      } finally {
        this.estimating = "";
      }
    });
  }

  private queue(path: string, data: object) {
    return this.run(async () => {
      const task = await this.api<Task>(path, data);
      this.close();
      this.editor = undefined;
      this.tab = "tasks";
      this.updateTasks([task, ...this.tasks.filter((t) => t.id !== task.id)]);
      await this.refresh();
    });
  }
  download(quant: string) {
    const { repo, sha } = this.repo!;
    return this.queue("download", { repo, sha, quant, dir: this.dir, mmproj: this.mmproj });
  }
  cancel(id: string) {
    return this.run(async () => {
      await this.api("tasks/" + encodeURIComponent(id) + "/cancel", {});
      await this.refresh();
    });
  }

  open(action: Action, file: Local, target = "") {
    this.close();
    this.notice = "";
    this.selected = file;
    this.action = action;
    this.target = target;
    this.name = suggestedName(file.path);
    this.projector = this.reasoning = "";
    this.gpu = "";
    this.gpuPools = {};
  }
  close() {
    this.action = this.selected = this.plan = this.checkedContext = undefined;
    this.error = "";
  }
  preview() {
    return this.run(async () => {
      this.plan = await this.api<Plan>("register/preview", this.body);
    });
  }
  apply() {
    return this.run(async () => {
      const { backup } = await this.api<{ backup: string }>("register/apply", {
        ...this.body,
        configSha: this.plan!.configSha,
        planSha: this.plan!.planSha,
      });
      this.close();
      this.notice = "Model registered. Configuration backup: " + backup;
      await this.refresh();
    });
  }
  move() {
    return this.queue("local/move", { ...localTarget(this.selected!), to: this.target });
  }
  remove() {
    if (!this.selected) return;
    // Registered models are removed from the config first, as a task.
    if (this.selected.registered?.length)
      return this.queue("local/delete", { ...localTarget(this.selected), unregister: true });
    if (this.running.length) return;
    const data = localTarget(this.selected);
    return this.run(async () => {
      const result = await this.api<{ files: number; bytes: number }>("local/delete", data);
      this.close();
      this.notice =
        "Deleted " + result.files + (result.files === 1 ? " file" : " files") + " (" + bytes(result.bytes) + ").";
      await this.refresh();
    });
  }
}
