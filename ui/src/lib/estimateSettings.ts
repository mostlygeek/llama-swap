import type { Placement, Template } from "./manager";

export function estimateFieldErrors(template: Template, ctx: number, kv: string, policy: Placement["policy"], reserve: number): string[] {
  const errors: string[] = [];
  if (!Number.isInteger(ctx) || ctx < 512 || ctx > template.maxCtx)
    errors.push(`Context must be an integer between 512 and ${template.maxCtx.toLocaleString()}.`);
  if (!template.kvTypes.includes(kv)) errors.push("Select a KV cache type supported by the template.");
  if (policy !== "manual" && (!Number.isInteger(reserve) || reserve < 0 || reserve > 100))
    errors.push("VRAM reserve must be an integer between 0 and 100%.");
  return errors;
}

export function reserveDescription(policy: Placement["policy"], reserve: number): string {
  if (policy === "balanced" && Number.isInteger(reserve) && reserve >= 0 && reserve <= 100) {
    const effective = Math.max(reserve, 15);
    return reserve < effective
      ? `${reserve}% selected → ${effective}% applied for Balanced. Applies to automatic moves only.`
      : `${effective}% applied for Balanced. Applies to automatic moves only.`;
  }
  return "Headroom for extra GPU allocations. Applies to automatic moves only.";
}
