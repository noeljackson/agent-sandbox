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
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandboxcontrollers "sigs.k8s.io/agent-sandbox/controllers"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/extensions/controllers/queue"
	asmetrics "sigs.k8s.io/agent-sandbox/internal/metrics"
)

func buildRunningWarmPod(sb *sandboxv1beta1.Sandbox) *corev1.Pod {
	isCtrl := true
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sb.Name,
			Namespace: sb.Namespace,
			UID:       types.UID(sb.Name + "-pod-uid"),
			Labels: map[string]string{
				"agents.x-k8s.io/sandbox-name-hash": sandboxcontrollers.NameHash(sb.Name),
				sandboxv1beta1.SandboxUIDLabel:      string(sb.UID),
				"app":                               "ready",
			},
			Annotations: map[string]string{
				"cluster-autoscaler.kubernetes.io/safe-to-evict":      "true",
				sandboxv1beta1.SandboxPropagatedLabelsAnnotation:      "app",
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
		Spec: *sb.Spec.PodTemplate.Spec.DeepCopy(),
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			PodIP: testNetworkedPodIP,
			PodIPs: []corev1.PodIP{{IP: testNetworkedPodIP}},
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			}},
		},
	}
}

func TestSandboxClaimAdoption_InlinePodPatchOverlapsStatusAndAvoidsDuplicatePatch(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme()
	template, pool, claim := adoptionReadyFixtures()
	member := buildReadyWarmMember(t, pool, template, "ready-pool-inline")
	pod := buildRunningWarmPod(member)

	// Prove PATCH Pod and PATCH SandboxClaim/status actually overlap concurrently
	// using a two-party rendezvous barrier with a bounded timeout.
	claimStatusEntered := make(chan struct{})
	podPatchEntered := make(chan struct{})
	var overlapped atomic.Bool
	var podPatchCount atomic.Int32

	baseInterceptor := bumpGenerationOnSandboxSpecPatch()
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(template, pool, member, pod, claim).
		WithStatusSubresource(claim, member, pool).
		WithIndex(&corev1.Pod{}, ".metadata.labels[agents.x-k8s.io/sandbox-name-hash]", func(rawObj client.Object) []string {
			p, ok := rawObj.(*corev1.Pod)
			if !ok {
				return nil
			}
			if hash := p.Labels["agents.x-k8s.io/sandbox-name-hash"]; hash != "" {
				return []string{hash}
			}
			return nil
		}).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, isPod := obj.(*corev1.Pod); isPod {
					if podPatchCount.Add(1) == 1 {
						close(podPatchEntered)
						select {
						case <-claimStatusEntered:
							overlapped.Store(true)
						case <-time.After(2 * time.Second):
						}
					}
				}
				return baseInterceptor.Patch(ctx, cl, obj, patch, opts...)
			},
			SubResourcePatch: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if _, isClaim := obj.(*extensionsv1beta1.SandboxClaim); isClaim && subResourceName == "status" {
					select {
					case <-claimStatusEntered:
					default:
						close(claimStatusEntered)
					}
					select {
					case <-podPatchEntered:
						overlapped.Store(true)
					case <-time.After(2 * time.Second):
					}
				}
				return cl.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	sandboxReconciler := &sandboxcontrollers.SandboxReconciler{
		Client: c,
		Scheme: scheme,
		Tracer: asmetrics.NewNoOp(),
	}
	warmQueue := queue.NewSimpleSandboxQueue()
	warmQueue.Add(queue.GetNamespacedWarmPoolName(pool.Namespace, pool.Name), queue.SandboxKey{Namespace: member.Namespace, Name: member.Name})

	claimReconciler := &SandboxClaimReconciler{
		Client:              c,
		APIReader:           c,
		Scheme:              scheme,
		WarmSandboxQueue:    warmQueue,
		Recorder:            events.NewFakeRecorder(16),
		Tracer:              asmetrics.NewNoOp(),
		AllowedLabelDomains: []string{"sandbox.users.io"},
		PostAdoptionPodSync: sandboxReconciler.SyncAdoptedPodMetadata,
	}

	_, err := claimReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(claim)})
	require.NoError(t, err)
	require.True(t, overlapped.Load(), "PATCH Pod and PATCH SandboxClaim/status must execute concurrently")
	require.Equal(t, int32(1), podPatchCount.Load(), "expected one inline Pod metadata patch during adoption")

	// Backing Pod already carries claim metadata right after adoption pass 1.
	patchedPod := &corev1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), patchedPod))
	require.Equal(t, "env-1", patchedPod.Labels["sandbox.users.io/environment-id"])
	require.Equal(t, string(claim.UID), patchedPod.Labels[extensionsv1beta1.SandboxIDLabel])
	require.Equal(t, string(member.UID), patchedPod.Labels[sandboxv1beta1.SandboxUIDLabel])
	require.NotContains(t, patchedPod.Annotations, "cluster-autoscaler.kubernetes.io/safe-to-evict")

	// Claim status names the adopted Sandbox while preserving the
	// pr/claim-ready-after-pod-metadata gate until SandboxReconciler bumps
	// Sandbox.status.observedGeneration.
	afterPass1 := &extensionsv1beta1.SandboxClaim{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(claim), afterPass1))
	require.Equal(t, member.Name, afterPass1.Status.SandboxStatus.Name)
	cond := meta.FindStatusCondition(afterPass1.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
	require.NotNil(t, cond)
	require.Equal(t, metav1.ConditionFalse, cond.Status)
	require.Equal(t, ClaimReasonSandboxUpdatePending, cond.Reason)

	// A follow-up SandboxReconciler.Reconcile pass advances
	// Sandbox.status.observedGeneration without re-patching the Pod (zero
	// Pod metadata drift), and the next Claim reconcile turns Ready=True.
	_, err = sandboxReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(member)})
	require.NoError(t, err)
	require.Equal(t, int32(1), podPatchCount.Load(), "SandboxReconciler.Reconcile must not duplicate the Pod patch")

	updatedSandbox := &sandboxv1beta1.Sandbox{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(member), updatedSandbox))
	require.Equal(t, int64(2), updatedSandbox.Generation)
	sbReady := meta.FindStatusCondition(updatedSandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
	require.NotNil(t, sbReady)
	require.Equal(t, metav1.ConditionTrue, sbReady.Status)
	require.Equal(t, int64(2), sbReady.ObservedGeneration)

	_, err = claimReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(claim)})
	require.NoError(t, err)
	afterPass2 := &extensionsv1beta1.SandboxClaim{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(claim), afterPass2))
	cond2 := meta.FindStatusCondition(afterPass2.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
	require.NotNil(t, cond2)
	require.Equal(t, metav1.ConditionTrue, cond2.Status)
}

func TestSandboxClaimAdoption_InlinePodPatchErrorIsNonFatal(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme()
	template, pool, claim := adoptionReadyFixtures()
	member := buildReadyWarmMember(t, pool, template, "ready-pool-err")
	pod := buildRunningWarmPod(member)

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(template, pool, member, pod, claim).
		WithStatusSubresource(claim, member, pool).
		WithInterceptorFuncs(bumpGenerationOnSandboxSpecPatch()).
		Build()

	warmQueue := queue.NewSimpleSandboxQueue()
	warmQueue.Add(queue.GetNamespacedWarmPoolName(pool.Namespace, pool.Name), queue.SandboxKey{Namespace: member.Namespace, Name: member.Name})

	var hookCalled atomic.Bool
	claimReconciler := &SandboxClaimReconciler{
		Client:              c,
		APIReader:           c,
		Scheme:              scheme,
		WarmSandboxQueue:    warmQueue,
		Recorder:            events.NewFakeRecorder(16),
		Tracer:              asmetrics.NewNoOp(),
		AllowedLabelDomains: []string{"sandbox.users.io"},
		PostAdoptionPodSync: func(context.Context, *sandboxv1beta1.Sandbox) error {
			hookCalled.Store(true)
			return errors.New("transient apiserver hiccup")
		},
	}

	_, err := claimReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(claim)})
	require.NoError(t, err, "transient inline Pod patch failure must not fail adoption")
	require.True(t, hookCalled.Load())

	updatedClaim := &extensionsv1beta1.SandboxClaim{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(claim), updatedClaim))
	require.Equal(t, member.Name, updatedClaim.Status.SandboxStatus.Name)
}
