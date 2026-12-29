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

package exportjob

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func validSpec() Spec {
	return Spec{
		RunID:          "11111111-1111-4111-8111-111111111111",
		ProjectPVCName: "workspace-project-demo",
		Atespace:       "space-a",
		TagID:          "tag-9",
		Namespace:      "squad-alpha",
		ExportSAName:   "ksquad-agent",
	}
}

func validConfig() Config {
	return Config{
		Enabled:        true,
		ExportImage:    "ghcr.io/k8squad/snapshot-export:v1",
		RustfsEndpoint: "http://rustfs.ate-snapshots.svc:9000",
		S3SecretName:   "ate-snapshots-s3",
	}
}

// TestValidate_FailsClosed proves an under-specified Spec is rejected before any Job is built.
func TestValidate_FailsClosed(t *testing.T) {
	for name, mut := range map[string]func(*Spec){
		"no run":      func(s *Spec) { s.RunID = "" },
		"no pvc":      func(s *Spec) { s.ProjectPVCName = "" },
		"no atespace": func(s *Spec) { s.Atespace = "" },
		"no tag":      func(s *Spec) { s.TagID = "" },
		"no sa":       func(s *Spec) { s.ExportSAName = "" },
	} {
		s := validSpec()
		mut(&s)
		if err := s.Validate(); err == nil {
			t.Fatalf("%s: Validate() = nil, want a fail-closed error", name)
		}
	}
	if err := validSpec().Validate(); err != nil {
		t.Fatalf("valid spec Validate() = %v, want nil", err)
	}
}

// TestBuildJob_NameIsDeterministic proves the Job name is snapshot-export-<runID> so a duplicate
// launch collides (AlreadyExists) rather than spawning a second writer — the idempotency the
// reconciler relies on.
func TestBuildJob_NameIsDeterministic(t *testing.T) {
	j := BuildJob(validSpec(), validConfig())
	if want := "snapshot-export-" + validSpec().RunID; j.Name != want {
		t.Fatalf("Job name = %q, want %q", j.Name, want)
	}
	if j.Namespace != "squad-alpha" {
		t.Fatalf("Job namespace = %q, want squad-alpha (from Spec)", j.Namespace)
	}
}

// TestBuildJob_ImageEndpointSecretFromConfig proves the image, endpoint and S3 Secret all come from
// Config — none is hardcoded in the builder.
func TestBuildJob_ImageEndpointSecretFromConfig(t *testing.T) {
	cfg := validConfig()
	cfg.ExportImage = "example.com/custom-export:test"
	cfg.RustfsEndpoint = "http://custom-endpoint:1234"
	cfg.S3SecretName = "custom-s3-secret"
	j := BuildJob(validSpec(), cfg)

	c := j.Spec.Template.Spec.Containers[0]
	if c.Image != "example.com/custom-export:test" {
		t.Fatalf("container image = %q, want the Config image (not hardcoded)", c.Image)
	}
	if got := envValue(c.Env, "RUSTFS_ENDPOINT"); got != "http://custom-endpoint:1234" {
		t.Fatalf("RUSTFS_ENDPOINT = %q, want the Config endpoint", got)
	}
	if len(c.EnvFrom) != 1 || c.EnvFrom[0].SecretRef == nil || c.EnvFrom[0].SecretRef.Name != "custom-s3-secret" {
		t.Fatalf("EnvFrom = %+v, want one SecretRef to the Config secret", c.EnvFrom)
	}
}

// TestBuildJob_EnvCoordinatesPresent proves the 4 export env vars carry the Spec/Config coordinates.
func TestBuildJob_EnvCoordinatesPresent(t *testing.T) {
	c := BuildJob(validSpec(), validConfig()).Spec.Template.Spec.Containers[0]
	for k, want := range map[string]string{
		"KSQUAD_ATESPACE":     "space-a",
		"KSQUAD_SNAPSHOT_TAG": "tag-9",
		"KSQUAD_TARGET_DIR":   "/workspace",
		"RUSTFS_ENDPOINT":     "http://rustfs.ate-snapshots.svc:9000",
	} {
		if got := envValue(c.Env, k); got != want {
			t.Fatalf("env %s = %q, want %q", k, got, want)
		}
	}
}

// TestBuildJob_PVCMountedReadWrite proves the Project PVC is mounted READ-WRITE at /workspace — the
// writer must write the finalized tree, unlike the read-only File Explorer reader pod.
func TestBuildJob_PVCMountedReadWrite(t *testing.T) {
	ps := BuildJob(validSpec(), validConfig()).Spec.Template.Spec

	var vol *corev1.Volume
	for i := range ps.Volumes {
		if ps.Volumes[i].PersistentVolumeClaim != nil {
			vol = &ps.Volumes[i]
		}
	}
	if vol == nil {
		t.Fatalf("no PVC volume on the writer pod")
	}
	if vol.PersistentVolumeClaim.ClaimName != "workspace-project-demo" {
		t.Fatalf("PVC claim = %q, want the Spec Project PVC", vol.PersistentVolumeClaim.ClaimName)
	}
	if vol.PersistentVolumeClaim.ReadOnly {
		t.Fatalf("PVC volume ReadOnly = true, want false (writer must write)")
	}
	mnt := ps.Containers[0].VolumeMounts[0]
	if mnt.MountPath != "/workspace" || mnt.ReadOnly {
		t.Fatalf("mount = %+v, want /workspace ReadOnly=false", mnt)
	}
}

// TestBuildJob_SecurityPosture proves the non-root + drop-ALL-caps posture, and that
// ReadOnlyRootFilesystem is NOT forced (the writer needs a writable workdir).
func TestBuildJob_SecurityPosture(t *testing.T) {
	ps := BuildJob(validSpec(), validConfig()).Spec.Template.Spec
	if ps.SecurityContext == nil || ps.SecurityContext.RunAsNonRoot == nil || !*ps.SecurityContext.RunAsNonRoot {
		t.Fatalf("pod RunAsNonRoot not set true")
	}
	sc := ps.Containers[0].SecurityContext
	if sc == nil {
		t.Fatalf("container has no SecurityContext")
	}
	if sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot {
		t.Fatalf("container RunAsNonRoot not set true")
	}
	if sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
		t.Fatalf("AllowPrivilegeEscalation not set false")
	}
	if sc.Capabilities == nil || len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" {
		t.Fatalf("capabilities = %+v, want Drop ALL", sc.Capabilities)
	}
	if sc.ReadOnlyRootFilesystem != nil && *sc.ReadOnlyRootFilesystem {
		t.Fatalf("ReadOnlyRootFilesystem = true, want unset/false (writer needs a writable workdir)")
	}
}

// TestBuildJob_BoundedRetry proves the Job is bounded: RestartPolicy Never, a small BackoffLimit, and
// an ActiveDeadlineSeconds so a hung export self-terminates.
func TestBuildJob_BoundedRetry(t *testing.T) {
	j := BuildJob(validSpec(), validConfig())
	if j.Spec.BackoffLimit == nil || *j.Spec.BackoffLimit != 1 {
		t.Fatalf("BackoffLimit = %v, want 1", j.Spec.BackoffLimit)
	}
	if j.Spec.ActiveDeadlineSeconds == nil || *j.Spec.ActiveDeadlineSeconds != defaultActiveDeadlineSec {
		t.Fatalf("ActiveDeadlineSeconds = %v, want %d", j.Spec.ActiveDeadlineSeconds, defaultActiveDeadlineSec)
	}
	if j.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Fatalf("RestartPolicy = %q, want Never", j.Spec.Template.Spec.RestartPolicy)
	}
}

func envValue(env []corev1.EnvVar, name string) string {
	for _, e := range env {
		if e.Name == name {
			return e.Value
		}
	}
	return ""
}
