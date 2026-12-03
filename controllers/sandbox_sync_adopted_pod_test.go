// Copyright 2026 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controllers

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	asmetrics "sigs.k8s.io/agent-sandbox/internal/metrics"
)

func syncAdoptedTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, sandboxv1beta1.AddToScheme(scheme))
	return scheme
}

func TestSyncAdoptedPodMetadata_PatchesMetadataAndLeavesZeroDrift(t *testing.T) {
	ctx := context.Background()
	scheme := syncAdoptedTestScheme(t)

	sb := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "warm-1",
			Namespace:  "default",
			UID:        types.UID("sb-uid-1"),
			Generation: 2,
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					ObjectMeta: sandboxv1beta1.PodMetadata{
						Labels: map[string]string{
							"app":                             "ready",
							"sandbox.users.io/environment-id": "env-123",
						},
						Annotations: map[string]string{
							"custom/annotation": "kept",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "workspace", Image: "image-v1"}},
					},
				},
			},
		},
	}

	isCtrl := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sb.Name,
			Namespace: sb.Namespace,
			UID:       types.UID("pod-uid-1"),
			Labels: map[string]string{
				sandboxLabel:                       NameHash(sb.Name),
				sandboxv1beta1.SandboxUIDLabel:     string(sb.UID),
				"app":                              "ready",
				"agents.x-k8s.io/warm-pool-member": "pool-1",
			},
			Annotations: map[string]string{
				"cluster-autoscaler.kubernetes.io/safe-to-evict":       "true",
				sandboxv1beta1.SandboxPropagatedLabelsAnnotation:       "app,agents.x-k8s.io/warm-pool-member",
				sandboxv1beta1.SandboxPropagatedAnnotationsAnnotation:  "cluster-autoscaler.kubernetes.io/safe-to-evict",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: sandboxv1beta1.GroupVersion.String(),
				Kind:       "Sandbox",
				Name:       sb.Name,
				UID:        sb.UID,
				Controller: &isCtrl,
			}},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "workspace", Image: "image-v1"}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			}},
		},
	}

	var podPatches [][]byte
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(sb, pod).
		WithIndex(&corev1.Pod{}, podSandboxNameHashIndex, podSandboxNameHashIndexer).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, isPod := obj.(*corev1.Pod); isPod {
					data, err := patch.Data(obj)
					require.NoError(t, err)
					podPatches = append(podPatches, data)
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	reconciler := &SandboxReconciler{
		Client: c,
		Scheme: scheme,
		Tracer: asmetrics.NewNoOp(),
	}

	require.NoError(t, reconciler.SyncAdoptedPodMetadata(ctx, sb))
	require.Len(t, podPatches, 1, "expected exactly one targeted Pod metadata patch")

	// Patch must touch only metadata (never Pod.spec).
	var patchDoc map[string]any
	require.NoError(t, json.Unmarshal(podPatches[0], &patchDoc))
	require.Contains(t, patchDoc, "metadata")
	require.NotContains(t, patchDoc, "spec")

	patchedPod := &corev1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), patchedPod))
	require.Equal(t, "env-123", patchedPod.Labels["sandbox.users.io/environment-id"])
	require.Equal(t, string(sb.UID), patchedPod.Labels[sandboxv1beta1.SandboxUIDLabel])
	require.NotContains(t, patchedPod.Labels, "agents.x-k8s.io/warm-pool-member")
	require.Equal(t, "kept", patchedPod.Annotations["custom/annotation"])
	require.NotContains(t, patchedPod.Annotations, "cluster-autoscaler.kubernetes.io/safe-to-evict")

	// Calling reconcilePod afterwards must observe zero drift and issue zero
	// additional Pod patches.
	_, err := reconciler.reconcilePod(ctx, sb, NameHash(sb.Name), nil)
	require.NoError(t, err)
	require.Len(t, podPatches, 1, "SandboxReconciler.reconcilePod must not duplicate the Pod patch")
}

func TestSyncAdoptedPodMetadata_HonorsCustomPodNameAnnotation(t *testing.T) {
	ctx := context.Background()
	scheme := syncAdoptedTestScheme(t)

	sb := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "warm-custom",
			Namespace: "default",
			UID:       types.UID("sb-custom-uid"),
			Annotations: map[string]string{
				sandboxv1beta1.SandboxPodNameAnnotation: "custom-backing-pod",
			},
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					ObjectMeta: sandboxv1beta1.PodMetadata{
						Labels: map[string]string{"sandbox.users.io/environment-id": "env-custom"},
					},
				},
			},
		},
	}

	isCtrl := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "custom-backing-pod",
			Namespace: sb.Namespace,
			UID:       types.UID("pod-custom-uid"),
			Labels: map[string]string{
				sandboxLabel:                   NameHash(sb.Name),
				sandboxv1beta1.SandboxUIDLabel: string(sb.UID),
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: sandboxv1beta1.GroupVersion.String(),
				Kind:       "Sandbox",
				Name:       sb.Name,
				UID:        sb.UID,
				Controller: &isCtrl,
			}},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sb, pod).Build()
	reconciler := &SandboxReconciler{Client: c, Scheme: scheme, Tracer: asmetrics.NewNoOp()}

	require.NoError(t, reconciler.SyncAdoptedPodMetadata(ctx, sb))

	patched := &corev1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), patched))
	require.Equal(t, "env-custom", patched.Labels["sandbox.users.io/environment-id"])
}

func TestSyncAdoptedPodMetadata_RefusesUnsafeStates(t *testing.T) {
	ctx := context.Background()
	scheme := syncAdoptedTestScheme(t)
	now := metav1.Now()
	past := metav1.NewTime(time.Now().Add(-time.Hour))
	isCtrl := true

	baseSandbox := func() *sandboxv1beta1.Sandbox {
		return &sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "warm-guard",
				Namespace: "default",
				UID:       types.UID("sb-guard-uid"),
			},
			Spec: sandboxv1beta1.SandboxSpec{
				SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
					PodTemplate: sandboxv1beta1.PodTemplate{
						ObjectMeta: sandboxv1beta1.PodMetadata{
							Labels: map[string]string{"sandbox.users.io/environment-id": "env-new"},
						},
					},
				},
			},
		}
	}
	basePod := func(ownerUID types.UID) *corev1.Pod {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "warm-guard",
				Namespace: "default",
				UID:       types.UID("pod-guard-uid"),
				Labels:    map[string]string{sandboxLabel: NameHash("warm-guard")},
			},
		}
		if ownerUID != "" {
			p.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: sandboxv1beta1.GroupVersion.String(),
				Kind:       "Sandbox",
				Name:       "warm-guard",
				UID:        ownerUID,
				Controller: &isCtrl,
			}}
		}
		return p
	}

	cases := []struct {
		name              string
		writeBehindWindow time.Duration
		sandbox           func() *sandboxv1beta1.Sandbox
		pod               func() *corev1.Pod
	}{
		{
			name:    "nil sandbox",
			sandbox: func() *sandboxv1beta1.Sandbox { return nil },
			pod:     func() *corev1.Pod { return basePod("sb-guard-uid") },
		},
		{
			name: "empty sandbox UID",
			sandbox: func() *sandboxv1beta1.Sandbox {
				sb := baseSandbox()
				sb.UID = ""
				return sb
			},
			pod: func() *corev1.Pod { return basePod("sb-guard-uid") },
		},
		{
			name: "deleting sandbox",
			sandbox: func() *sandboxv1beta1.Sandbox {
				sb := baseSandbox()
				sb.DeletionTimestamp = &now
				sb.Finalizers = []string{"test/finalizer"}
				return sb
			},
			pod: func() *corev1.Pod { return basePod("sb-guard-uid") },
		},
		{
			name: "suspended sandbox",
			sandbox: func() *sandboxv1beta1.Sandbox {
				sb := baseSandbox()
				sb.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
				return sb
			},
			pod: func() *corev1.Pod { return basePod("sb-guard-uid") },
		},
		{
			name: "expired sandbox",
			sandbox: func() *sandboxv1beta1.Sandbox {
				sb := baseSandbox()
				sb.Spec.Lifecycle = sandboxv1beta1.Lifecycle{ShutdownTime: &past}
				return sb
			},
			pod: func() *corev1.Pod { return basePod("sb-guard-uid") },
		},
		{
			name:              "write-behind window enabled",
			writeBehindWindow: 500 * time.Millisecond,
			sandbox:           baseSandbox,
			pod:               func() *corev1.Pod { return basePod("sb-guard-uid") },
		},
		{
			name:    "missing pod",
			sandbox: baseSandbox,
			pod:     func() *corev1.Pod { return nil },
		},
		{
			name:    "unowned pod",
			sandbox: baseSandbox,
			pod:     func() *corev1.Pod { return basePod("") },
		},
		{
			name:    "foreign-owned pod",
			sandbox: baseSandbox,
			pod:     func() *corev1.Pod { return basePod("other-sandbox-uid") },
		},
		{
			name:    "deleting pod",
			sandbox: baseSandbox,
			pod: func() *corev1.Pod {
				p := basePod("sb-guard-uid")
				p.DeletionTimestamp = &now
				p.Finalizers = []string{"test/finalizer"}
				return p
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var objs []client.Object
			sb := tc.sandbox()
			if sb != nil {
				objs = append(objs, sb)
			}
			pod := tc.pod()
			if pod != nil {
				objs = append(objs, pod)
			}

			patchCount := 0
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objs...).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						patchCount++
						return cl.Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()

			reconciler := &SandboxReconciler{
				Client:            c,
				Scheme:            scheme,
				Tracer:            asmetrics.NewNoOp(),
				WriteBehindWindow: tc.writeBehindWindow,
			}

			require.NoError(t, reconciler.SyncAdoptedPodMetadata(ctx, sb))
			require.Zero(t, patchCount, "unsafe state must never patch the Pod")
		})
	}
}
