// app/api/squad/roles/[name]/route.ts — BFF role-authoring-detail proxy (ISI-4002, ADR-0016).
//
// GET-ONLY. Proxies the apiserver's per-kind authoring-spec read
// (GET /api/squad/roles/{name}, fleetlist.go) — the compose WRITE wire shape the
// Compose EDIT form hydrates from so opening a role shows its real spec and a PUT
// does not blow it away (the empty-form-on-edit bug, ISI-3985). Scoping is AUTHORITATIVE
// server-side: a tenant resolves {name} in their own squad; a fleet admin appends
// ?team={teamUid} to select the squad namespace (the same act-as-team selector ISI-3955
// reuses for writes). A miss/foreign name is existence-hiding (404, never 403). This route
// forwards the caller's session identity + the ?team= selector and surfaces the response
// VERBATIM. PUT is NOT routed (ISI-8083): /api/squad/* is the READ
// namespace - the Role write seam is the compose proxy
// (app/api/compose/[kind]/[name]/route.ts -> apiserver /api/roles/{name},
// the ISI-5359 merge-PUT); a PUT here would 405 at the apiserver.
// POST/PATCH/DELETE = 405.

import type { NextRequest } from "next/server";
import { proxyJson } from "@/lib/bff";

export const dynamic = "force-dynamic";
export const runtime = "nodejs";
export const fetchCache = "force-no-store";

export async function GET(
  req: NextRequest,
  { params }: { params: Promise<{ name: string }> },
): Promise<Response> {
  const name = encodeURIComponent((await params).name);
  const team = req.nextUrl.searchParams.get("team");
  const qs = team ? `?team=${encodeURIComponent(team)}` : "";
  return proxyJson(req, `/api/squad/roles/${name}${qs}`);
}
