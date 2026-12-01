// app/compose/page.tsx — the Compose nav node (story 8.5 / UX screen 04-compose-crd, ISI-2901).
//
// The thin App Router entry for the CRD authoring surface. The screen itself (kind selector +
// typed create/edit forms for Team/Project/Agent/Role/Skill) is a client component that writes
// through the BFF (/api/compose → apiserver CRD-apply write surface, ISI-3198). RBAC is enforced
// upstream by the apiserver's write-tier membership gate (§13 choke point): a viewer's apply is a
// 403 and Team creation is admin-only — the form surfaces the server's verdict verbatim rather
// than pre-authorizing in the browser.

// ISI-8049: team EDIT moved to the Team Builder (/agents-team, ISI-8019/8022). Old deep
// links (/compose?kind=teams&mode=edit[&name=…]) 307 there so bookmarks and muscle-memory
// land on the canonical 4-tab editor; team CREATE stays here (admin-only CRD apply).
// Courtesy bridge in the same spirit as the retired /teams route — temporary (307) on purpose.

import { Suspense } from "react";
import { redirect } from "next/navigation";

import { ComposeScreen } from "@/components/compose/ComposeScreen";

export const dynamic = "force-dynamic";

export default async function ComposePage({
  searchParams,
}: {
  searchParams: Promise<{ kind?: string; mode?: string; name?: string }>;
}) {
  const { kind, mode, name } = await searchParams;
  if (kind === "teams" && mode === "edit") {
    redirect(
      name
        ? `/agents-team?team=${encodeURIComponent(name)}&tab=hierarchy`
        : "/agents-team?tab=hierarchy",
    );
  }
  // ComposeScreen reads deep-link params via useSearchParams (ISI-3554) — Next requires a Suspense
  // boundary around a client component that reads the query string.
  return (
    <Suspense fallback={<div className="compose" aria-busy="true" />}>
      <ComposeScreen />
    </Suspense>
  );
}
