import { describe, it, expect, vi, afterEach } from "vitest";
import {
  render,
  screen,
  cleanup,
  waitFor,
  fireEvent,
  act,
} from "@testing-library/react";
import { ProjectSettingsScreen } from "@/components/settings/ProjectSettingsScreen";
import type { GoldenPathRule, ProjectSettings } from "@/lib/projectSettings";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function jsonResponse(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json" },
  });
}

function settings(over: Partial<ProjectSettings> = {}): ProjectSettings {
  return {
    project: { name: "proj-a", namespace: "squad-a" },
    repo: {
      url: "https://github.com/org/repo",
      ref: "main",
      provider: "github",
      syncEnabled: false,
      pollIntervalSeconds: 0,
      reflectOutbound: false,
    },
    auth: {
      connected: true,
      credentialSecretRefName: "scm-pat",
      lastTest: "passed",
    },
    canEdit: true,
    ...over,
  };
}

/** Route the screen's GET /settings; capture a compose PUT body for assertions. */
function stubFetch(data: ProjectSettings, onPut?: (body: unknown) => void) {
  vi.stubGlobal(
    "fetch",
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = (init?.method ?? "GET").toUpperCase();
      if (url.includes("/settings"))
        return Promise.resolve(jsonResponse(200, data));
      if (url.includes("/api/squad/projects/"))
        return Promise.resolve(
          jsonResponse(200, {
            name: "proj-a",
            repo: { url: data.repo.url, ref: data.repo.ref },
            goldenPath: data.goldenPath ?? [],
          }),
        );
      if (url.includes("/api/compose/projects/") && method === "PUT") {
        if (onPut) onPut(JSON.parse(String(init?.body)));
        return Promise.resolve(jsonResponse(200, { name: "proj-a" }));
      }
      return Promise.resolve(jsonResponse(404, {}));
    }),
  );
}

const rules = (...rs: Array<[string, string, boolean?]>): GoldenPathRule[] =>
  rs.map(([id, text, enabled = true]) => ({ id, text, enabled }));

describe("<GoldenPathCard> — ISI-8436", () => {
  it("renders the Trusted chip + owner-only guardrail in the editable state", async () => {
    stubFetch(settings({ goldenPath: rules(["a", "Run the tests"]) }));
    render(<ProjectSettingsScreen projectId="proj-a" />);
    await screen.findByTestId("settings-golden-path-panel");
    expect(screen.getByTestId("golden-path-trusted-chip")).toBeTruthy();
    expect(screen.getByTestId("golden-path-guardrail")).toBeTruthy();
    expect(screen.getByTestId("golden-path-count").textContent).toContain(
      "1 of 20 rules",
    );
  });

  it("shows the empty state with a first-rule CTA when there are no rules", async () => {
    stubFetch(settings({ goldenPath: [] }));
    render(<ProjectSettingsScreen projectId="proj-a" />);
    await screen.findByTestId("golden-path-empty");
    // Opening the editor from the empty CTA:
    fireEvent.click(screen.getByText("+ Add your first rule"));
    expect(screen.getByTestId("golden-path-editor")).toBeTruthy();
  });

  it("validates the per-rule length cap (Save rule disabled, error shown)", async () => {
    stubFetch(
      settings({
        goldenPath: [],
        goldenPathLimits: { maxRules: 20, maxLen: 10 },
      }),
    );
    render(<ProjectSettingsScreen projectId="proj-a" />);
    await screen.findByTestId("golden-path-empty");
    fireEvent.click(screen.getByText("+ Add your first rule"));
    const input = screen.getByTestId("golden-path-editor-input");
    fireEvent.change(input, { target: { value: "way too long to fit" } });
    expect(
      screen.getByTestId("golden-path-editor-error").textContent,
    ).toContain("exceeds 10 characters");
    expect(
      (screen.getByTestId("golden-path-editor-save") as HTMLButtonElement)
        .disabled,
    ).toBe(true);
  });

  it("disables + Add rule at the count ceiling", async () => {
    stubFetch(
      settings({
        goldenPath: rules(["a", "one"], ["b", "two"]),
        goldenPathLimits: { maxRules: 2, maxLen: 300 },
      }),
    );
    render(<ProjectSettingsScreen projectId="proj-a" />);
    await screen.findByTestId("golden-path-add");
    expect(
      (screen.getByTestId("golden-path-add") as HTMLButtonElement).disabled,
    ).toBe(true);
    expect(screen.getByTestId("golden-path-count").textContent).toContain(
      "2 of 2 rules",
    );
  });

  it("reorders via Move down and persists the new order on Save", async () => {
    let put: unknown = null;
    stubFetch(
      settings({ goldenPath: rules(["a", "first"], ["b", "second"]) }),
      (b) => {
        put = b;
      },
    );
    render(<ProjectSettingsScreen projectId="proj-a" />);
    await screen.findByTestId("golden-path-rule-0");
    fireEvent.click(screen.getByTestId("golden-path-down-0"));
    await act(async () => {
      fireEvent.click(screen.getByTestId("golden-path-save"));
    });
    await waitFor(() => expect(put).not.toBeNull());
    expect(
      (put as { goldenPath: GoldenPathRule[] }).goldenPath.map((r) => r.id),
    ).toEqual(["b", "a"]);
  });

  it("adds a rule and persists it with the correct enabled flag", async () => {
    let put: unknown = null;
    stubFetch(settings({ goldenPath: [] }), (b) => {
      put = b;
    });
    render(<ProjectSettingsScreen projectId="proj-a" />);
    await screen.findByTestId("golden-path-empty");
    fireEvent.click(screen.getByText("+ Add your first rule"));
    fireEvent.change(screen.getByTestId("golden-path-editor-input"), {
      target: { value: "Always open a PR" },
    });
    fireEvent.click(screen.getByTestId("golden-path-editor-save"));
    await act(async () => {
      fireEvent.click(screen.getByTestId("golden-path-save"));
    });
    await waitFor(() => expect(put).not.toBeNull());
    const saved = (put as { goldenPath: GoldenPathRule[] }).goldenPath;
    expect(saved).toHaveLength(1);
    expect(saved[0].text).toBe("Always open a PR");
    expect(saved[0].enabled).toBe(true);
  });

  it("read-only viewer (no write-tier): no add / edit / toggle affordances", async () => {
    stubFetch(
      settings({ canEdit: false, goldenPath: rules(["a", "Run the tests"]) }),
    );
    render(<ProjectSettingsScreen projectId="proj-a" />);
    await screen.findByTestId("settings-golden-path-panel");
    expect(screen.getByTestId("golden-path-readonly")).toBeTruthy();
    expect(screen.queryByTestId("golden-path-add")).toBeNull();
    expect(screen.queryByTestId("golden-path-toggle-0")).toBeNull();
    // The Trusted framing is still taught in the read-only state.
    expect(screen.getByTestId("golden-path-trusted-chip")).toBeTruthy();
  });
});
