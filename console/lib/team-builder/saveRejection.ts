/**
 * Team Builder save-rejection parser — ISI-8075 (redlines ISI-8073 Rev 2).
 *
 * The client Save gate (engine.ts) checks 3 invariants; the backend webhook
 * (internal/webhook/v1alpha1/validator_orgchart.go) enforces 5, plus the
 * flat-team "no identifiable root" case. Rules 1/5 and the flat-team case
 * have NO client mirror — the gate can be all-green and the server still
 * reject the save. This module parses the server's rejection (the webhook's
 * field.ErrorList, as surfaced verbatim by the squad BFF merge-PUT) into one
 * guided row per failed rule so the shell banner can report the rejection
 * faithfully. It deliberately does NOT re-implement any rule: it only maps
 * the server's own words. Pure — no I/O, safe in render and in tests.
 */

/**
 * The server-side failure cases this parser maps (validator_orgchart.go).
 * Numbers match the backend rule order; "flat-team-no-root" and "unknown"
 * are the non-numbered cases from the spec table.
 */
export type ServerRuleId =
  | "edge-not-on-team"
  | "single-root"
  | "acyclic"
  | "process-roles-in-team"
  | "delegation-cycle"
  | "flat-team-no-root"
  | "unknown";

/** One guided row in the save-failure banner. */
export interface SaveRejectionRow {
  /** Which server case this row is (drives the Fix -> tab). */
  ruleId: ServerRuleId;
  /** Backend rule number 1-5; null for flat-team / fallback rows. */
  rule: number | null;
  /** Plain-language statement of the rule (spec copy). */
  ruleText: string;
  /** Named offending role when the server names one. */
  node: string | null;
  /** Extra plain context (e.g. the manager the edge points at). */
  context: string | null;
  /** The raw server text this row was parsed from (evidence). */
  detail: string;
}

/** The parsed banner payload. */
export interface SaveRejection {
  rows: SaveRejectionRow[];
  /**
   * True when the failure set contains no process rule (4/5) — the banner
   * then shows "Processes are optional — that is not why this failed."
   */
  processesOptional: boolean;
  /** False when nothing matched — rows carries a single fallback row. */
  matched: boolean;
}

const RULE_TEXT: Record<ServerRuleId, string> = {
  "edge-not-on-team":
    "Every manager edge must resolve inside the team's composition.",
  "single-root": "The team must have exactly one root — the CEO role.",
  acyclic: "The reporting hierarchy must be acyclic.",
  "process-roles-in-team": "Every process stage must name a role in the team.",
  "delegation-cycle":
    "Manager process delegation must not cycle back to the delegating role.",
  "flat-team-no-root":
    "A flat team needs an identifiable root to build the chart from.",
  unknown: "The server rejected this team.",
};

interface RulePattern {
  ruleId: Exclude<ServerRuleId, "unknown">;
  rule: number | null;
  pattern: RegExp;
  node: (match: RegExpExecArray) => string | null;
  context: (match: RegExpExecArray) => string | null;
}

// The patterns quote the validator's own message formats verbatim
// (validator_orgchart.go) so the mapping cannot drift from the backend copy.
// Order matters: rule 4 (process stage) is matched before rule 1 because
// both end in "which is not part of this team's composition".
const PATTERNS: RulePattern[] = [
  {
    ruleId: "process-roles-in-team",
    rule: 4,
    pattern:
      /Role ([^\s,;]+) process stage "([^"]*)" names Role ([^\s,;]+), which is not part of this team's composition/g,
    node: (m) => m[1] ?? null,
    context: (m) => 'stage "' + (m[2] ?? "") + '" names ' + (m[3] ?? ""),
  },
  {
    ruleId: "edge-not-on-team",
    rule: 1,
    pattern:
      /Role ([^\s,;]+) reports to ([^\s,;]+), which is not part of this team's composition/g,
    node: (m) => m[1] ?? null,
    context: (m) => "reports to " + (m[2] ?? ""),
  },
  {
    ruleId: "single-root",
    rule: 2,
    pattern:
      /team hierarchy must have exactly one root \(the CEO role\), found (\d+): ([^;]+)/g,
    node: (m) => (m[2] ?? "").trim() || null,
    context: (m) => "found " + (m[1] ?? "") + " roots",
  },
  {
    ruleId: "single-root",
    rule: 2,
    pattern: /team hierarchy has no root: every Role reports to someone/g,
    node: () => null,
    context: () => "every role reports to someone (a cycle)",
  },
  {
    ruleId: "acyclic",
    rule: 3,
    pattern: /team hierarchy is cyclic starting at Role ([^\s,;]+)/g,
    node: (m) => m[1] ?? null,
    context: () => "break the reportsTo cycle",
  },
  {
    ruleId: "delegation-cycle",
    rule: 5,
    pattern:
      /manager process delegation is cyclic \(cycle passes through Role ([^\s,;)]+)\)/g,
    node: (m) => m[1] ?? null,
    context: () => "remove the stage that delegates back",
  },
  {
    ruleId: "flat-team-no-root",
    rule: null,
    pattern: /flat team has no reports-to edges and no identifiable root/g,
    node: () => null,
    context: () => "no unique coordinator, no 'ceo' Role, more than one Role",
  },
];

/**
 * Pull the human-readable text out of a rejection body. The BFF surfaces the
 * apiserver response verbatim: usually a Kubernetes Status JSON whose
 * "message" carries the webhook denial (field.ErrorList joined), sometimes
 * a plain {"error": "..."} envelope, sometimes bare text. Never throws.
 */
function rejectionText(detail: string): string {
  const raw = (detail ?? "").trim();
  if (!raw) return "";
  try {
    const parsed: unknown = JSON.parse(raw);
    if (parsed != null && typeof parsed === "object") {
      const record = parsed as Record<string, unknown>;
      for (const key of ["message", "error", "reason"]) {
        const value = record[key];
        if (typeof value === "string" && value.trim()) return value;
        if (Array.isArray(value)) {
          const joined = value
            .map((item) => (typeof item === "string" ? item : ""))
            .filter(Boolean)
            .join("; ");
          if (joined) return joined;
        }
      }
    }
  } catch {
    // not JSON — use the raw body
  }
  return raw;
}

const PROCESS_RULES: ReadonlySet<ServerRuleId> = new Set([
  "process-roles-in-team",
  "delegation-cycle",
]);

/**
 * Parse a save rejection into guided rows. Pure: same text in, same rows out.
 * Unmatched text falls back to a single row carrying the server's words so
 * the banner is never opaque.
 */
export function parseSaveRejection(detail: string): SaveRejection {
  const text = rejectionText(detail);
  const rows: SaveRejectionRow[] = [];
  const seen = new Set<string>();

  if (text) {
    for (const spec of PATTERNS) {
      const pattern = new RegExp(spec.pattern.source, spec.pattern.flags);
      let match: RegExpExecArray | null;
      while ((match = pattern.exec(text)) !== null) {
        const node = spec.node(match);
        const context = spec.context(match);
        const key = spec.ruleId + "|" + (node ?? "") + "|" + (context ?? "");
        if (seen.has(key)) continue; // the same denial text twice
        seen.add(key);
        rows.push({
          ruleId: spec.ruleId,
          rule: spec.rule,
          ruleText: RULE_TEXT[spec.ruleId],
          node,
          context,
          detail: match[0],
        });
      }
    }
  }

  const matched = rows.length > 0;
  if (!matched) {
    rows.push({
      ruleId: "unknown",
      rule: null,
      ruleText: RULE_TEXT.unknown,
      node: null,
      context: null,
      detail: text ? text.slice(0, 300) : "The server rejected the save.",
    });
  }

  return {
    rows,
    processesOptional: !rows.some((row) => PROCESS_RULES.has(row.ruleId)),
    matched,
  };
}
