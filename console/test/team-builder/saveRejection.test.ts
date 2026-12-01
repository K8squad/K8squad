import { describe, expect, it } from "vitest";

import { parseSaveRejection } from "@/lib/team-builder/saveRejection";

/**
 * ISI-8075 (redlines ISI-8073 Rev 2): the banner parses the webhook's own
 * rejection. Fixtures quote validator_orgchart.go message formats verbatim,
 * wrapped the way the apiserver surfaces them (admission denial joined into
 * a Kubernetes Status message). The client never re-implements the rules —
 * it maps the server's words; these tests pin that mapping for all 7 cases
 * (5 backend rules + flat-team + fallback).
 */
const DENIED = 'admission webhook "team.kb.io" denied the request: ';

describe("parseSaveRejection", () => {
  it("maps rule 1: an edge that points outside the team's composition", () => {
    const rejection = parseSaveRejection(
      DENIED +
        'spec.agents: Invalid value: "qa": Role qa reports to dev, which is not part of this team\'s composition; add an Agent holding that Role or fix the edge',
    );
    expect(rejection.matched).toBe(true);
    expect(rejection.rows).toHaveLength(1);
    expect(rejection.rows[0]).toMatchObject({
      ruleId: "edge-not-on-team",
      rule: 1,
      node: "qa",
      context: "reports to dev",
    });
    // no process rule in the set -> the optionality line must show
    expect(rejection.processesOptional).toBe(true);
  });

  it("maps rule 2: no root at all (a pure cycle)", () => {
    const rejection = parseSaveRejection(
      DENIED +
        "team hierarchy has no root: every Role reports to someone (a cycle); break the cycle or point the chain at the CEO role",
    );
    expect(rejection.rows[0]).toMatchObject({
      ruleId: "single-root",
      rule: 2,
      node: null,
    });
    expect(rejection.processesOptional).toBe(true);
  });

  it("maps rule 2: multiple roots, naming them", () => {
    const rejection = parseSaveRejection(
      DENIED +
        "team hierarchy must have exactly one root (the CEO role), found 2: ceo, vp; set spec.reportsTo on the extra roots",
    );
    expect(rejection.rows[0]).toMatchObject({
      ruleId: "single-root",
      rule: 2,
      node: "ceo, vp",
      context: "found 2 roots",
    });
  });

  it("maps rule 3: a cyclic hierarchy with the offending role", () => {
    const rejection = parseSaveRejection(
      DENIED +
        "team hierarchy is cyclic starting at Role b; break the reportsTo cycle",
    );
    expect(rejection.rows[0]).toMatchObject({
      ruleId: "acyclic",
      rule: 3,
      node: "b",
    });
  });

  it("maps rule 4: a process stage naming a role outside the team", () => {
    const rejection = parseSaveRejection(
      DENIED +
        'spec.agents: Invalid value: "pm": Role pm process stage "review" names Role qa, which is not part of this team\'s composition; fix roleRef or add an Agent holding that Role',
    );
    expect(rejection.rows[0]).toMatchObject({
      ruleId: "process-roles-in-team",
      rule: 4,
      node: "pm",
    });
    // a process rule fired -> no optionality line
    expect(rejection.processesOptional).toBe(false);
  });

  it("maps rule 5: a delegation cycle (the server-only rule with no client mirror)", () => {
    const rejection = parseSaveRejection(
      DENIED +
        "manager process delegation is cyclic (cycle passes through Role pm); remove the stage that delegates back",
    );
    expect(rejection.rows[0]).toMatchObject({
      ruleId: "delegation-cycle",
      rule: 5,
      node: "pm",
    });
    expect(rejection.processesOptional).toBe(false);
  });

  it("maps the flat-team no-root case", () => {
    const rejection = parseSaveRejection(
      DENIED +
        "flat team has no reports-to edges and no identifiable root (no unique coordinator, no 'ceo' Role, more than one Role); set spec.reportsTo on the non-root Roles",
    );
    expect(rejection.rows[0]).toMatchObject({
      ruleId: "flat-team-no-root",
      rule: null,
      node: null,
    });
    expect(rejection.processesOptional).toBe(true);
  });

  it("falls back to one row carrying the server's words when nothing matches", () => {
    const rejection = parseSaveRejection(
      DENIED + "something novel the parser has never seen",
    );
    expect(rejection.matched).toBe(false);
    expect(rejection.rows).toHaveLength(1);
    expect(rejection.rows[0]?.ruleId).toBe("unknown");
    expect(rejection.rows[0]?.detail).toContain("something novel");
  });

  it("reads the denial out of a Kubernetes Status JSON body (the BFF shape)", () => {
    const rejection = parseSaveRejection(
      JSON.stringify({
        kind: "Status",
        status: "Failure",
        message:
          DENIED +
          "team hierarchy is cyclic starting at Role a; break the reportsTo cycle",
        reason: "Invalid",
      }),
    );
    expect(rejection.matched).toBe(true);
    expect(rejection.rows[0]).toMatchObject({ ruleId: "acyclic", node: "a" });
  });

  it("renders one row per failed rule when several fire at once", () => {
    const rejection = parseSaveRejection(
      DENIED +
        "Role qa reports to dev, which is not part of this team's composition; add an Agent holding that Role or fix the edge, " +
        "team hierarchy is cyclic starting at Role qa; break the reportsTo cycle",
    );
    expect(rejection.rows).toHaveLength(2);
    expect(rejection.rows.map((row) => row.ruleId)).toEqual([
      "edge-not-on-team",
      "acyclic",
    ]);
  });

  it("does not duplicate the same denial text", () => {
    const text =
      DENIED +
      "manager process delegation is cyclic (cycle passes through Role pm); remove the stage that delegates back";
    const rejection = parseSaveRejection(text + ", " + text);
    expect(rejection.rows).toHaveLength(1);
  });

  it("handles an empty body without throwing", () => {
    const rejection = parseSaveRejection("");
    expect(rejection.matched).toBe(false);
    expect(rejection.rows[0]?.detail).toBe("The server rejected the save.");
  });
});
