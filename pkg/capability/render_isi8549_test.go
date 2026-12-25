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

package capability

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/K8squad/K8squad/api/v1alpha1"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// staleLapClient reproduces the ISI-8549 wedge: an assembly lap reading
// through a stale cache sees NotFound for a per-run ConfigMap an earlier
// lap already created, so its Create hits AlreadyExists on the API server.
// createErr, when set, overrides Create to exercise fail-closed paths.
func staleLapClient(t *testing.T, prefix string, createErr error, objs ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(s))
	require.NoError(t, clientgoscheme.AddToScheme(s))
	return fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.ConfigMap); ok && strings.HasPrefix(key.Name, prefix) {
					return apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, key.Name)
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if createErr != nil {
					return createErr
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()
}

// ISI-8549: a requeued assembly lap racing a stale read must adopt the
// per-run skill ConfigMap an earlier lap created instead of wedging the run
// in a create/AlreadyExists error loop.
func TestEnsureSkillConfigMapsRequeueRaceAdoptsExisting(t *testing.T) {
	run := newRun()
	skills := []GrantedSkill{inlineSkill("task-io", []string{"task-io:read"})}

	lap1 := skillsClient(t)
	require.NoError(t, EnsureSkillConfigMaps(context.Background(), lap1, run, skills))
	var created corev1.ConfigMapList
	require.NoError(t, lap1.List(context.Background(), &created, client.InNamespace(runNS)))
	require.Len(t, created.Items, 1)

	objs := make([]client.Object, 0, len(created.Items))
	for i := range created.Items {
		objs = append(objs, &created.Items[i])
	}
	stale := staleLapClient(t, "ksquad-run-r1-", nil, objs...)
	require.NoError(t, EnsureSkillConfigMaps(context.Background(), stale, run, skills))

	var live corev1.ConfigMapList
	require.NoError(t, stale.List(context.Background(), &live, client.InNamespace(runNS)))
	assert.Len(t, live.Items, 1)
}

// Fail-closed: any Create error other than AlreadyExists still aborts the
// skill projection.
func TestEnsureSkillConfigMapsRequeueRaceCreateErrorFailsClosed(t *testing.T) {
	run := newRun()
	skills := []GrantedSkill{inlineSkill("task-io", []string{"task-io:read"})}

	lap1 := skillsClient(t)
	require.NoError(t, EnsureSkillConfigMaps(context.Background(), lap1, run, skills))
	var created corev1.ConfigMapList
	require.NoError(t, lap1.List(context.Background(), &created, client.InNamespace(runNS)))

	objs := make([]client.Object, 0, len(created.Items))
	for i := range created.Items {
		objs = append(objs, &created.Items[i])
	}
	stale := staleLapClient(t, "ksquad-run-r1-", apierrors.NewInternalError(assert.AnError), objs...)
	err := EnsureSkillConfigMaps(context.Background(), stale, run, skills)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "create skill configmap")
}

// ISI-8549, MCP map: same deterministic-name race - an earlier lap already
// created the per-run MCP ConfigMap, the stale read misses it, and the
// reconcile adopts it instead of wedging.
func TestEnsureMCPConfigMapRequeueRaceAdoptsExisting(t *testing.T) {
	run := newRun()
	eps := []Endpoint{httpEndpoint()}

	desired, err := MCPConfigMapFor(run, eps)
	require.NoError(t, err)

	lap1 := skillsClient(t, desired)
	require.NoError(t, EnsureMCPConfigMap(context.Background(), lap1, run, eps))

	stale := staleLapClient(t, "ksquad-run-r1-", nil, desired)
	require.NoError(t, EnsureMCPConfigMap(context.Background(), stale, run, eps))
}

// Fail-closed: non-AlreadyExists Create errors on the MCP map still abort.
func TestEnsureMCPConfigMapRequeueRaceCreateErrorFailsClosed(t *testing.T) {
	run := newRun()
	eps := []Endpoint{httpEndpoint()}

	desired, err := MCPConfigMapFor(run, eps)
	require.NoError(t, err)

	stale := staleLapClient(t, "ksquad-run-r1-", apierrors.NewInternalError(assert.AnError), desired)
	err = EnsureMCPConfigMap(context.Background(), stale, run, eps)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "create mcp configmap")
}
