/*
Copyright 2026 The K8squad Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the limitations under the License.
*/

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/K8squad/K8squad/pkg/a2a"
	"github.com/K8squad/K8squad/pkg/telemetry"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// TestSupervisorMetricsEndpointServesRegistry covers ISI-4385 (WS-C): the
// supervisor exposes GET /metrics backed by its own real registry, and the
// tool-usage metric set registered on that registry appears in the exposition.
// This is the pod-side surface that was silently dead while `shim supervisor`
// built the mapper with a NIL registry (metrics incremented into the void).
func TestSupervisorMetricsEndpointServesRegistry(t *testing.T) {
	sup := &supervisor{metricsReg: prometheus.NewRegistry()}

	// Register a representative tool-usage series the way NewMapper would, then
	// touch it so it appears in the exposition (a childless CounterVec is
	// omitted from Prometheus output).
	tc := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ksquad_tool_calls_total",
		Help: "test",
	}, []string{"tool", "agent", "skill"})
	sup.metricsReg.MustRegister(tc)
	tc.WithLabelValues("kubectl", "coder", "").Inc()

	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(sup.metricsReg, promhttp.HandlerOpts{}))

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "ksquad_tool_calls_total") {
		t.Errorf("exposition missing ksquad_tool_calls_total:\n%s", body)
	}
}

// TestSupervisorMetricsEndpointEmptyBeforeEngine asserts the endpoint is live
// even before the first /task builds the engine (it serves an empty but valid
// exposition, never a 404/500).
func TestSupervisorMetricsEndpointEmptyBeforeEngine(t *testing.T) {
	sup := &supervisor{metricsReg: prometheus.NewRegistry()}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(sup.metricsReg, promhttp.HandlerOpts{}))

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics (pre-engine) status = %d, want 200", rec.Code)
	}
}

// TestSupervisorHandleTaskSpanCarriesCodeAttrs pins ISI-5014 P1#5: the
// supervisor.handle_task span is stamped with code.namespace + code.function so
// it maps to its source. The busy short-circuit path still opens and closes the
// span, so it needs no runtime wiring.
func TestSupervisorHandleTaskSpanCarriesCodeAttrs(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})

	sup := &supervisor{busy: true}
	rec := httptest.NewRecorder()
	sup.handleTask(rec, httptest.NewRequest(http.MethodPost, "/task?taskid=t1", nil))

	var attrs []attribute.KeyValue
	found := false
	for _, s := range exp.GetSpans() {
		if s.Name == "supervisor.handle_task" {
			attrs = s.Attributes
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected a supervisor.handle_task span, got %d spans", len(exp.GetSpans()))
	}
	got := map[string]string{}
	for _, kv := range attrs {
		got[string(kv.Key)] = kv.Value.AsString()
	}
	if got["code.namespace"] != "github.com/K8squad/K8squad/cmd/shim" {
		t.Errorf("code.namespace = %q, want cmd/shim path", got["code.namespace"])
	}
	if got["code.function"] != "handleTask" {
		t.Errorf("code.function = %q, want handleTask", got["code.function"])
	}
}

// TestSupervisorTelemetryOptionsRoutesOTLP covers ISI-5142 (ISI-4540 W3): the
// supervisor's telemetry spine is configured at process START from the
// operator-stamped OTEL_EXPORTER_OTLP_* env, so the OTLP trace exporter (and the
// ksquad-supervisor service entity) exist before the credential handshake — not
// deferred until a Run binds, which dropped every pre-credential span.
func TestSupervisorTelemetryOptionsRoutesOTLP(t *testing.T) {
	env := map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": "http://otel-gateway.observability:4317",
	}
	opts, filled := supervisorTelemetryOptions(func(k string) string { return env[k] })

	if opts.ServiceName != "ksquad-supervisor" {
		t.Errorf("ServiceName = %q, want ksquad-supervisor", opts.ServiceName)
	}
	if !opts.CaptureUnsampledRemoteParent {
		t.Error("CaptureUnsampledRemoteParent = false, want true (sandbox one-Run capture, ISI-4413)")
	}
	// The env endpoint must route every signal still on the stdout default so
	// supervisor/runtime spans reach the gateway instead of dying on stderr.
	if len(filled) != 3 {
		t.Errorf("filled = %v, want traces+metrics+logs routed to OTLP", filled)
	}
	if opts.Traces == nil || opts.Traces.Endpoint != env["OTEL_EXPORTER_OTLP_ENDPOINT"] {
		t.Errorf("traces exporter not pointed at the operator gateway endpoint: %+v", opts.Traces)
	}
}

// TestSupervisorTelemetryOptionsUnsetEndpoint asserts that with no OTLP endpoint
// the signals stay on the stderr default (filled empty, Traces nil) — the
// caller logs this loudly so "zero shim spans" reads as a config gap, not a
// silent void.
func TestSupervisorTelemetryOptionsUnsetEndpoint(t *testing.T) {
	opts, filled := supervisorTelemetryOptions(func(string) string { return "" })
	if len(filled) != 0 {
		t.Errorf("filled = %v, want none (no endpoint configured)", filled)
	}
	if opts.Traces != nil {
		t.Errorf("Traces = %+v, want nil (stderr default)", opts.Traces)
	}
	if opts.ServiceName != "ksquad-supervisor" || !opts.CaptureUnsampledRemoteParent {
		t.Errorf("service resource/sampler config lost when endpoint unset: %+v", opts)
	}
}

// TestSupervisorSpansShareRunTraceID pins ISI-5144 (ISI-4540 W2): once the
// handshake landed the run traceparent, handle_task, runtime.init and run.start
// must all continue that ONE run trace instead of each rooting a fresh trace off
// the process-start span. Bluebox verified a run fragmenting across ≥3 trace IDs
// because runtime.init/run.start started from context.Background(); this locks in
// the fix (thread the live/extracted context through the supervisor call chain).
func TestSupervisorSpansShareRunTraceID(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})

	// The operator-injected run traceparent, as awaitCredential extracts it from
	// the credential carrier (ISI-4238). This is the trace every supervisor span
	// must join.
	const runTraceID = "0af7651916cd43dd8448eb211c80319c"
	runCtx := propagation.TraceContext{}.Extract(context.Background(),
		propagation.MapCarrier{"traceparent": "00-" + runTraceID + "-b7ad6b7169203331-01"})

	// The process-start span roots its OWN trace (created at boot, before any
	// credential) — the wrong parent the pre-fix code grafted everywhere.
	_, startSpan := tp.Tracer("test").Start(context.Background(), "supervisor.start")
	defer startSpan.End()
	if startSpan.SpanContext().TraceID().String() == runTraceID {
		t.Fatal("test setup: process-start span must root a different trace than the run")
	}

	sup := &supervisor{
		metricsReg:     prometheus.NewRegistry(),
		supervisorSpan: startSpan,
		traceCtx:       runCtx,
	}

	// Replay the supervisor call chain the way handleTask threads it: graft the
	// run trace (no request carrier, as the legacy stdio/sandbox topology),
	// open handle_task, hand that live ctx to runtime (runtime.init), and open
	// run.start on the detached handshake ctx (as SubmitTask's submitCtx does).
	ctx := sup.runTraceContext(context.Background(), nil)
	ctx, handle := telemetry.Tracer().Start(ctx, "supervisor.handle_task")
	_, _ = sup.runtime(ctx) // KSQUAD_RUNTIME_TYPE unset: still opens+ends runtime.init
	handle.End()
	_, runStart := telemetry.Tracer().Start(sup.traceCtx, "run.start")
	runStart.End()

	traceIDs := map[string]string{}
	for _, s := range exp.GetSpans() {
		traceIDs[s.Name] = s.SpanContext.TraceID().String()
	}
	for _, name := range []string{"supervisor.handle_task", "supervisor.runtime.init", "run.start"} {
		got, ok := traceIDs[name]
		if !ok {
			t.Fatalf("expected a %s span, got spans %v", name, traceIDs)
		}
		if got != runTraceID {
			t.Errorf("%s traceID = %q, want run traceID %q (span fragmented onto a different trace)", name, got, runTraceID)
		}
	}
}

// TestSupervisorHandleTaskContinuesRunTrace pins ISI-5143 (ISI-4540 W1) at the
// HTTP-handler boundary: driving the real handleTask endpoint (not a replayed
// call chain) must produce a supervisor.handle_task span that CONTINUES the
// operator run trace landed in s.traceCtx — not a fresh trace rooted on the
// boot-time supervisor.start span (the "handle_task is a fresh trace ROOT (no
// parent)" orphan Bluebox flagged). Complements TestSupervisorSpansShareRunTraceID
// (ISI-5144), which replays the chain directly; here the busy short-circuit still
// opens/closes the span, so no runtime wiring is needed.
func TestSupervisorHandleTaskContinuesRunTrace(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})

	// Simulate awaitCredential: the operator injected the run's traceparent into
	// the task-io credential and the handshake Extracted it into s.traceCtx.
	runTraceID, _ := oteltrace.TraceIDFromHex("00000000000000000000000000004540")
	parentSpanID, _ := oteltrace.SpanIDFromHex("0000000000005143")
	runSC := oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID:    runTraceID,
		SpanID:     parentSpanID,
		TraceFlags: oteltrace.FlagsSampled,
		Remote:     true,
	})
	traceCtx := oteltrace.ContextWithRemoteSpanContext(context.Background(), runSC)

	// supervisorSpan is a run-DISJOINT boot root: if the fix regressed, handle_task
	// would inherit ITS traceID instead of the run's — this makes the assertion
	// discriminating.
	_, bootSpan := tp.Tracer("test").Start(context.Background(), "supervisor.start")
	defer bootSpan.End()

	sup := &supervisor{busy: true, traceCtx: traceCtx, supervisorSpan: bootSpan}
	rec := httptest.NewRecorder()
	sup.handleTask(rec, httptest.NewRequest(http.MethodPost, "/task?taskid=t1", nil))

	var got oteltrace.TraceID
	found := false
	for _, s := range exp.GetSpans() {
		if s.Name == "supervisor.handle_task" {
			got = s.SpanContext.TraceID()
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected a supervisor.handle_task span, got %d spans", len(exp.GetSpans()))
	}
	if got != runTraceID {
		t.Errorf("supervisor.handle_task traceID = %s, want %s (must continue the operator run trace, not root a fresh one)",
			got, runTraceID)
	}
	if got == bootSpan.SpanContext().TraceID() {
		t.Errorf("supervisor.handle_task inherited the supervisor.start boot trace %s — the ISI-5143 orphan", got)
	}
}

// writeCred materializes the required credential files (+ optional traceparent)
// under dir, the file↔struct contract ReadCredentialFromDir reads.
func writeCred(t *testing.T, dir, traceparent string) {
	t.Helper()
	files := map[string]string{
		"KSQUAD_COORD_URL":   "http://coord",
		"KSQUAD_COORD_TOKEN": "tok",
		"WORK_ITEM_ID":       "wi-1",
		"RUN_ID":             "run-1",
	}
	if traceparent != "" {
		files["TRACEPARENT"] = traceparent
	}
	for name, v := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(v+"\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

// TestSupervisorSubmitTraceContextReRootsPerRun covers ISI-5331 R1 (warm-pool
// process-trace bleed): submitTraceContext re-reads the CURRENT credential's
// W3C carrier per task, so a warm-pool supervisor process that serves
// successive runs re-roots each run on ITS traceparent — never reusing the
// first handshake's cached s.traceCtx. Two successive binds with distinct
// traceparents must yield two distinct submit trace ids.
func TestSupervisorSubmitTraceContextReRootsPerRun(t *testing.T) {
	dir := t.TempDir()
	prev := supervisorCoordMountPath
	supervisorCoordMountPath = dir
	t.Cleanup(func() { supervisorCoordMountPath = prev })

	// run-A binds; s.traceCtx is the stale cache from the FIRST handshake (a
	// deliberately DIFFERENT trace, so reusing it would be caught).
	staleTID, _ := oteltrace.TraceIDFromHex("0000000000000000000000000000beef")
	staleSID, _ := oteltrace.SpanIDFromHex("000000000000beef")
	staleCtx := oteltrace.ContextWithRemoteSpanContext(context.Background(),
		oteltrace.NewSpanContext(oteltrace.SpanContextConfig{TraceID: staleTID, SpanID: staleSID, TraceFlags: oteltrace.FlagsSampled, Remote: true}))
	sup := &supervisor{traceCtx: staleCtx}

	traceA := "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-aaaaaaaaaaaaaaaa-01"
	writeCred(t, dir, traceA)
	gotA := oteltrace.SpanContextFromContext(sup.submitTraceContext(oteltrace.SpanContext{})).TraceID().String()
	if gotA != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Errorf("run-A submit trace = %s, want run-A carrier trace (not stale cache)", gotA)
	}

	// Warm-pool reuse: the operator rebinds the pod and rewrites the credential
	// with run-B's traceparent. submitTraceContext must pick up the NEW carrier.
	traceB := "00-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-bbbbbbbbbbbbbbbb-01"
	writeCred(t, dir, traceB)
	gotB := oteltrace.SpanContextFromContext(sup.submitTraceContext(oteltrace.SpanContext{})).TraceID().String()
	if gotB != "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" {
		t.Errorf("run-B submit trace = %s, want run-B carrier trace (R1: per-run re-root, not run-A)", gotB)
	}
	if gotA == gotB {
		t.Errorf("successive runs collapsed into one trace %s (R1 bleed not fixed)", gotA)
	}
}

// TestSupervisorSubmitTraceContextFallsBackToCache covers the fallback: with no
// carrier on the current credential, submitTraceContext uses the cached
// handshake context so the prior behavior is preserved.
func TestSupervisorSubmitTraceContextFallsBackToCache(t *testing.T) {
	dir := t.TempDir()
	prev := supervisorCoordMountPath
	supervisorCoordMountPath = dir
	t.Cleanup(func() { supervisorCoordMountPath = prev })

	cTID, _ := oteltrace.TraceIDFromHex("0000000000000000000000000000cace")
	cSID, _ := oteltrace.SpanIDFromHex("0000000000000cac")
	cached := oteltrace.ContextWithRemoteSpanContext(context.Background(),
		oteltrace.NewSpanContext(oteltrace.SpanContextConfig{TraceID: cTID, SpanID: cSID, TraceFlags: oteltrace.FlagsSampled, Remote: true}))
	sup := &supervisor{traceCtx: cached}

	writeCred(t, dir, "") // required files present, NO traceparent
	got := oteltrace.SpanContextFromContext(sup.submitTraceContext(oteltrace.SpanContext{})).TraceID()
	if got != cTID {
		t.Errorf("submit trace = %s, want cached %s (fallback when no per-run carrier)", got, cTID)
	}
}

// TestSupervisorHandleTaskContinuesHeaderCarrier (ISI-6058, ISI-6055 P0):
// an inbound POST carrying the W3C carrier on its headers (the operator's
// dispatch leg, or the mesh gateway's child leg) makes supervisor.handle_task
// continue THAT trace — taking precedence over the credential graft's cached
// context, which here holds a deliberately disjoint trace so the assertion is
// discriminating. This is the mesh-hop acceptance: the child supervisor shares
// the gateway's trace id.
func TestSupervisorHandleTaskContinuesHeaderCarrier(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prevTP)
	})

	// A run-DISJOINT cached handshake context: if the fix regressed,
	// handle_task would inherit ITS trace instead of the header carrier's.
	staleTID, _ := oteltrace.TraceIDFromHex("0000000000000000000000000000dead")
	staleSID, _ := oteltrace.SpanIDFromHex("000000000000cafe")
	staleCtx := oteltrace.ContextWithRemoteSpanContext(context.Background(),
		oteltrace.NewSpanContext(oteltrace.SpanContextConfig{TraceID: staleTID, SpanID: staleSID, TraceFlags: oteltrace.FlagsSampled, Remote: true}))

	sup := &supervisor{busy: true, traceCtx: staleCtx}
	req := httptest.NewRequest(http.MethodPost, "/task?taskid=t1", nil)
	req.Header.Set("traceparent", "00-eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee-ffffffffffffffff-01")
	rec := httptest.NewRecorder()
	sup.handleTask(rec, req)

	var got oteltrace.TraceID
	found := false
	for _, s := range exp.GetSpans() {
		if s.Name == "supervisor.handle_task" {
			got = s.SpanContext.TraceID()
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected a supervisor.handle_task span, got %d spans", len(exp.GetSpans()))
	}
	if got.String() != "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee" {
		t.Errorf("supervisor.handle_task traceID = %s, want the header carrier trace eeee… (must continue the mesh/dispatch trace)", got)
	}
	if got == staleTID {
		t.Errorf("supervisor.handle_task inherited the stale cached trace %s instead of the header carrier", got)
	}
}

// TestSupervisorSubmitTraceContextFallsBackToRequestCarrier (ISI-6058): with
// no per-run credential and no cached handshake context — the mesh standing
// process — submitTraceContext falls back to the inbound POST's carrier span
// context, so run.start shares the gateway's trace id across the mesh hop.
// The fallback is SPAN-context-only: the submit stays background-rooted.
func TestSupervisorSubmitTraceContextFallsBackToRequestCarrier(t *testing.T) {
	dir := t.TempDir()
	prev := supervisorCoordMountPath
	supervisorCoordMountPath = dir
	t.Cleanup(func() { supervisorCoordMountPath = prev })

	// No credential files at all: neither the per-run carrier nor the cache
	// can fire. Only the request-header fallback remains.
	sup := &supervisor{}

	fbTID, _ := oteltrace.TraceIDFromHex("0000000000000000000000000000feed")
	fbSID, _ := oteltrace.SpanIDFromHex("0000000000000f00")
	fallback := oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID: fbTID, SpanID: fbSID, TraceFlags: oteltrace.FlagsSampled, Remote: true,
	})
	got := oteltrace.SpanContextFromContext(sup.submitTraceContext(fallback))
	if !got.IsValid() || got.TraceID() != fbTID {
		t.Errorf("submit trace = %v, want the request-carrier fallback %s", got.TraceID(), fbTID)
	}

	// An invalid fallback (no carrier on the wire) keeps the bare background
	// root — the pre-seam behavior.
	bare := oteltrace.SpanContextFromContext(sup.submitTraceContext(oteltrace.SpanContext{}))
	if bare.IsValid() {
		t.Errorf("submit trace = %v with no carrier, want a fresh background root", bare.TraceID())
	}
}

// setupTraceExporter installs an in-memory span exporter as the global OTel
// provider (TraceContext propagator), restoring the prior globals on cleanup.
func setupTraceExporter(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})
	return exp
}

// handleTaskTraceID finds the nth supervisor.handle_task span in exp and
// returns its trace ID.
func handleTaskTraceID(t *testing.T, exp *tracetest.InMemoryExporter, n int) oteltrace.TraceID {
	t.Helper()
	seen := 0
	for _, s := range exp.GetSpans() {
		if s.Name != "supervisor.handle_task" {
			continue
		}
		if seen == n {
			return s.SpanContext.TraceID()
		}
		seen++
	}
	t.Fatalf("expected at least %d supervisor.handle_task spans, saw %d", n+1, seen)
	return oteltrace.TraceID{}
}

// TestSupervisorHandleTaskPrefersRequestTrace covers ISI-6059 work item 1: when
// the /task request carries a W3C traceparent header (the mesh dispatcher's
// per-request continuation), supervisor.handle_task must parent on THAT
// context — never the credential graft, and never the once-cached handshake
// context whose trace belongs to whichever run bound the pod FIRST.
func TestSupervisorHandleTaskPrefersRequestTrace(t *testing.T) {
	exp := setupTraceExporter(t)

	dir := t.TempDir()
	prev := supervisorCoordMountPath
	supervisorCoordMountPath = dir
	t.Cleanup(func() { supervisorCoordMountPath = prev })

	// A credential carrier for a DIFFERENT trace exists on disk, and the
	// handshake cache holds a third — both must lose to the request header.
	writeCred(t, dir, "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-aaaaaaaaaaaaaaaa-01")
	staleTID, _ := oteltrace.TraceIDFromHex("0000000000000000000000000000beef")
	staleSID, _ := oteltrace.SpanIDFromHex("000000000000beef")
	staleCtx := oteltrace.ContextWithRemoteSpanContext(context.Background(),
		oteltrace.NewSpanContext(oteltrace.SpanContextConfig{TraceID: staleTID, SpanID: staleSID, TraceFlags: oteltrace.FlagsSampled, Remote: true}))
	sup := &supervisor{busy: true, traceCtx: staleCtx}

	req := httptest.NewRequest(http.MethodPost, "/task?taskid=t1", nil)
	req.Header.Set("traceparent", "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01")
	sup.handleTask(httptest.NewRecorder(), req)

	want, _ := oteltrace.TraceIDFromHex("0123456789abcdef0123456789abcdef")
	got := handleTaskTraceID(t, exp, 0)
	if got != want {
		t.Errorf("supervisor.handle_task traceID = %s, want request-header trace %s (per-request graft must win)", got, want)
	}
}

// TestSupervisorHandleTaskReRootsPerRunCredential is the ISI-6059 regression
// test in the ISI-5331 R1 class (warm-pod bleed), at the handle_task seam:
// two successive runs on the SAME warm pod (no request carrier — the legacy
// stdio/sandbox fallback) must parent each handle_task on the CURRENT
// credential's trace, never on run #1's — the bluebox 8d777056ee45bc94
// dangling-parent symptom.
func TestSupervisorHandleTaskReRootsPerRunCredential(t *testing.T) {
	exp := setupTraceExporter(t)

	dir := t.TempDir()
	prev := supervisorCoordMountPath
	supervisorCoordMountPath = dir
	t.Cleanup(func() { supervisorCoordMountPath = prev })

	// s.traceCtx is the stale cache from run #1's handshake: reusing it (the
	// pre-ISI-6059 bug) would bleed run #1's trace into run #2.
	staleTID, _ := oteltrace.TraceIDFromHex("0000000000000000000000000000beef")
	staleSID, _ := oteltrace.SpanIDFromHex("000000000000beef")
	staleCtx := oteltrace.ContextWithRemoteSpanContext(context.Background(),
		oteltrace.NewSpanContext(oteltrace.SpanContextConfig{TraceID: staleTID, SpanID: staleSID, TraceFlags: oteltrace.FlagsSampled, Remote: true}))
	sup := &supervisor{traceCtx: staleCtx}

	// Run #1 binds: the credential carries trace A.
	traceA := "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-aaaaaaaaaaaaaaaa-01"
	writeCred(t, dir, traceA)
	sup.handleTask(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/task?taskid=a", nil))
	gotA := handleTaskTraceID(t, exp, 0)

	// Warm-pool reuse: the operator rebinds the SAME pod for run #2 and
	// rewrites the credential with trace B. handle_task must re-read the
	// credential per task and root on B.
	traceB := "00-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-bbbbbbbbbbbbbbbb-01"
	writeCred(t, dir, traceB)
	sup.handleTask(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/task?taskid=b", nil))
	gotB := handleTaskTraceID(t, exp, 1)

	if gotA == gotB {
		t.Fatalf("successive runs share one handle_task trace %s (R1 bleed not fixed)", gotA)
	}
	wantA, _ := oteltrace.TraceIDFromHex("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	wantB, _ := oteltrace.TraceIDFromHex("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	if gotA != wantA {
		t.Errorf("run-A handle_task traceID = %s, want run-A carrier trace %s (not stale cache %s)", gotA, wantA, staleTID)
	}
	if gotB != wantB {
		t.Errorf("run-B handle_task traceID = %s, want run-B carrier trace %s (per-task re-read)", gotB, wantB)
	}
	if gotA == staleTID || gotB == staleTID {
		t.Errorf("a run grafted the stale handshake cache %s (run #1 bleed)", staleTID)
	}
}

// TestSupervisorHandleTaskLegacyFallbackKeepsCredentialGraft covers ISI-6059
// work item 2: with no request carrier and no readable per-task credential
// carrier, handle_task still grafts the credential context extracted at the
// handshake (s.traceCtx) — the legacy stdio/sandbox topologies keep the
// ISI-5143/ISI-5144 behavior.
func TestSupervisorHandleTaskLegacyFallbackKeepsCredentialGraft(t *testing.T) {
	exp := setupTraceExporter(t)

	// supervisorCoordMountPath stays at its default: the coordinator mount is
	// absent in tests, so credentialCarrier() finds nothing and the cached
	// handshake context must carry the graft.
	runTraceID, _ := oteltrace.TraceIDFromHex("00000000000000000000000000004540")
	parentSpanID, _ := oteltrace.SpanIDFromHex("0000000000005143")
	runSC := oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID:    runTraceID,
		SpanID:     parentSpanID,
		TraceFlags: oteltrace.FlagsSampled,
		Remote:     true,
	})
	sup := &supervisor{busy: true, traceCtx: oteltrace.ContextWithRemoteSpanContext(context.Background(), runSC)}

	sup.handleTask(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/task?taskid=t1", nil))

	got := handleTaskTraceID(t, exp, 0)
	if got != runTraceID {
		t.Errorf("supervisor.handle_task traceID = %s, want cached credential trace %s (legacy fallback must be preserved)", got, runTraceID)
	}
}

// --- ISI-8036: GET /task/state, the read-only crash-recovery surface ---

// fakeTaskStateEngine stands in for the shim engine on the state endpoint.
type fakeTaskStateEngine struct {
	status   a2a.Status
	statErr  error
	events   []a2a.Event
	streamed bool
}

func (f *fakeTaskStateEngine) GetStatus(context.Context, string) (a2a.Status, error) {
	return f.status, f.statErr
}

func (f *fakeTaskStateEngine) StreamEvents(_ context.Context, _ string, fromSeq uint64) (<-chan a2a.Event, error) {
	f.streamed = true
	ch := make(chan a2a.Event, len(f.events))
	for _, ev := range f.events {
		if ev.Seq > fromSeq {
			ch <- ev
		}
	}
	close(ch)
	return ch, nil
}

// TestServeTaskState_TerminalWithDeliverable (ISI-8036): a terminal task's
// journal replay surfaces the deliverable message (the agent's own final
// words) and the terminal state — including the JSON-map payload form the
// in-process journal can carry.
func TestServeTaskState_TerminalWithDeliverable(t *testing.T) {
	engine := &fakeTaskStateEngine{
		status: a2a.Status{State: a2a.TaskCompleted},
		events: []a2a.Event{
			{Seq: 1, A2ATaskID: "run-1", Type: a2a.EventMessage, Payload: map[string]any{"kind": "thinking", "text": "partial"}},
			{Seq: 2, A2ATaskID: "run-1", Type: a2a.EventTool, Payload: map[string]any{"name": "read"}},
			{Seq: 3, A2ATaskID: "run-1", Type: a2a.EventMessage, Payload: map[string]any{"kind": "deliverable", "text": "I did the thing."}},
		},
	}
	rec := httptest.NewRecorder()
	serveTaskState(rec, httptest.NewRequest(http.MethodGet, "/task/state?taskid=run-1", nil), engine)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var resp taskStateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.TaskID != "run-1" || resp.State != string(a2a.TaskCompleted) {
		t.Fatalf("resp = %+v, want task run-1 completed", resp)
	}
	if resp.DeliverableText != "I did the thing." || resp.DeliverableSeq != 3 {
		t.Fatalf("deliverable = %q@%d, want the deliverable message at seq 3", resp.DeliverableText, resp.DeliverableSeq)
	}
	if !engine.streamed {
		t.Fatal("a terminal task must have its journal replayed for the deliverable scan")
	}
}

// TestServeTaskState_UnknownTask (ISI-8036): an id the engine never served is
// a 404 with the reason in the body — the operator-side collector treats it as
// "nothing to recover", never as a decode error.
func TestServeTaskState_UnknownTask(t *testing.T) {
	engine := &fakeTaskStateEngine{statErr: errors.New("shim: GetStatus: unknown task \"run-9\"")}
	rec := httptest.NewRecorder()
	serveTaskState(rec, httptest.NewRequest(http.MethodGet, "/task/state?taskid=run-9", nil), engine)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "unknown task") {
		t.Fatalf("body = %q, want the engine error carried", body)
	}
}

// TestServeTaskState_NonTerminalSkipsScan (ISI-8036): a still-live task
// answers state only — the journal scan (and any live tailing) is the
// Submit/re-attach path's business, never this read's.
func TestServeTaskState_NonTerminalSkipsScan(t *testing.T) {
	engine := &fakeTaskStateEngine{status: a2a.Status{State: a2a.TaskWorking}}
	rec := httptest.NewRecorder()
	serveTaskState(rec, httptest.NewRequest(http.MethodGet, "/task/state?taskid=run-1", nil), engine)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var resp taskStateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.State != string(a2a.TaskWorking) || resp.DeliverableText != "" {
		t.Fatalf("resp = %+v, want working state with no deliverable", resp)
	}
	if engine.streamed {
		t.Fatal("a live task's journal must NOT be scanned by the state read")
	}
}

// TestHandleTaskState_RequiresTaskID: the read refuses an id-less probe.
func TestHandleTaskState_RequiresTaskID(t *testing.T) {
	rec := httptest.NewRecorder()
	(&supervisor{}).handleTaskState(rec, httptest.NewRequest(http.MethodGet, "/task/state", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

// TestHandleTaskState_NoEngineServed: a supervisor that never accepted a task
// (engine never built — e.g. an unbound warm pod) answers 404, not 500, and
// never triggers a runtime construction just to answer a state read.
func TestHandleTaskState_NoEngineServed(t *testing.T) {
	sup := &supervisor{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /task/state", sup.handleTaskState)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/task/state?taskid=run-1", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body: %s)", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "no task served") {
		t.Fatalf("body = %q, want the no-task reason", body)
	}
	if sup.engine != nil || sup.engineErr != nil {
		t.Fatal("a state read must never trigger a runtime engine build")
	}
}
