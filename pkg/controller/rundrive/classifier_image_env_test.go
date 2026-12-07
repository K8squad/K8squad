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

package rundrive

import (
	"context"
	"testing"

	api "github.com/K8squad/K8squad/api/v1alpha1"
)

// RuntimeImagesFromEnv reads the default image and per-type overrides from the
// process env; a type with no override resolves through the default (ISI-2889).
func TestRuntimeImagesFromEnv(t *testing.T) {
	ccKey := envImageKey(api.RuntimeTypeClaudeCode)
	env := map[string]string{
		EnvSandboxImage: "registry/default:latest",
		ccKey:           "registry/cc:pinned",
	}
	imgs := RuntimeImagesFromEnv(func(k string) string { return env[k] })

	if imgs.Default != "registry/default:latest" {
		t.Fatalf("Default = %q, want the env default", imgs.Default)
	}
	if got := imgs.ImageFor(api.RuntimeTypeClaudeCode); got != "registry/cc:pinned" {
		t.Fatalf("ImageFor(claude-code) = %q, want the per-type override", got)
	}
	// A type without an override falls through to the default.
	if got := imgs.ImageFor(api.RuntimeTypeOpenClaw); got != "registry/default:latest" {
		t.Fatalf("ImageFor(openclaw) = %q, want the default", got)
	}
	// An unset type with no default resolves to "".
	empty := RuntimeImagesFromEnv(func(string) string { return "" })
	if got := empty.ImageFor(api.RuntimeTypeClaudeCode); got != "" {
		t.Fatalf("ImageFor on an unconfigured resolver = %q, want empty", got)
	}
}

// EffectiveBYOEndpoint fails closed to "no endpoint" for a nil Run or a Run
// with no dispatch agent — no slot hold applies (ISI-7487).
func TestEffectiveBYOEndpointNoAgent(t *testing.T) {
	d := NewEndpointLookup(OperatorDispatchConfig{})
	od, ok := d.(*operatorDispatch)
	if !ok {
		t.Fatalf("NewEndpointLookup did not return *operatorDispatch")
	}

	url, max, err := od.EffectiveBYOEndpoint(context.Background(), nil)
	if err != nil || url != "" || max != 0 {
		t.Fatalf("nil Run = (%q,%d,%v), want (\"\",0,nil)", url, max, err)
	}

	url, max, err = od.EffectiveBYOEndpoint(context.Background(), &api.Run{})
	if err != nil || url != "" || max != 0 {
		t.Fatalf("agent-less Run = (%q,%d,%v), want (\"\",0,nil)", url, max, err)
	}
}
