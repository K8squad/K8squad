package events

import (
	"testing"

	"go.opentelemetry.io/otel/trace"
)

// Pure-helper coverage (ISI-8006): the trace-reconstruction and subject
// sanitizer helpers carry best-effort error branches the capture/publish
// integration tests skip. Pinning them holds the L5 ratchet floor.

func TestSanitizeToken(t *testing.T) {
	if got := sanitizeToken(""); got != nullSquadToken {
		t.Fatalf("sanitizeToken(\"\") = %q, want %q", got, nullSquadToken)
	}
	if got := sanitizeToken("a.b c*d>e"); got != "a_b_c_d_e" {
		t.Fatalf("sanitizeToken metachars = %q, want a_b_c_d_e", got)
	}
	if got := sanitizeToken("plain"); got != "plain" {
		t.Fatalf("sanitizeToken(plain) = %q, want plain", got)
	}
}

func TestTraceIDFromPayload(t *testing.T) {
	zero := trace.TraceID{}
	cases := map[string][]byte{
		"empty":       nil,
		"bad json":    []byte("{not json"),
		"no trace_id": []byte(`{"other":"x"}`),
		"bad hex":     []byte(`{"trace_id":"zz"}`),
	}
	for name, payload := range cases {
		if got := traceIDFromPayload(payload); got != zero {
			t.Fatalf("traceIDFromPayload(%s) = %v, want zero", name, got)
		}
	}

	valid := "0123456789abcdef0123456789abcdef"
	want, err := trace.TraceIDFromHex(valid)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	if got := traceIDFromPayload([]byte(`{"trace_id":"` + valid + `"}`)); got != want {
		t.Fatalf("traceIDFromPayload(valid) = %v, want %v", got, want)
	}
}

func TestSyntheticSpanID(t *testing.T) {
	// All-zero prefix must still yield a valid (non-zero) span id.
	if sid := syntheticSpanID(trace.TraceID{}); sid == (trace.SpanID{}) {
		t.Fatal("syntheticSpanID produced the invalid all-zero span id")
	}
	// Non-zero prefix is copied verbatim.
	var tid trace.TraceID
	copy(tid[:], []byte{1, 2, 3, 4, 5, 6, 7, 8})
	sid := syntheticSpanID(tid)
	if sid != (trace.SpanID{1, 2, 3, 4, 5, 6, 7, 8}) {
		t.Fatalf("syntheticSpanID prefix copy = %v", sid)
	}
}
