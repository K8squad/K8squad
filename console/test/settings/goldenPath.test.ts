import { describe, it, expect } from "vitest";
import {
  buildProjectPutBody,
  DEFAULT_GOLDEN_PATH_LIMITS,
  goldenPathAtCeiling,
  goldenPathCounterTone,
  goldenPathLimits,
  goldenPathRuleError,
  moveGoldenPathRule,
  normalizeGoldenPath,
  type GoldenPathRule,
  type ProjectDetail,
  type ProjectSettings,
} from "@/lib/projectSettings";

// ISI-8436 (parent ISI-8427): the pure derivations behind the "Agent rules"
// (golden path) settings card — the caps resolver, the per-rule / count
// validation, the keyboard reorder, the persistence normaliser, and the
// full-spec compose-PUT round-trip (a golden-path save must never wipe
// repo/sync/goals/egress/docs, and an unrelated save must round-trip the rules).

const rule = (id: string, text: string, enabled = true): GoldenPathRule => ({
  id,
  text,
  enabled,
});

describe("goldenPathLimits — server caps with recommended fallback", () => {
  const base: ProjectSettings = {
    project: { name: "p", namespace: "n" },
    repo: {
      url: "",
      ref: "",
      provider: "github",
      syncEnabled: false,
      pollIntervalSeconds: 0,
      reflectOutbound: false,
    },
    auth: {
      connected: false,
      credentialSecretRefName: "",
      lastTest: "untested",
    },
    canEdit: true,
  };
  it("falls back to the recommended defaults when unset", () => {
    expect(goldenPathLimits(base)).toEqual(DEFAULT_GOLDEN_PATH_LIMITS);
    expect(DEFAULT_GOLDEN_PATH_LIMITS).toEqual({ maxRules: 20, maxLen: 300 });
  });
  it("mirrors the server constants when the projection carries them", () => {
    expect(
      goldenPathLimits({
        ...base,
        goldenPathLimits: { maxRules: 5, maxLen: 80 },
      }),
    ).toEqual({ maxRules: 5, maxLen: 80 });
  });
});

describe("goldenPathCounterTone — amber near, red over", () => {
  it("ok well under the cap", () => {
    expect(goldenPathCounterTone(10, 300)).toBe("ok");
  });
  it("warn from 90% of the cap", () => {
    expect(goldenPathCounterTone(270, 300)).toBe("warn"); // floor(300*0.9)=270
    expect(goldenPathCounterTone(269, 300)).toBe("ok");
  });
  it("bad once over the cap", () => {
    expect(goldenPathCounterTone(301, 300)).toBe("bad");
  });
});

describe("goldenPathRuleError — per-rule validation", () => {
  it("empty / whitespace is not saveable", () => {
    expect(goldenPathRuleError("", 300)).toBe("A rule can't be empty.");
    expect(goldenPathRuleError("   ", 300)).toBe("A rule can't be empty.");
  });
  it("over the length cap returns the trim-to-save copy", () => {
    expect(goldenPathRuleError("x".repeat(301), 300)).toBe(
      "Rule exceeds 300 characters — trim it to save.",
    );
  });
  it("a normal rule is saveable (null)", () => {
    expect(goldenPathRuleError("run the tests", 300)).toBeNull();
  });
});

describe("goldenPathAtCeiling — count cap", () => {
  const limits = { maxRules: 2, maxLen: 300 };
  it("false below the ceiling", () => {
    expect(goldenPathAtCeiling([rule("a", "x")], limits)).toBe(false);
  });
  it("true at (and beyond) the ceiling", () => {
    expect(goldenPathAtCeiling([rule("a", "x"), rule("b", "y")], limits)).toBe(
      true,
    );
  });
});

describe("moveGoldenPathRule — keyboard reorder (pure)", () => {
  const rules = [rule("a", "1"), rule("b", "2"), rule("c", "3")];
  it("moves down", () => {
    expect(moveGoldenPathRule(rules, 0, 1).map((r) => r.id)).toEqual([
      "b",
      "a",
      "c",
    ]);
  });
  it("moves up", () => {
    expect(moveGoldenPathRule(rules, 2, -1).map((r) => r.id)).toEqual([
      "a",
      "c",
      "b",
    ]);
  });
  it("is a no-op (same ref) off either end", () => {
    expect(moveGoldenPathRule(rules, 0, -1)).toBe(rules);
    expect(moveGoldenPathRule(rules, 2, 1)).toBe(rules);
  });
  it("does not mutate the input", () => {
    const copy = [...rules];
    moveGoldenPathRule(rules, 0, 1);
    expect(rules).toEqual(copy);
  });
});

describe("normalizeGoldenPath — trim, drop empty, cap count", () => {
  it("trims text and drops empty rules", () => {
    const out = normalizeGoldenPath(
      [rule("a", "  keep  "), rule("b", "   "), rule("c", "x")],
      DEFAULT_GOLDEN_PATH_LIMITS,
    );
    expect(out.map((r) => [r.id, r.text])).toEqual([
      ["a", "keep"],
      ["c", "x"],
    ]);
  });
  it("caps the count to maxRules", () => {
    const many = Array.from({ length: 5 }, (_, i) =>
      rule(`r${i}`, `rule ${i}`),
    );
    expect(
      normalizeGoldenPath(many, { maxRules: 3, maxLen: 300 }),
    ).toHaveLength(3);
  });
});

describe("buildProjectPutBody — golden-path round-trip (full-replace safety)", () => {
  const detail: ProjectDetail = {
    name: "proj",
    repo: { url: "https://github.com/org/repo", ref: "main" },
    goals: ["ship"],
    goldenPath: [rule("a", "existing rule")],
  };

  it("round-trips existing rules when the overlay omits them", () => {
    const body = buildProjectPutBody(detail, { repoUrl: detail.repo.url });
    expect(body.goldenPath).toEqual([
      { id: "a", text: "existing rule", enabled: true },
    ]);
    // ...and still preserves goals (the usual full-spec safety).
    expect(body.goals).toEqual(["ship"]);
  });

  it("an overlay replaces the ruleset and trims/drops empties", () => {
    const body = buildProjectPutBody(detail, {
      repoUrl: detail.repo.url,
      goldenPath: [
        rule("b", "  new  "),
        rule("c", "   "),
        rule("d", "x", false),
      ],
    });
    expect(body.goldenPath).toEqual([
      { id: "b", text: "new", enabled: true },
      { id: "d", text: "x", enabled: false },
    ]);
  });

  it("an empty overlay clears the rules (field omitted ⇒ backend omitempty)", () => {
    const body = buildProjectPutBody(detail, {
      repoUrl: detail.repo.url,
      goldenPath: [],
    });
    expect(body.goldenPath).toBeUndefined();
  });

  it("a docs-only save does not drop the existing golden path", () => {
    const body = buildProjectPutBody(detail, {
      repoUrl: detail.repo.url,
      docs: { conventions: "be nice", archDocRefs: [] },
    });
    expect(body.goldenPath).toEqual([
      { id: "a", text: "existing rule", enabled: true },
    ]);
    expect(body.conventions).toBe("be nice");
  });
});
