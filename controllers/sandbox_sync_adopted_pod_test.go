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
	"errors"
	"sync"
	"sync/atomic"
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
				"cluster-autoscaler.kubernetes.io/safe-to-evict":      "true",
				sandboxv1beta1.SandboxPropagatedLabelsAnnotation:      "app,agents.x-k8s.io/warm-pool-member",
				sandboxv1beta1.SandboxPropagatedAnnotationsAnnotation: "cluster-autoscaler.kubernetes.io/safe-to-evict",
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

func TestSyncAdoptedPodMetadata_DedupesStaleCacheRaceWithReconcilePod(t *testing.T) {
	ctx := context.Background()
	scheme := syncAdoptedTestScheme(t)
	isCtrl := true

	makeSandboxAndPod := func() (*sandboxv1beta1.Sandbox, *corev1.Pod) {
		sb := &sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "warm-race",
				Namespace: "default",
				UID:       types.UID("sb-race-uid"),
			},
			Spec: sandboxv1beta1.SandboxSpec{
				SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
					PodTemplate: sandboxv1beta1.PodTemplate{
						ObjectMeta: sandboxv1beta1.PodMetadata{
							Labels: map[string]string{
								"sandbox.users.io/environment-id": "env-race",
							},
						},
					},
				},
			},
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "warm-race",
				Namespace:       "default",
				UID:             types.UID("pod-race-uid"),
				ResourceVersion: "100",
				Labels: map[string]string{
					sandboxLabel:                     NameHash("warm-race"),
					sandboxv1beta1.SandboxUIDLabel:   string(sb.UID),
					"sandbox.users.io/warm-pool-tag": "pool-a",
				},
				Annotations: map[string]string{
					sandboxv1beta1.SandboxPropagatedLabelsAnnotation: "sandbox.users.io/warm-pool-tag",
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
		return sb, pod
	}

	t.Run("SyncAdoptedPodMetadata then reconcilePod with stale cached Pod issues single PATCH", func(t *testing.T) {
		sb, pod := makeSandboxAndPod()
		stalePod := pod.DeepCopy()

		var podPatches atomic.Int32
		var serveStalePod atomic.Bool
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sb, pod).
			WithIndex(&corev1.Pod{}, podSandboxNameHashIndex, func(obj client.Object) []string {
				if val, ok := obj.GetLabels()[sandboxLabel]; ok {
					return []string{val}
				}
				return nil
			}).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if serveStalePod.Load() {
						if p, ok := obj.(*corev1.Pod); ok && key.Name == stalePod.Name && key.Namespace == stalePod.Namespace {
							stalePod.DeepCopyInto(p)
							return nil
						}
					}
					return cl.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if serveStalePod.Load() {
						if pl, ok := list.(*corev1.PodList); ok {
							pl.Items = []corev1.Pod{*stalePod.DeepCopy()}
							return nil
						}
					}
					return cl.List(ctx, list, opts...)
				},
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*corev1.Pod); ok {
						podPatches.Add(1)
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).
			Build()

		reconciler := &SandboxReconciler{Client: c, Scheme: scheme, Tracer: asmetrics.NewNoOp()}

		require.NoError(t, reconciler.SyncAdoptedPodMetadata(ctx, sb))
		require.Equal(t, int32(1), podPatches.Load())

		// Simulate informer lag: reconcilePod still sees the pre-patch RV "100".
		serveStalePod.Store(true)
		gotPod, err := reconciler.reconcilePod(ctx, sb, NameHash(sb.Name), nil)
		require.NoError(t, err)
		require.NotNil(t, gotPod)
		require.Equal(t, "env-race", gotPod.Labels["sandbox.users.io/environment-id"])
		require.Equal(t, int32(1), podPatches.Load(), "reconcilePod must not repeat an identical PATCH against a stale Pod RV")

		// Once the Sandbox template changes (different patch bytes), even on the same RV,
		// reconcilePod must issue a fresh PATCH.
		sbChanged := sb.DeepCopy()
		sbChanged.Spec.PodTemplate.ObjectMeta.Labels["sandbox.users.io/environment-id"] = "env-changed"
		_, err = reconciler.reconcilePod(ctx, sbChanged, NameHash(sbChanged.Name), nil)
		require.NoError(t, err)
		require.Equal(t, int32(2), podPatches.Load(), "different desired metadata must not be suppressed")
	})

	t.Run("reconcilePod then SyncAdoptedPodMetadata with stale cached Pod issues single PATCH", func(t *testing.T) {
		sb, pod := makeSandboxAndPod()
		stalePod := pod.DeepCopy()

		var podPatches atomic.Int32
		var serveStalePod atomic.Bool
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sb, pod).
			WithIndex(&corev1.Pod{}, podSandboxNameHashIndex, func(obj client.Object) []string {
				if val, ok := obj.GetLabels()[sandboxLabel]; ok {
					return []string{val}
				}
				return nil
			}).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if serveStalePod.Load() {
						if p, ok := obj.(*corev1.Pod); ok && key.Name == stalePod.Name && key.Namespace == stalePod.Namespace {
							stalePod.DeepCopyInto(p)
							return nil
						}
					}
					return cl.Get(ctx, key, obj, opts...)
				},
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*corev1.Pod); ok {
						podPatches.Add(1)
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).
			Build()

		reconciler := &SandboxReconciler{Client: c, Scheme: scheme, Tracer: asmetrics.NewNoOp()}

		_, err := reconciler.reconcilePod(ctx, sb, NameHash(sb.Name), nil)
		require.NoError(t, err)
		require.Equal(t, int32(1), podPatches.Load())

		serveStalePod.Store(true)
		require.NoError(t, reconciler.SyncAdoptedPodMetadata(ctx, sb))
		require.Equal(t, int32(1), podPatches.Load(), "SyncAdoptedPodMetadata must not repeat reconcilePod's identical PATCH")
	})

	t.Run("external Pod RV drift, Pod UID replacement, TTL expiry, and failed PATCH never suppress", func(t *testing.T) {
		sb, pod := makeSandboxAndPod()
		currentPod := pod.DeepCopy()
		now := time.Now()

		var podPatches atomic.Int32
		var failNextPatch atomic.Bool
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sb, pod).
			WithIndex(&corev1.Pod{}, podSandboxNameHashIndex, func(obj client.Object) []string {
				if val, ok := obj.GetLabels()[sandboxLabel]; ok {
					return []string{val}
				}
				return nil
			}).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if p, ok := obj.(*corev1.Pod); ok && key.Name == currentPod.Name && key.Namespace == currentPod.Namespace {
						currentPod.DeepCopyInto(p)
						return nil
					}
					return cl.Get(ctx, key, obj, opts...)
				},
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*corev1.Pod); ok {
						if failNextPatch.Swap(false) {
							return errors.New("transient apiserver error")
						}
						podPatches.Add(1)
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).
			Build()

		reconciler := &SandboxReconciler{Client: c, Scheme: scheme, Tracer: asmetrics.NewNoOp()}
		reconciler.podMetaSync.now = func() time.Time { return now }

		// Failed PATCH must not record dedup state.
		failNextPatch.Store(true)
		require.Error(t, reconciler.SyncAdoptedPodMetadata(ctx, sb))
		require.Equal(t, int32(0), podPatches.Load())

		// Retry succeeds and records RV "100".
		require.NoError(t, reconciler.SyncAdoptedPodMetadata(ctx, sb))
		require.Equal(t, int32(1), podPatches.Load())

		// External drift: Pod RV advanced to "105" with stale labels -> must patch again.
		currentPod.ResourceVersion = "105"
		require.NoError(t, reconciler.SyncAdoptedPodMetadata(ctx, sb))
		require.Equal(t, int32(2), podPatches.Load())

		// Pod recreated with new UID on same RV "105" -> must patch again.
		currentPod.UID = types.UID("pod-recreated-uid")
		require.NoError(t, reconciler.SyncAdoptedPodMetadata(ctx, sb))
		require.Equal(t, int32(3), podPatches.Load())

		// TTL expired -> must patch again.
		now = now.Add(podMetadataSyncTTL + time.Second)
		require.NoError(t, reconciler.SyncAdoptedPodMetadata(ctx, sb))
		require.Equal(t, int32(4), podPatches.Load())
	})

	t.Run("concurrent SyncAdoptedPodMetadata and reconcilePod serialize cleanly under race detector", func(t *testing.T) {
		sb, pod := makeSandboxAndPod()
		stalePod := pod.DeepCopy()

		var podPatches atomic.Int32
		inFlight := atomic.Int32{}
		maxConcurrent := atomic.Int32{}

		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sb, pod).
			WithIndex(&corev1.Pod{}, podSandboxNameHashIndex, func(obj client.Object) []string {
				if val, ok := obj.GetLabels()[sandboxLabel]; ok {
					return []string{val}
				}
				return nil
			}).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if p, ok := obj.(*corev1.Pod); ok && key.Name == stalePod.Name && key.Namespace == stalePod.Namespace {
						stalePod.DeepCopyInto(p)
						return nil
					}
					return cl.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if pl, ok := list.(*corev1.PodList); ok {
						pl.Items = []corev1.Pod{*stalePod.DeepCopy()}
						return nil
					}
					return cl.List(ctx, list, opts...)
				},
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*corev1.Pod); ok {
						cur := inFlight.Add(1)
						for {
							prev := maxConcurrent.Load()
							if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
								break
							}
						}
						time.Sleep(5 * time.Millisecond)
						podPatches.Add(1)
						err := cl.Patch(ctx, obj, patch, opts...)
						inFlight.Add(-1)
						return err
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).
			Build()

		reconciler := &SandboxReconciler{Client: c, Scheme: scheme, Tracer: asmetrics.NewNoOp()}

		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 4 {
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				require.NoError(t, reconciler.SyncAdoptedPodMetadata(ctx, sb.DeepCopy()))
			}()
			go func() {
				defer wg.Done()
				<-start
				_, err := reconciler.reconcilePod(ctx, sb.DeepCopy(), NameHash(sb.Name), nil)
				require.NoError(t, err)
			}()
		}
		close(start)
		wg.Wait()

		require.Equal(t, int32(1), maxConcurrent.Load(), "per-Pod lock must serialize concurrent patches")
		require.Equal(t, int32(1), podPatches.Load(), "8 racing callers against the same stale Pod RV must issue strictly 1 PATCH")
	})
}
