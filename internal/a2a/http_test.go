/*
Copyright 2026 The K8squad Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package a2a

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	wire "github.com/K8squad/K8squad/pkg/a2a"
)

// TestHTTPTransportStreamsSupervisorEvents (ISI-4188 gap 6): the transport
// POSTs the task to the supervisor's /task and tails the NDJSON wire.Event
// stream, settling Status from the last status event — the same contract the
// stdio transport fulfills against `shim run`.
func TestHTTPTransportStreamsSupervisorEvents(t *testing.T) {
	var gotTask wire.Task
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/task" || r.Method != http.MethodPost {
			http.Error(w, "nope", http.StatusNotFound)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&gotTask); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		enc := json.NewEncoder(w)
		events := []wire.Event{
			{Seq: 1, A2ATaskID: gotTask.A2ATaskID, Type: wire.EventStatus, Payload: map[string]any{"state": "submitted"}},
			{Seq: 2, A2ATaskID: gotTask.A2ATaskID, Type: wire.EventStatus, Payload: map[string]any{"state": "working"}},
			{Seq: 3, A2ATaskID: gotTask.A2ATaskID, Type: wire.EventTool, Payload: map[string]any{"name": "read", "phase": "result", "ok": true}},
			{Seq: 4, A2ATaskID: gotTask.A2ATaskID, Type: wire.EventStatus, Payload: map[string]any{"state": "completed"}},
		}
		for _, ev := range events {
			if err := enc.Encode(ev); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	tr := &HTTPTransport{URL: func(context.Context, wire.Task) (string, error) { return srv.URL + "/task", nil }}
	sess, err := tr.Submit(context.Background(), wire.Task{
		A2ATaskID:  "run-1",
		WorkItemID: "wi-1",
		Envelope:   wire.Envelope{Input: "read /etc/hostname"},
		ModelRoute: wire.ModelRoute{Endpoint: "http://ollama:11434/v1", Model: "qwen3.8:latest"},
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	// The task envelope crosses the wire intact (model_route included — the
	// pod-side engine renders its provider block from it).
	if gotTask.A2ATaskID != "run-1" || gotTask.ModelRoute.Model != "qwen3.8:latest" {
		t.Fatalf("task mangled in transit: %+v", gotTask)
	}

	var kinds []wire.EventType
	for ev := range sess.Events() {
		kinds = append(kinds, ev.Type)
	}
	if len(kinds) != 4 || kinds[2] != wire.EventTool {
		t.Fatalf("event stream mismatch: %v", kinds)
	}
	st := sess.Status()
	if st.State != "completed" || st.LastSeq != 4 {
		t.Fatalf("terminal status = %+v, want completed@4", st)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestHTTPTransportNon200: a supervisor refusal (409 busy, 500 no runtime)
// is a loud Submit error so the drive loop re-drives instead of tailing an
// error page as an event stream.
func TestHTTPTransportNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "task in flight (one pod = one run)", http.StatusConflict)
	}))
	defer srv.Close()

	tr := &HTTPTransport{URL: func(context.Context, wire.Task) (string, error) { return srv.URL + "/task", nil }}
	_, err := tr.Submit(context.Background(), wire.Task{A2ATaskID: "run-1"})
	if err == nil {
		t.Fatal("expected error on 409")
	}
}

// TestHTTPTransportRequiresResolverAndID mirrors the StdioTransport guards.
func TestHTTPTransportRequiresResolverAndID(t *testing.T) {
	if _, err := (&HTTPTransport{}).Submit(context.Background(), wire.Task{A2ATaskID: "x"}); err == nil {
		t.Fatal("expected error without URL resolver")
	}
	tr := &HTTPTransport{URL: func(context.Context, wire.Task) (string, error) { return "http://x/task", nil }}
	if _, err := tr.Submit(context.Background(), wire.Task{}); err == nil {
		t.Fatal("expected error on empty a2a_task_id")
	}
}

// TestHTTPTransportHeaderFuncSeam (ISI-6058): HeaderFunc's carrier rides the
// POST as request headers so the receiving supervisor/gateway can continue
// the dispatcher's distributed trace — the transport itself stays
// SDK-agnostic (the test asserts only the header pass-through, not any
// telemetry semantics). Without HeaderFunc the request carries only
// Content-Type, byte-identical to the pre-seam wire.
func TestHTTPTransportHeaderFuncSeam(t *testing.T) {
	var gotHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	tr := &HTTPTransport{
		URL: func(context.Context, wire.Task) (string, error) { return srv.URL + "/task", nil },
		HeaderFunc: func(context.Context) map[string]string {
			return map[string]string{"traceparent": "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-01"}
		},
	}
	sess, err := tr.Submit(context.Background(), wire.Task{A2ATaskID: "run-1"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if v := gotHeaders.Get("traceparent"); v != "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-01" {
		t.Errorf("traceparent header = %q, want the HeaderFunc carrier value", v)
	}
	if v := gotHeaders.Get("Content-Type"); v != "application/json" {
		t.Errorf("Content-Type = %q, want application/json (seam must not displace it)", v)
	}

	// No HeaderFunc: nothing leaks, the wire is unchanged.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv2.Close()
	tr2 := &HTTPTransport{URL: func(context.Context, wire.Task) (string, error) { return srv2.URL + "/task", nil }}
	sess2, err := tr2.Submit(context.Background(), wire.Task{A2ATaskID: "run-2"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	_ = sess2.Close()
	if v := gotHeaders.Get("Traceparent"); v != "" {
		t.Errorf("traceparent = %q without HeaderFunc, want empty", v)
	}
}

// TestTaskStateURL (ISI-8036): the read-only state endpoint is derived from the
// supervisor task endpoint (…/task → …/task/state), and a non-task endpoint is
// rejected loudly rather than silently probed.
func TestTaskStateURL(t *testing.T) {
	u, err := taskStateURL("http://10.1.2.3:8080/task")
	if err != nil {
		t.Fatalf("taskStateURL: %v", err)
	}
	if u != "http://10.1.2.3:8080/task/state" {
		t.Fatalf("state URL = %q", u)
	}
	if _, err := taskStateURL("http://10.1.2.3:8080/gateway"); err == nil {
		t.Fatal("a non-/task endpoint must be rejected")
	}
}

// TestHTTPTransportFetchTaskState (ISI-8036): the read-only GET /task/state
// decodes the supervisor's task-state snapshot — the crash-recovery collection
// surface for the agent's final message.
func TestHTTPTransportFetchTaskState(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/task/state" || r.Method != http.MethodGet {
			http.Error(w, "nope", http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("taskid") == "" {
			http.Error(w, "taskid required", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"taskId\":\"run-1\",\"state\":\"completed\",\"deliverableText\":\"I did the thing.\",\"deliverableSeq\":7}"))
	}))
	defer srv.Close()

	tr := &HTTPTransport{}
	st, err := tr.FetchTaskState(context.Background(), srv.URL+"/task", "run-1")
	if err != nil {
		t.Fatalf("FetchTaskState: %v", err)
	}
	if st.TaskID != "run-1" || st.State != "completed" || st.DeliverableText != "I did the thing." || st.DeliverableSeq != 7 {
		t.Fatalf("state = %+v, want the decoded snapshot", st)
	}
}

// TestHTTPTransportFetchTaskStateNon200 (ISI-8036): an unknown-task / no-task
// 404 is a loud error — the caller settles as before instead of mistaking an
// error page for an empty state.
func TestHTTPTransportFetchTaskStateNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unknown task: no task served", http.StatusNotFound)
	}))
	defer srv.Close()

	tr := &HTTPTransport{}
	if _, err := tr.FetchTaskState(context.Background(), srv.URL+"/task", "run-1"); err == nil {
		t.Fatal("expected error on 404")
	}
}
