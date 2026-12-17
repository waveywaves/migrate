import { httpRouter, httpActionGeneric } from "convex/server";

const http = httpRouter();
http.route({
  method: "GET",
  path: "/m2sh-probe",
  handler: httpActionGeneric(() => new Response("m2sh site ready")),
});
export default http;
