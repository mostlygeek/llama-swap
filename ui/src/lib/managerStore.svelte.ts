import type { EditForm, EditReview } from "./modelEditor";
import { createContext } from "svelte";
import { ManagerError } from "./manager";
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
  type OrphanPart,
  type Placement,
  type Repo,
  type Status,
  type Task,
} from "./manager";

type Action = "register" | "move" | "delete";
type Plan = { estimate?: Estimate; diff: string; configSha: string; planSha: string; ctx: number; ctxPerSlot: number; sequences: number; placementSingleMiB?: number; gpuModels?: { id: string; uuid: string; pool: string; capacityMiB: number; fits: boolean }[] };
type LocalModelInfo = { contextLength: number; reasoning: boolean; reasoningDefault: string; projectors: string[]; projectorDefault?: string; repo: string };
type MergePreview = { canonical: string; aliases: string[]; removed: string[]; diff: string; configSha: string; planSha: string; parallelSlots: number };
type MergeSuggestion = { canonical: string; others: string[]; shared: string };

const [getManager, setManager] = createContext<ManagerStore>();
export const useManager = getManager;
export function provideManager(store: ManagerStore) {
  provideManagerSession(store);
  return setManager(store);
}

export class ManagerStore extends ManagerSession {
  status = $state<Status>();
  tasks = $state<Task[]>([]);
  mergePreview = $state<MergePreview>();
  mergeSuggestions = $state<MergeSuggestion[]>([]);
  private mergeRequest = $state<{ canonical: string; others: string[] }>();
  orphans = $state<OrphanPart[]>([]);
  revisionPrompt = $state<{ id: string; sha: string }>();
  files = $state<Local[]>([]);
  disks = $derived(this.status?.dirs ?? []);
  templates = $derived(this.status?.templates ?? []);
  margin = $derived(this.status?.freeMarginPercent ?? 0);
  running = $derived(this.tasks.filter(active));
  models = $derived(this.files.filter((f) => firstShard(f.path)));
  pending = $derived(this.models.filter((f) => !f.registered?.length));
  registered = $derived(this.status?.registered ?? []);
  async loadMergeSuggestions() {
    try { this.mergeSuggestions = await this.api<MergeSuggestion[]>("merge/suggestions"); }
    catch { this.mergeSuggestions = []; }
  }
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
  calculateEditContext(changes: Record<string, string>, updated: (context: number, singleMiB?: number) => void) {
    const { id, base } = this.editor!;
    return this.run(async () => {
      const result = await this.api<{ context: number; placementSingleMiB?: number }>("edit/context", { id, base, changes });
      updated(result.context, result.placementSingleMiB);
    });
  }
  applyEdit(changes: Record<string, string>, preview: string, confirmDivergent: boolean) {
    const { id, base } = this.editor!;
    return this.queue("edit/apply", { id, base, changes, preview, confirmDivergent });
  }
  tab = $state("search");
  dir = $state("");
  disk = $derived(this.disks.find((d) => d.id === this.dir));
  template = $state("");
  tpl = $derived(this.templates.find((t) => t.name === this.template));
  ctx = $state(8192);
  contextAutomatic = $state(true);
  autoContextPending = $state(false);
  contextError = $state("");
  contextEstimate = $state<Estimate>();
  contextPerSlot = $state(0);
  contextSequences = $state(1);
  private contextRequest = 0;
  kv = $state("q8_0");
  gpu = $state("");
  gpuPools = $state<Record<string,string>>({});
  gpuPoolUnits = $state<Record<string,string>>({});
  policy = $state<Placement["policy"]>("gpu");
  reserve = $state(5);
  placement = $derived({ policy: this.policy, reserve: this.policy === "manual" ? 0 : this.reserve });
  invalid = $derived(
    !this.tpl ||
      !Number.isInteger(this.placement.reserve) ||
      this.placement.reserve < 0 ||
      this.placement.reserve > 100 ||
      (!this.contextAutomatic && (!Number.isInteger(this.ctx) || this.ctx < 512 || this.ctx > this.tpl.maxCtx)) ||
      (this.contextAutomatic && (this.ctx < 8192 || this.autoContextPending)) ||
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
  aliases = $state("");
  reasoningOffAliases = $state("");
  modelInfo = $state<LocalModelInfo>();
  compatibleProjectors = $state<string[]>([]);
  projector = $state("");
  plan = $state<Plan>();
  registration = $derived(this.selected && localFile(this.selected, this.disks));
  localProjectors = $derived(this.modelInfo ? this.compatibleProjectors : []);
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
    ...(this.gpu ? {
      gpu: this.gpu,
      gpuPools: this.gpuPools[this.gpu] ? { [this.gpu]: this.gpuPools[this.gpu] } : {},
      gpuPoolUnits: this.gpuPoolUnits[this.gpu] ? { [this.gpu]: this.gpuPoolUnits[this.gpu] } : {},
    } : {}),
    name: this.name,
    aliases: this.aliases.split(",").map((name) => name.trim()).filter(Boolean),
    reasoningOffAliases: this.reasoningOffAliases.split(",").map((name) => name.trim()).filter(Boolean),
    template: this.template,
    ctx: this.contextAutomatic ? 0 : this.ctx,
    ctxAuto: this.contextAutomatic,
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
    if (!this.contextAutomatic) this.ctx = tpl?.defaultCtx ?? 8192;
    this.kv = tpl?.kvTypes[0] ?? "q8_0";
  }

  protected async refresh(knownTasks?: Task[]) {
    const seen = this.tasks;
    const [s, files, tasks, orphans] = await Promise.all([
      this.api<Status>("status"),
      this.api<Local[]>("local"),
      knownTasks ?? this.api<Task[]>("tasks"),
      this.api<OrphanPart[]>("orphans"),
    ]);
    if (seen !== this.tasks) return;
    this.status = s;
    if (!s.dirs?.some((d) => d.id === this.dir)) this.dir = s.dirs?.find((d) => !d.error)?.id ?? "";
    if (!s.templates?.some((t) => t.name === this.template)) this.defaults(s.templates?.[0]?.name ?? "");
    this.files = files ?? [];
    this.updateTasks(tasks ?? []);
    this.orphans = orphans ?? [];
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

  suggestionAPI<T>(path: string): Promise<T> {
    return this.api<T>(path);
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
      if (path === "local/delete") await this.loadMergeSuggestions();
    });
  }
  download(quant: string) {
    const { repo, sha } = this.repo!;
    return this.queue("download", { repo, sha, quant, dir: this.dir, mmproj: this.mmproj });
  }
  cancel(id: string, discard = false) {
    return this.run(async () => {
      await this.api("tasks/" + encodeURIComponent(id) + "/cancel", { discard });
      await this.refresh();
    });
  }
  pause(id: string) {
    return this.run(async () => {
      await this.api("tasks/" + encodeURIComponent(id) + "/pause", {});
      await this.refresh();
    });
  }
  resume(id: string, revision = "") {
    return this.run(async () => {
      try {
        await this.api("tasks/" + encodeURIComponent(id) + "/resume", { revision });
        this.revisionPrompt = undefined;
        await this.refresh();
      } catch (error) {
        if (error instanceof ManagerError && error.code === "repo_revision_changed") {
          this.revisionPrompt = { id, sha: String(error.details?.latestSHA ?? "latest") };
          return;
        }
        throw error;
      }
    });
  }
  deleteOrphan(path: string) {
    return this.run(async () => { await this.api("orphans/delete", { path }); await this.refresh(); });
  }
  retryMove(id: string) {
    return this.run(async () => { await this.api("tasks/" + encodeURIComponent(id) + "/retry", {}); await this.refresh(); });
  }
  finishMove(id: string) {
    return this.run(async () => { await this.api("tasks/" + encodeURIComponent(id) + "/finish-move", {}); await this.refresh(); });
  }
  previewMerge(canonical: string, others: string[]) {
    return this.run(async () => {
      this.mergeRequest = { canonical, others };
      this.mergePreview = await this.api<MergePreview>("merge/preview", this.mergeRequest);
    });
  }
  applyMerge() {
    if (!this.mergeRequest || !this.mergePreview) return;
    return this.run(async () => {
      const task = await this.api<Task>("merge/apply", { ...this.mergeRequest, configSha: this.mergePreview!.configSha, planSha: this.mergePreview!.planSha });
      this.mergePreview = undefined;
      this.mergeRequest = undefined;
      this.tab = "tasks";
      this.updateTasks([task, ...this.tasks.filter((item) => item.id !== task.id)]);
      await this.refresh();
      await this.loadMergeSuggestions();
    });
  }

  open(action: Action, file: Local, target = "") {
    this.close();
    this.notice = "";
    this.selected = file;
    this.action = action;
    this.target = target;
    this.name = suggestedName(file.path);
    this.projector = this.reasoning = this.aliases = this.reasoningOffAliases = "";
    this.modelInfo = undefined;
    this.compatibleProjectors = [];
    this.contextAutomatic = true;
    this.ctx = 0;
    this.contextEstimate = undefined;
    this.contextPerSlot = 0;
    this.contextSequences = 1;
    this.contextError = "";
    this.gpu = "";
    this.gpuPools = {};
    this.gpuPoolUnits = {};
    if (action === "register") void this.inspectRegistration();
  }
  inspectRegistration() {
    const target = this.registration;
    if (!target || this.action !== "register") return;
    const snapshot = JSON.stringify(target);
    return this.run(async () => {
      const info = await this.api<LocalModelInfo>("register/inspect", target);
      if (snapshot !== JSON.stringify(this.registration)) return;
      this.modelInfo = info;
      this.compatibleProjectors = info.projectors;
      this.projector = info.projectorDefault ?? "";
      this.reasoning = "";
    });
  }
  close() {
    this.action = this.selected = this.plan = this.checkedContext = undefined;
    this.error = "";
  }
  preview() {
    return this.run(async () => {
      this.plan = await this.api<Plan>("register/preview", this.body);
      this.ctx = this.plan.ctx;
      this.contextEstimate = this.plan.estimate;
      this.contextPerSlot = this.plan.ctxPerSlot;
      this.contextSequences = this.plan.sequences;
    });
  }
  calculateContext() {
    if (!this.contextAutomatic || !this.registration || !this.tpl ||
      !this.tpl.kvTypes.includes(this.kv) || !Number.isInteger(this.reserve) || this.reserve < 0 || this.reserve > 100) return;
    const snapshot = JSON.stringify({ ...this.body, name: "" });
    const request = ++this.contextRequest;
    this.contextError = "";
    this.autoContextPending = true;
    return (async () => {
      try {
      const plan = await this.api<Plan>("register/context", this.body);
      if (request === this.contextRequest && this.contextAutomatic && snapshot === JSON.stringify({ ...this.body, name: "" })) {
        this.ctx = plan.ctx;
        this.contextEstimate = plan.estimate;
        this.contextPerSlot = plan.ctxPerSlot;
        this.contextSequences = plan.sequences;
      }
      } catch (e) {
        if (request === this.contextRequest) {
          this.contextError = e instanceof ManagerError && e.code === "gpu_capacity_insufficient"
            ? "Model does not fit on the selected GPU. Reduce the memory requirement or choose another GPU."
            : e instanceof Error ? e.message : "Could not calculate context.";
          this.fail(e);
        }
      } finally {
        if (request === this.contextRequest) this.autoContextPending = false;
      }
    })();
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
      await this.loadMergeSuggestions();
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
      await this.loadMergeSuggestions();
    });
  }
}
