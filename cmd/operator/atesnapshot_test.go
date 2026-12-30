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

package main

import (
	"testing"

	"github.com/K8squad/K8squad/internal/runsource"
	wire "github.com/K8squad/K8squad/pkg/a2a"
)

// TestParseAtePointerURI pins the canonical pointer spelling the dispatch lane emits and the
// runsource writer persists — the reader (meta->>atespace / meta->>tagId) and the export Job's S3
// key (atespaces/{a}/tags/{t}/) both depend on it.
func TestParseAtePointerURI(t *testing.T) {
	p, err := parseAtePointerURI("ate://atespaces/default/tags/1cd705dd-498a-49f0-8744-61530e82fcec")
	if err != nil {
		t.Fatalf("parseAtePointerURI: %v", err)
	}
	if p.Atespace != "default" || p.TagID != "1cd705dd-498a-49f0-8744-61530e82fcec" {
		t.Fatalf("pointer = %+v, want {default 1cd705dd-...}", p)
	}
	for _, bad := range []string{
		"",
		"ate://atespaces/default",
		"ate://atespaces//tags/t",
		"ate://atespaces/a/tags/",
		"ate://atespaces/a/extra/tags/t",
		"ate://atespaces/a/tags/t/extra",
		"s3://atespaces/a/tags/t",
	} {
		if _, err := parseAtePointerURI(bad); err == nil {
			t.Fatalf("parseAtePointerURI(%q) = nil error, want refusal", bad)
		}
	}
}

// TestAtePointerFromArtifacts pins the backend gate: only a kind="ate-snapshot" ref yields a
// pointer; other kinds and malformed pointers are skipped (never an error, never a gate); an empty
// set is the inhouse no-op.
func TestAtePointerFromArtifacts(t *testing.T) {
	refs := []wire.ArtifactRef{
		{Kind: "patch", URI: "sha256:abc"},
		{Kind: "ate-snapshot", URI: "ate://atespaces/default/tags/tag-1"},
	}
	p, ok := atePointerFromArtifacts(refs)
	if !ok || p != (runsource.AteSnapshotPointer{Atespace: "default", TagID: "tag-1"}) {
		t.Fatalf("atePointerFromArtifacts = (%+v, %v), want {default tag-1}", p, ok)
	}
	if p, ok := atePointerFromArtifacts(nil); ok || p != (runsource.AteSnapshotPointer{}) {
		t.Fatalf("empty artifacts = (%+v, %v), want the inhouse no-op", p, ok)
	}
	if _, ok := atePointerFromArtifacts([]wire.ArtifactRef{{Kind: "ate-snapshot", URI: "not-a-pointer"}}); ok {
		t.Fatalf("malformed pointer accepted, want skip")
	}
}
