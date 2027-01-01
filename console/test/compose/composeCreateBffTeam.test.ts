// test/compose/composeCreateBffTeam.test.ts — the compose CREATE BFF route must
// forward the ?team= act-as-team selector to the apiserver (ISI-8719 / ISI-5419).
//
// Regression guard: proxyJsonWrite builds the upstream URL from its path arg only
// and deliberately does NOT auto-forward the query string, so a route that needs
// ?team= must thread it explicitly (the EDIT/DELETE routes already do). The CREATE
// route originally dropped it, which silently broke admin act-as-team project
// creation end-to-end (the browser sent ?team=, the BFF forwarded /api/projects
// without it, and the write landed in the admin's own dangling namespace → 404).

import { describe, it, expect, vi, beforeEach } from "vitest";

const { proxyJsonWrite } = vi.hoisted(() => ({
  proxyJsonWrite: vi.fn(async () => new Response(null, { status: 201 })),
}));
vi.mock("@/lib/bff", () => ({ proxyJsonWrite }));

import { POST } from "@/app/api/compose/[kind]/route";

// The route only reads req.nextUrl.searchParams; proxyJsonWrite (mocked) never
// touches the request, so a minimal stub with nextUrl suffices.
const mkReq = (qs: string) =>
  ({
    nextUrl: new URL(`http://localhost/api/compose/projects${qs}`),
  }) as unknown as Parameters<typeof POST>[0];

describe("compose CREATE BFF forwards ?team= (ISI-8719/ISI-5419)", () => {
  beforeEach(() => proxyJsonWrite.mockClear());

  it("threads the admin act-as-team target onto the upstream create path", async () => {
    await POST(mkReq("?team=u-bmad"), {
      params: Promise.resolve({ kind: "projects" }),
    });
    expect(proxyJsonWrite).toHaveBeenCalledWith(
      expect.anything(),
      "/api/projects?team=u-bmad",
      "POST",
    );
  });

  it("omits the query when no team is selected (tenant path unchanged)", async () => {
    await POST(mkReq(""), {
      params: Promise.resolve({ kind: "projects" }),
    });
    expect(proxyJsonWrite).toHaveBeenCalledWith(
      expect.anything(),
      "/api/projects",
      "POST",
    );
  });
});
