// Test entrypoints are internal. No client is trusted to declare its own tenant.
import {internalMutationGeneric as mutation,internalQueryGeneric as query,anyApi} from "convex/server";
import {v} from "convex/values";
import {assertOwner} from "./tenantMove.js";

export const seedCatalog=mutation({args:{revision:v.string()},handler:async(ctx,{revision})=>{
  const old=await ctx.db.query("catalog").unique();
  if (old) await ctx.db.patch(old._id,{revision});
  else await ctx.db.insert("catalog",{key:"standard",revision});
}});
export const add=mutation({args:{tenant:v.string(),text:v.string()},handler:async(ctx,{tenant,text})=>{
  await assertOwner(ctx,tenant);
  return ctx.db.insert("notes",{tenantId:tenant,text,catalogKey:"standard"});
}});
export const edit=mutation({args:{id:v.id("notes"),text:v.string()},handler:async(ctx,{id,text})=>{
  const row=await ctx.db.get(id); await assertOwner(ctx,row.tenantId);
  await ctx.db.patch(id,{text});
}});
export const remove=mutation({args:{id:v.id("notes")},handler:async(ctx,{id})=>{
  const row=await ctx.db.get(id); await assertOwner(ctx,row.tenantId); await ctx.db.delete(id);
}});
export const schedule=mutation({args:{id:v.id("notes"),text:v.string()},handler:(ctx,args)=>
  ctx.scheduler.runAfter(0,anyApi.fixture.edit,args)
});
export const jobState=query({args:{id:v.id("_scheduled_functions")},handler:async(ctx,{id})=>
  (await ctx.db.system.get(id))?.state.kind
});
export const get=query({args:{id:v.id("notes")},handler:async(ctx,{id})=>{
  const row=await ctx.db.get(id);
  if (row) await assertOwner(ctx,row.tenantId);
  return row;
}});
