"use client";

// components/team-builder/ProcessesView.tsx — Processes tab of the Team Builder
// (ISI-8026, ISI-8022 slice B; wireframes isi-8019-process-{dark,light}).
//
// Presentational by design, like HierarchyView: it consumes the shared
// engine's TeamBuilderRole[] (lib/team-builder) and reports every edit through
// the onSetProcess callback — persistence rides the squad BFF merge-PUT with
// the pre-submit Save gate in slice C. The manager list is every role that is
// a reportsTo target; selecting one opens its ordered pipeline of stage cards
// (editable label + owner roleRef dropdown, drag handle with move-up /
// move-down as the non-drag equivalent, + Add stage, remove). Inline owner
// validation reuses the engine (lib/team-builder/processes):
//   green  — owner is a role in the team
//   amber  — advisory: owner exists but is not a direct report (cross-team,
//            allowed — matches the backend)
//   red    — owner is not a role in the team: blocks Save
// A11y (brief): validation is icon + text + color, never color alone; reorder
// works from the keyboard through the move buttons; prefers-reduced-motion
// and narrow-width collapse are handled in globals.css.
//
// ISI-8082 (redlines ISI-8073 Rev 2.2 B): the stage config is LEGIBLE. Rows
// read "{n} {Stage} → executed by: {Role} ▾" (never "stage / roleRef"); the
// owner field is labelled "Executed by" with the helper "the role that
// performs this step; it must be a role in this team."; the pipeline header
// carries the framing line "the ordered steps this manager delegates, and
// who runs each"; and each manager's empty state shows a WORKED EXAMPLE
// before the user authors their own (Eng Manager + Product Manager
// canonical). The Rev-2 optionality note stays.

import { Fragment, useMemo, useState, type DragEvent } from "react";

import {
  deriveTeamBuilderState,
  moveProcessStep,
  reorderProcessSteps,
  validateProcessOwner,
} from "@/lib/team-builder";
import type { TeamBuilderRole, TeamProcessStep } from "@/lib/team-builder";

export interface ProcessesViewProps {
  /** Roles to render (engine shape — mapped from the squad BFF at the shell). */
  roles: TeamBuilderRole[];
  /** Replace a manager's pipeline (local projection edit; Save lands in slice C). */
  onSetProcess?: (roleId: string, process: TeamProcessStep[]) => void;
  /**
   * Jump to another tab from the guided empty states (ISI-8075): "Seed from
   * template" -> Templates, "Build the tree" -> Hierarchy.
   */
  onGoToTab?: (tab: "hierarchy" | "templates") => void;
}

/**
 * The optionality note (ISI-8075, redlines ISI-8073 Rev 2): no backend rule
 * requires a process to exist — rules 4/5 only fire on a process that is
 * present and wrong. Shown once, at the top of the tab.
 */
function ProcessesOptionalNote() {
  return (
    <p className="team-processes__optional-note" role="note">
      <span aria-hidden="true">ℹ</span> Processes are optional — a team is valid
      with no process at all. Add one when a manager should route work through
      ordered stages.
    </p>
  );
}

type EngineState = ReturnType<typeof deriveTeamBuilderState>;

/** Canonical dropdown value for a role — the key backend roleRefs resolve by. */
function ownerKey(role: TeamBuilderRole): string {
  return role.ref ?? role.slug ?? role.id;
}

/**
 * Worked-example pipelines (ISI-8082, redlines Rev 2.2 B③): shown in a
 * manager's empty state BEFORE the user authors their own. The two canonical
 * examples from the redlines; any other manager gets the Eng Manager shape
 * as the illustration (flagged as an example — the roles are illustrative,
 * the user's team will differ).
 */
const WORKED_EXAMPLES = {
  eng: [
    { stage: "code", role: "Coder" },
    { stage: "review", role: "Code Reviewer" },
    { stage: "test", role: "Test Architect" },
  ],
  product: [
    { stage: "brainstorm", role: "Brainstormer" },
    { stage: "prd", role: "Product Manager" },
    { stage: "architecture", role: "Architect" },
  ],
} as const;

/** The worked example for a manager name (canonical match, else the Eng shape). */
function workedExampleFor(managerName: string) {
  const n = managerName.toLowerCase();
  if (n.includes("product") && n.includes("manager")) {
    return WORKED_EXAMPLES.product;
  }
  return WORKED_EXAMPLES.eng;
}

function WorkedExample({ managerName }: { managerName: string }) {
  const example = workedExampleFor(managerName);
  const canonical =
    managerName.toLowerCase().includes("eng") ||
    managerName.toLowerCase().includes("product");
  return (
    <div className="team-processes__worked-example" role="note">
      <p className="team-processes__worked-example-title">
        A worked pipeline, before you author your own:
      </p>
      <ul className="team-processes__worked-example-stages">
        {example.map((step) => (
          <li key={step.stage}>
            <strong>{step.stage}</strong> → executed by: {step.role}
          </li>
        ))}
      </ul>
      {!canonical && (
        <p className="team-processes__worked-example-hint">
          (example — the stages and roles above are illustrative; pick ones that
          exist in this team)
        </p>
      )}
    </div>
  );
}

interface StageCardProps {
  index: number;
  total: number;
  step: TeamProcessStep;
  state: EngineState;
  manager: TeamBuilderRole;
  roles: TeamBuilderRole[];
  isDropTarget: boolean;
  onUpdate: (index: number, step: TeamProcessStep) => void;
  onRemove: (index: number) => void;
  onMove: (index: number, delta: -1 | 1) => void;
  onDragStart: (index: number) => void;
  onDragOver: (index: number) => void;
  onDrop: (index: number) => void;
  onDragEnd: () => void;
}

function StageCard(p: StageCardProps) {
  const { index, step, state, manager, roles } = p;
  const validation = validateProcessOwner(state, manager, step.roleRef);
  const knownOwnerValue = roles.some((role) => ownerKey(role) === step.roleRef);
  return (
    <li
      className={"stage-card" + (p.isDropTarget ? " stage-card--drop" : "")}
      data-testid={"stage-card-" + index}
      onDragOver={(event: DragEvent<HTMLLIElement>) => {
        event.preventDefault();
        p.onDragOver(index);
      }}
      onDrop={(event: DragEvent<HTMLLIElement>) => {
        event.preventDefault();
        p.onDrop(index);
      }}
    >
      <div className="stage-card__head">
        <span
          className="stage-card__handle"
          title="Drag to reorder"
          aria-hidden="true"
          draggable
          onDragStart={() => p.onDragStart(index)}
          onDragEnd={p.onDragEnd}
        >
          ⠿
        </span>
        <div className="stage-card__actions">
          <button
            type="button"
            onClick={() => p.onMove(index, -1)}
            disabled={index === 0}
            aria-label={"Move stage " + (index + 1) + " up"}
            title="Move up"
          >
            ▲
          </button>
          <button
            type="button"
            onClick={() => p.onMove(index, 1)}
            disabled={index === p.total - 1}
            aria-label={"Move stage " + (index + 1) + " down"}
            title="Move down"
          >
            ▼
          </button>
          <button
            type="button"
            onClick={() => p.onRemove(index)}
            aria-label={"Remove stage " + (index + 1)}
            title="Remove stage"
          >
            ×
          </button>
        </div>
      </div>
      {/*
        ISI-8082 (redlines Rev 2.2 B①): the row reads as a sentence —
        "{n} {Stage} → executed by: {Role} ▾" — never "stage / roleRef".
      */}
      <div className="stage-card__fields">
        <span className="stage-card__num" aria-hidden="true">
          {index + 1}
        </span>
        <input
          className="stage-card__label"
          type="text"
          value={step.stage}
          placeholder="stage name"
          aria-label={"Stage " + (index + 1) + " label"}
          onChange={(event) =>
            p.onUpdate(index, { ...step, stage: event.target.value })
          }
        />
        <span className="stage-card__arrow" aria-hidden="true">
          →
        </span>
        <label className="stage-card__owner-label">
          <span className="stage-card__owner-label-text">executed by:</span>
          <select
            className="stage-card__owner"
            value={step.roleRef}
            aria-label={"Stage " + (index + 1) + " executed-by role"}
            onChange={(event) =>
              p.onUpdate(index, { ...step, roleRef: event.target.value })
            }
          >
            <option value="" disabled>
              — pick a role —
            </option>
            {step.roleRef !== "" && !knownOwnerValue && (
              <option value={step.roleRef}>{step.roleRef} (current)</option>
            )}
            {roles.map((role) => (
              <option key={role.id} value={ownerKey(role)}>
                {role.name}
              </option>
            ))}
          </select>
        </label>
      </div>
      {/*
        ISI-8082 (redlines Rev 2.2 B②): the helper under the owner dropdown —
        ties the field to the process-roles-resolve invariant.
      */}
      <p className="stage-card__owner-helper">
        the role that performs this step; it must be a role in this team.
      </p>
      <div
        className={
          "stage-card__validation stage-card__validation--" + validation.status
        }
        role="status"
      >
        <span className="stage-card__validation-icon" aria-hidden="true">
          {validation.status === "valid"
            ? "✓"
            : validation.status === "advisory"
              ? "⚠"
              : "✕"}
        </span>
        <span className="stage-card__validation-text">
          {validation.message}
        </span>
        <span className="stage-card__validation-state">
          {validation.status === "valid"
            ? "valid"
            : validation.status === "advisory"
              ? "cross-team"
              : "blocks Save"}
        </span>
      </div>
    </li>
  );
}

/** Engine-driven per-manager pipeline editor (wireframe isi-8019-process). */
export function ProcessesView({
  roles,
  onSetProcess,
  onGoToTab,
}: ProcessesViewProps) {
  const state = useMemo(() => deriveTeamBuilderState(roles), [roles]);

  // Managers: every role that is a reportsTo target, in roster order.
  const managers = useMemo(() => {
    const managerIds = new Set<string>();
    for (const role of state.roles) {
      const manager = state.managerOf(role);
      if (manager) managerIds.add(manager.id);
    }
    return state.roles.filter((role) => managerIds.has(role.id));
  }, [state]);

  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [dragFrom, setDragFrom] = useState<number | null>(null);
  const [dropTarget, setDropTarget] = useState<number | null>(null);

  const selected = managers.find((m) => m.id === selectedId) ?? managers[0];
  const steps = useMemo<TeamProcessStep[]>(
    () => selected?.process ?? [],
    [selected],
  );

  const validationCounts = useMemo(() => {
    let invalid = 0;
    let advisory = 0;
    if (selected) {
      for (const step of steps) {
        const status = validateProcessOwner(
          state,
          selected,
          step.roleRef,
        ).status;
        if (status === "invalid") invalid += 1;
        else if (status === "advisory") advisory += 1;
      }
    }
    return { invalid, advisory };
  }, [state, selected, steps]);

  if (managers.length === 0) {
    return (
      <div className="team-processes-wrap">
        <ProcessesOptionalNote />
        <section className="team-processes" aria-label="Processes">
          <div className="team-processes__empty team-processes__empty--guided">
            <h2>No managers yet</h2>
            <p>
              A manager is any role at least one role reports to. Build the
              reporting tree in the Hierarchy tab first — managers appear here
              as soon as they have direct reports. A team without processes is
              still valid.
            </p>
            <div className="team-processes__empty-actions">
              <button type="button" onClick={() => onGoToTab?.("hierarchy")}>
                Build the tree in Hierarchy →
              </button>
              <button type="button" onClick={() => onGoToTab?.("templates")}>
                Seed from template
              </button>
            </div>
          </div>
        </section>
      </div>
    );
  }
  if (!selected) return null;

  const setSteps = (next: TeamProcessStep[]) => {
    onSetProcess?.(selected.id, next);
  };
  const update = (index: number, step: TeamProcessStep) =>
    setSteps(steps.map((s, i) => (i === index ? step : s)));
  const remove = (index: number) =>
    setSteps(steps.filter((_, i) => i !== index));
  const move = (index: number, delta: -1 | 1) =>
    setSteps(moveProcessStep(steps, index, delta));
  const addStage = () => setSteps([...steps, { stage: "", roleRef: "" }]);

  const onDragStart = (index: number) => setDragFrom(index);
  const onDragOverCard = (index: number) =>
    setDropTarget((current) => (current === index ? current : index));
  const onDropCard = (index: number) => {
    const from = dragFrom;
    setDragFrom(null);
    setDropTarget(null);
    if (from == null || from === index) return;
    setSteps(reorderProcessSteps(steps, from, index));
  };
  const onDragEnd = () => {
    setDragFrom(null);
    setDropTarget(null);
  };

  return (
    <div className="team-processes-wrap">
      <ProcessesOptionalNote />
      <div className="team-processes">
        <nav className="team-processes__managers" aria-label="Managers">
          <h2>Managers</h2>
          <ul className="team-processes__manager-list">
            {managers.map((m) => {
              const active = m.id === selected.id;
              const procCount = m.process?.length ?? 0;
              return (
                <li key={m.id}>
                  <button
                    type="button"
                    className={
                      "team-processes__manager" +
                      (active ? " team-processes__manager--active" : "")
                    }
                    aria-current={active ? "true" : undefined}
                    onClick={() => {
                      setSelectedId(m.id);
                      setDragFrom(null);
                      setDropTarget(null);
                    }}
                  >
                    <span className="team-processes__manager-name">
                      {m.name}
                    </span>
                    <span className="team-processes__manager-slug">
                      role: {m.slug}
                    </span>
                    {procCount > 0 && (
                      <span
                        className="team-processes__manager-proc"
                        title={procCount + " process stage(s)"}
                      >
                        <span aria-hidden="true">⚙</span> {procCount}
                      </span>
                    )}
                  </button>
                </li>
              );
            })}
          </ul>
          <button
            type="button"
            className="team-processes__add-process"
            onClick={addStage}
          >
            + Add process to a manager
          </button>
        </nav>

        <section
          className="team-processes__pipeline"
          aria-label={"Process pipeline for " + selected.name}
        >
          <header className="team-processes__head">
            <h2>
              {selected.name}{" "}
              <span className="team-processes__head-role">
                · {selected.slug}
              </span>
            </h2>
            {/*
              ISI-8082 (redlines Rev 2.2 B): the framing line replaces the
              bare "drag stages to reorder" copy (the handle keeps the hint).
            */}
            <p className="team-processes__head-sub">
              the ordered steps this manager delegates, and who runs each
            </p>
            {validationCounts.invalid > 0 ? (
              <span className="team-processes__pill team-processes__pill--bad">
                {"Save blocked — " +
                  validationCounts.invalid +
                  " stage owner" +
                  (validationCounts.invalid === 1 ? "" : "s") +
                  " not in the team"}
              </span>
            ) : validationCounts.advisory > 0 ? (
              <span className="team-processes__pill team-processes__pill--warn">
                {"Pipeline valid — " +
                  validationCounts.advisory +
                  " cross-team stage owner" +
                  (validationCounts.advisory === 1 ? "" : "s")}
              </span>
            ) : steps.length > 0 ? (
              <span className="team-processes__pill team-processes__pill--ok">
                Pipeline valid
              </span>
            ) : null}
          </header>

          <ol className="team-processes__stages">
            {steps.map((step, index) => (
              <Fragment key={index}>
                {index > 0 && (
                  <li className="team-processes__flow" aria-hidden="true">
                    →
                  </li>
                )}
                <StageCard
                  index={index}
                  total={steps.length}
                  step={step}
                  state={state}
                  manager={selected}
                  roles={state.roles}
                  isDropTarget={dropTarget === index}
                  onUpdate={update}
                  onRemove={remove}
                  onMove={move}
                  onDragStart={onDragStart}
                  onDragOver={onDragOverCard}
                  onDrop={onDropCard}
                  onDragEnd={onDragEnd}
                />
              </Fragment>
            ))}
          </ol>

          {steps.length === 0 ? (
            <div
              className="team-processes__empty-pipeline team-processes__empty-pipeline--guided"
              role="note"
            >
              <p>
                No process for {selected.name} yet — processes are optional; the
                team is valid without one.
              </p>
              {/*
                ISI-8082 (redlines Rev 2.2 B③): the worked example shows what a
                pipeline looks like BEFORE the user authors their own.
              */}
              <WorkedExample managerName={selected.name} />
              <div className="team-processes__empty-actions">
                <button type="button" onClick={() => onGoToTab?.("templates")}>
                  Seed from template
                </button>
                <button type="button" onClick={addStage}>
                  + Add stage
                </button>
              </div>
            </div>
          ) : (
            <button
              type="button"
              className="team-processes__add-stage"
              onClick={addStage}
            >
              + Add stage
            </button>
          )}
        </section>

        <aside className="team-processes__rail" aria-label="How stages work">
          <h2>How stages work</h2>
          <p className="team-processes__rail-text">
            The stages form an ordered pipeline for this manager. When a stage
            settles, the manager advances the work to the next stage and
            dispatches it to the role that owns that stage (WS-C/WS-D
            notifications up the chain).
          </p>
          <p className="team-processes__rail-text">
            <span className="team-processes__rail-field">
              Field written: Role.spec.process[]
            </span>{" "}
            — the ordered {"{ stage, roleRef }"} list edited here, stored on the
            manager&apos;s Role.
          </p>
          <h3>Owner states</h3>
          <ul className="team-processes__legend">
            <li>
              <span
                className="team-processes__legend-icon team-processes__legend-icon--ok"
                aria-hidden="true"
              >
                ✓
              </span>
              <span>
                <strong>Valid</strong> — the owner is a role in the team.
              </span>
            </li>
            <li>
              <span
                className="team-processes__legend-icon team-processes__legend-icon--warn"
                aria-hidden="true"
              >
                ⚠
              </span>
              <span>
                <strong>Cross-team</strong> — the owner exists but is not a
                direct report of this manager; allowed, advisory.
              </span>
            </li>
            <li>
              <span
                className="team-processes__legend-icon team-processes__legend-icon--bad"
                aria-hidden="true"
              >
                ✕
              </span>
              <span>
                <strong>Invalid</strong> — the owner is not a role in this team;
                blocks Save.
              </span>
            </li>
          </ul>
        </aside>
      </div>
    </div>
  );
}
