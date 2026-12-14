import { defineSchema, defineTable } from "convex/server";
import { v } from "convex/values";

export default defineSchema({
  notes: defineTable({tenantId: v.string(), text: v.string(), catalogKey: v.string()}).index("by_tenant", ["tenantId"]),
  catalog: defineTable({key: v.string(), revision: v.string()}).index("by_key", ["key"]),
  handoffs: defineTable({
    tenant: v.string(), peer: v.string(), id: v.string(), phase: v.string(), bundle: v.optional(v.any()),
    verifiedRows: v.optional(v.number()),
  }).index("by_tenant", ["tenant"]),
});
