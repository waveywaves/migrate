import { internalActionGeneric, internalMutationGeneric, queryGeneric } from "convex/server";
import { v } from "convex/values";

// Synthetic rehearsal data only. Neither writes nor file reads are public.
export const create = internalMutationGeneric({
  args: {},
  handler: (ctx) => ctx.db.insert("probes", { value: "before" }),
});
export const update = internalMutationGeneric({
  args: { id: v.id("probes") },
  handler: (ctx, { id }) => ctx.db.patch(id, { value: "after" }),
});
export const read = queryGeneric({
  args: { id: v.id("probes") },
  handler: async (ctx, { id }) => (await ctx.db.get(id))?.value ?? null,
});
export const store = internalActionGeneric({
  args: {},
  handler: (ctx) => ctx.storage.store(new Blob(["m2sh rehearsal"])),
});
export const readFile = internalActionGeneric({
  args: { id: v.id("_storage") },
  handler: async (ctx, { id }) => (await ctx.storage.get(id))?.text() ?? null,
});
