// Reference adapter: exactly one bounded, JSON-only tenant table and one
// immutable shared catalog entry. All migration functions are admin/internal.
import {internalMutationGeneric as mutation, internalQueryGeneric as query, queryGeneric as publicQuery} from "convex/server";
import {ConvexError,v} from "convex/values";

const base = {tenant: v.string(), peer: v.string()};
const op = {...base, id: v.string()};
const rows = v.array(v.object({_id:v.id("notes"), _creationTime:v.number(), tenantId:v.string(), text:v.string(), catalogKey:v.string()}));
const schema = v.object({table:v.literal("notes"), rows, shared:v.object({key:v.string(),revision:v.string()})});
const batch = {...op, bundle:schema};
function fail(msg) { throw new Error(msg); }
function role() {
  const r = process.env.TENANT_MOVE_ROLE;
  if (r !== "source" && r !== "target") fail("configure TENANT_MOVE_ROLE");
  return r;
}
function own(r) { if (role() !== r) fail("wrong deployment role"); }
function record(ctx, tenant) {
  return ctx.db.query("handoffs").withIndex("by_tenant", q => q.eq("tenant", tenant)).unique();
}
async function checked(ctx, a) {
  if (!a.peer || a.peer !== process.env.TENANT_MOVE_PEER) fail("peer not configured for this migration");
  const row = await record(ctx, a.tenant);
  if (row && (row.peer !== a.peer || (a.id && a.id !== row.id))) fail("handoff identity mismatch");
  return row;
}
async function catalog(ctx) {
  const ref = await ctx.db.query("catalog").withIndex("by_key", q => q.eq("key","standard")).unique();
  if (!ref) fail("missing shared dependency");
  return {key:ref.key, revision:ref.revision};
}
async function snapshotOf(ctx, tenant) {
  const rows = await ctx.db.query("notes").withIndex("by_tenant", q=>q.eq("tenantId",tenant)).take(101);
  if (rows.length>100 || rows.some(r=>r.catalogKey!=="standard")) fail("unsupported scope");
  const bundle={table:"notes", rows:rows.sort((a,b)=>a._id.localeCompare(b._id)), shared:await catalog(ctx)};
  if (new TextEncoder().encode(JSON.stringify(bundle)).length>128*1024) fail("tenant exceeds adapter limit");
  return bundle;
}
function validate(a, shared) {
  const b=a.bundle;
  if (b.shared.key!==shared.key || b.shared.revision!==shared.revision) throw new ConvexError("SHARED_DEPENDENCY_MISMATCH");
  if (b.rows.length>100 || new TextEncoder().encode(JSON.stringify(b)).length>128*1024 ||
      b.rows.some(r=>r.tenantId!==a.tenant || r.catalogKey!==shared.key) ||
      new Set(b.rows.map(r=>r._id)).size!==b.rows.length) fail("scope mismatch");
}
function sameRow(r,s) {
  return r._id===s._id && r._creationTime===s._creationTime && r.tenantId===s.tenantId &&
    r.text===s.text && r.catalogKey===s.catalogKey;
}
async function requireUnusedIds(ctx, rows) {
  // The tenant index alone would miss a conflicting ID owned by another tenant.
  if ((await Promise.all(rows.map(r=>ctx.db.get(r._id)))).some(Boolean)) fail("destination ID collision");
}
function same(a,b) {
  return a.shared.key===b.shared.key && a.shared.revision===b.shared.revision &&
    a.rows.length===b.rows.length && a.rows.every((r,i)=>sameRow(r,b.rows[i]));
}
export const status=query({args:base,handler:async(ctx,a)=>{
  const r=await checked(ctx,a);
  return {role:role(),phase:r?.phase ?? (role()==="source"?"source":"standby"),id:r?.id ?? "",
    stagedRows:r?.bundle?.rows.length ?? 0,verifiedRows:r?.verifiedRows ?? 0};
}});
export const snapshot=query({args:base,handler:async(ctx,a)=>{
  role(); await checked(ctx,a); return snapshotOf(ctx,a.tenant);
}});
export const stage=mutation({args:batch,handler:async(ctx,a)=>{
  own("target"); const r=await checked(ctx,a);
  if (r && r.phase!=="staged") fail("not stageable");
  const dst=await snapshotOf(ctx,a.tenant);
  validate(a,dst.shared);
  if (dst.rows.length) fail("destination tenant already contains data");
  await requireUnusedIds(ctx,a.bundle.rows);
  if (r) await ctx.db.patch(r._id,{bundle:a.bundle});
  else await ctx.db.insert("handoffs",{...a,phase:"staged"});
}});
export const freeze=mutation({args:op,handler:async(ctx,a)=>{
  own("source"); const r=await checked(ctx,a);
  if (r && r.phase!=="frozen") fail("source already moved");
  await snapshotOf(ctx,a.tenant); // Never fence a tenant we cannot read in one transaction.
  if (!r) await ctx.db.insert("handoffs",{...a,phase:"frozen"});
}});
export const begin=mutation({args:batch,handler:async(ctx,a)=>{
  own("target"); const r=await checked(ctx,a);
  if (!r) fail("prepare first");
  const dst=await snapshotOf(ctx,a.tenant);
  validate(a,dst.shared);
  if (r.phase==="loading" && same(r.bundle,a.bundle)) return {importOwner:false};
  if (r.phase!=="staged" || dst.rows.length) fail("destination is not clean");
  await requireUnusedIds(ctx,a.bundle.rows);
  const baseline=new Map(r.bundle.rows.map(row=>[row._id,row]));
  let inserts=0, updates=0;
  for (const row of a.bundle.rows) {
    const old=baseline.get(row._id);
    if (!old) inserts++;
    else if (!sameRow(old,row)) updates++;
    baseline.delete(row._id);
  }
  await ctx.db.patch(r._id,{phase:"loading",bundle:a.bundle});
  return {importOwner:true,inserts,updates,deletes:baseline.size};
}});
export const activate=mutation({args:op,handler:async(ctx,a)=>{
  own("target"); const r=await checked(ctx,a);
  if (r?.phase==="active") return;
  if (r?.phase!=="loading" || !same(r.bundle,await snapshotOf(ctx,a.tenant))) fail("verification mismatch; target still closed");
  await ctx.db.patch(r._id,{phase:"active",verifiedRows:r.bundle.rows.length,bundle:undefined});
}});
export const publish=mutation({args:op,handler:async(ctx,a)=>{
  own("source"); const r=await checked(ctx,a);
  if (r?.phase==="moved") return;
  if (r?.phase!=="frozen") fail("source not fenced");
  await ctx.db.patch(r._id,{phase:"moved"});
}});

// Call inside the SAME transaction as every tenant read/write or job effect.
export async function assertOwner(ctx, tenant) {
  const r=await record(ctx,tenant);
  if (role()==="source" ? !!r : r?.phase!=="active") fail("tenant is not owned by this deployment");
}
// Called by trusted application bootstrap after it authenticates membership.
// A new connection or a retried job resolves the same persistent assignment.
async function resolveRoute(ctx,tenant) {
  own("source"); const r=await record(ctx,tenant);
  if (!r) return {state:"source",url:process.env.TENANT_SOURCE_ENTRYPOINT || process.env.CONVEX_CLOUD_URL};
  return r.phase==="moved" ? {state:"target",url:process.env.TENANT_TARGET_ENTRYPOINT || r.peer} : {state:"paused",url:null};
}
export const route=query({args:{tenant:v.string()},handler:(ctx,{tenant})=>resolveRoute(ctx,tenant)});
export const bootstrap=publicQuery({args:{},handler:async(ctx)=>{
  const identity=await ctx.auth.getUserIdentity();
  // Configure this project to trust only the intended issuer/audience;
  // org_id must be an issuer-controlled claim, never user-editable metadata.
  if (typeof identity?.org_id!=="string" || !identity.org_id) fail("authenticated organization required");
  return resolveRoute(ctx,identity.org_id);
}});
