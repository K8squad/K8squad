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

// Package exportjob is the finalize-export writer-Job builder (ISI-8621, ISI-8596 Option A). On an
// agentsubstrate (vanilla substrate) Run reaching terminal success, the control plane materializes the
// finalized workspace tree from the external ate-snapshots RustFS S3 bucket onto the per-Project PVC
// via a short-lived writer Job. This package builds ONLY that Job spec — a pure function, no cluster
// calls — so the invariants are unit-testable without a Kubernetes API.
//
// S3-free control plane (hard constraint, ISI-8621). The control-plane binary carries NO S3 SDK. All
// object-storage access lives inside the config-supplied ExportImage: the image reads the snapshot
// under atespaces/{atespace}/tags/{tagId}/ from RUSTFS_ENDPOINT using S3 credentials projected from a
// Secret, and writes the tree into the Project PVC mounted read-write at /workspace. The atomic
// temp-dir+rename swap that makes the browse-target flip coherent happens INSIDE the image; this Job
// just runs it to completion and the control plane advances the browse-target only on Job success.
//
// Least privilege. The container runs non-root with ALL capabilities dropped. It does NOT set
// ReadOnlyRootFilesystem (unlike readerpod): the whole point is to WRITE the PVC, and the export tool
// also needs a writable workdir for its staging temp-dir. The PVC is mounted ReadWrite (ReadOnly:false)
// — this is the one writer, run only once the terminal phase has released the RWO claim.
package exportjob

import (
	"errors"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Default resource + lifetime + retry bounds. The writer is a transient copy-from-S3-to-PVC job; it
// needs little, must not hang forever, and should retry at most once (a second failure is a real
// problem to surface, not to mask behind endless backoff).
const (
	defaultCPULimit          = "500m"
	defaultMemoryLimit       = "512Mi"
	defaultActiveDeadlineSec = int64(1800) // 30 min: a hung export self-terminates.
	defaultBackoffLimit      = int32(1)    // one retry; a second failure surfaces rather than loops.
)

// targetDir is the in-container mount + export target for the Project PVC. The export image writes the
// finalized tree here and the KSQUAD_TARGET_DIR env names it so the image needs no hardcoded path.
const targetDir = "/workspace"

// pvcVolume is the Job pod's PVC volume name.
const pvcVolume = "project-rw"

// Config is the host-supplied finalize-export tunable surface, projected from the operator env by
// cmd/operator. Enabled is the feature flag: the finalize-export reconciler is inert (registered as a
// no-op) until ops turn it on, so the lane ships dark.
type Config struct {
	Enabled           bool   // the finalize-export feature flag; false ⇒ reconciler is a no-op (default)
	Namespace         string // default Job namespace when a Spec does not pin one
	ExportImage       string // the S3-capable export image (required when Enabled); NEVER hardcoded
	RustfsEndpoint    string // the ate-snapshots RustFS S3 endpoint, injected as RUSTFS_ENDPOINT
	S3SecretName      string // Secret holding S3 creds, projected whole via EnvFrom (required when Enabled)
	CPULimit          string // "" ⇒ defaultCPULimit
	MemoryLimit       string // "" ⇒ defaultMemoryLimit
	ActiveDeadlineSec int64  // hung-export self-terminate deadline; 0 ⇒ defaultActiveDeadlineSec
}

// Spec is a single finalize-export request. It is SERVER-DERIVED (never a request body): the Run id,
// Project PVC, S3 coordinates (atespace/tagId, from the coord ate-snapshot row) and the writer
// ServiceAccount all come from the Run's coord record and the ate-snapshot artifact, so a caller can
// never widen the mount or the credential scope.
type Spec struct {
	RunID          string // the terminal-success Run whose tree is being finalized (Job name seed)
	ProjectPVCName string // the Run's Project PVC, mounted ReadWrite at /workspace
	Atespace       string // S3 key component: atespaces/{Atespace}/tags/{TagID}/ (from the ate-snapshot row)
	TagID          string // S3 key component: the snapshot tag id (from the ate-snapshot row)
	Namespace      string // the Team's sandbox namespace where the Project PVC lives; "" ⇒ cfg.Namespace
	ExportSAName   string // the ServiceAccount the writer runs as (never broader than the Run's own)
}

// Validate rejects an under-specified request BEFORE any Job is created — a writer with no PVC, no run,
// no SA, or no S3 coordinates would be a correctness or privilege hole, so it fails closed.
func (s Spec) Validate() error {
	switch {
	case s.RunID == "":
		return errors.New("exportjob: Spec.RunID required")
	case s.ProjectPVCName == "":
		return errors.New("exportjob: Spec.ProjectPVCName required")
	case s.Atespace == "":
		return errors.New("exportjob: Spec.Atespace required (S3 key component)")
	case s.TagID == "":
		return errors.New("exportjob: Spec.TagID required (S3 key component)")
	case s.ExportSAName == "":
		return errors.New("exportjob: Spec.ExportSAName required (least-privilege writer scope)")
	}
	return nil
}

// JobName derives the finalize-export Job's name from the Run id. It is deterministic so a duplicate
// launch for the same Run collides (Create returns AlreadyExists) rather than spawning a second
// writer — the idempotency the reconciler relies on.
func JobName(runID string) string { return "snapshot-export-" + runID }

func withDefaults(cfg Config) Config {
	if cfg.Namespace == "" {
		cfg.Namespace = "default"
	}
	if cfg.CPULimit == "" {
		cfg.CPULimit = defaultCPULimit
	}
	if cfg.MemoryLimit == "" {
		cfg.MemoryLimit = defaultMemoryLimit
	}
	if cfg.ActiveDeadlineSec == 0 {
		cfg.ActiveDeadlineSec = defaultActiveDeadlineSec
	}
	return cfg
}

// BuildJob constructs the short-lived finalize-export writer Job for spec. It encodes the ISI-8621
// invariants structurally: the single container runs the config-supplied ExportImage (never a
// hardcoded image), the Project PVC is mounted READ-WRITE at /workspace, the S3 coordinates + endpoint
// + target dir ride as env, S3 credentials are projected whole from cfg.S3SecretName via EnvFrom, the
// pod runs non-root with ALL capabilities dropped, and an ActiveDeadlineSeconds + small BackoffLimit
// bound a hung or failing export. It is a pure function (no cluster calls) so the invariants are
// unit-testable without a Kubernetes API.
func BuildJob(spec Spec, cfg Config) *batchv1.Job {
	cfg = withDefaults(cfg)
	ns := spec.Namespace
	if ns == "" {
		ns = cfg.Namespace
	}
	limits := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse(cfg.CPULimit),
		corev1.ResourceMemory: resource.MustParse(cfg.MemoryLimit),
	}
	deadline := cfg.ActiveDeadlineSec
	backoff := defaultBackoffLimit

	labels := map[string]string{
		"app":            "k8squad-snapshot-export",
		"k8squad.io/run": spec.RunID,
	}

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      JobName(spec.RunID),
			Namespace: ns,
			Labels:    labels,
			Annotations: map[string]string{
				"k8squad.io/run-id": spec.RunID,
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:          &backoff,
			ActiveDeadlineSeconds: &deadline,
			Completions:           ptrTo[int32](1),
			Parallelism:           ptrTo[int32](1),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					ServiceAccountName:            spec.ExportSAName,
					RestartPolicy:                 corev1.RestartPolicyNever,
					ActiveDeadlineSeconds:         &deadline,
					TerminationGracePeriodSeconds: ptrTo[int64](5),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: ptrTo(true),
						RunAsUser:    ptrTo[int64](1000),
						RunAsGroup:   ptrTo[int64](1000),
						FSGroup:      ptrTo[int64](1000),
						SeccompProfile: &corev1.SeccompProfile{
							Type: corev1.SeccompProfileTypeRuntimeDefault,
						},
					},
					Volumes: []corev1.Volume{{
						Name: pvcVolume,
						VolumeSource: corev1.VolumeSource{
							PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
								ClaimName: spec.ProjectPVCName,
								// The writer MUST write the PVC — this is the one finalize-export writer,
								// run only after the terminal phase released the RWO claim.
								ReadOnly: false,
							},
						},
					}},
					Containers: []corev1.Container{{
						Name:  "export",
						Image: cfg.ExportImage,
						Env: []corev1.EnvVar{
							{Name: "KSQUAD_ATESPACE", Value: spec.Atespace},
							{Name: "KSQUAD_SNAPSHOT_TAG", Value: spec.TagID},
							{Name: "KSQUAD_TARGET_DIR", Value: targetDir},
							{Name: "RUSTFS_ENDPOINT", Value: cfg.RustfsEndpoint},
						},
						// S3 credentials are projected WHOLE from the config-supplied Secret so no
						// credential material is ever echoed into the Job spec, env literals or logs.
						EnvFrom: []corev1.EnvFromSource{{
							SecretRef: &corev1.SecretEnvSource{
								LocalObjectReference: corev1.LocalObjectReference{Name: cfg.S3SecretName},
							},
						}},
						VolumeMounts: []corev1.VolumeMount{{
							Name:      pvcVolume,
							MountPath: targetDir,
							ReadOnly:  false, // the writer writes the finalized tree here
						}},
						Resources: corev1.ResourceRequirements{Limits: limits, Requests: limits},
						SecurityContext: &corev1.SecurityContext{
							// NOT ReadOnlyRootFilesystem: the export tool stages into a writable workdir
							// and writes the PVC; non-root + drop-ALL-caps remain the posture.
							AllowPrivilegeEscalation: ptrTo(false),
							RunAsNonRoot:             ptrTo(true),
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
					}},
				},
			},
		},
	}
}

// ptrTo returns a pointer to v — the optional-pointer helper the Job spec literals need.
func ptrTo[T any](v T) *T { return &v }
