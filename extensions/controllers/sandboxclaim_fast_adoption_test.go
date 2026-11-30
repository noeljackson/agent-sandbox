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
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8errors "k8s.io/apimachinery/pkg/api/errors"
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

func buildWarmPodAndService(member *sandboxv1beta1.Sandbox) (*corev1.Pod, *corev1.Service) {
	nameHash := sandboxcontrollers.NameHash(member.Name)
	ownerRef := metav1.OwnerReference{
		APIVersion: sandboxv1beta1.GroupVersion.String(),
		Kind:       "Sandbox",
		Name:       member.Name,
		UID:        member.UID,
		Controller: new(true),
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      member.Name,
			Namespace: member.Namespace,
			UID:       types.UID(member.Name + "-pod-uid"),
			Labels: map[string]string{
				sandboxcontrollers.SandboxNameHashLabel: nameHash,
				sandboxv1beta1.SandboxUIDLabel:          string(member.UID),
				"app":                                   "ready",
			},
			Annotations: map[string]string{
				autoscalerSafeToEvictAnnotation:                       "true",
				sandboxv1beta1.SandboxPropagatedAnnotationsAnnotation: autoscalerSafeToEvictAnnotation,
			},
			OwnerReferences: []metav1.OwnerReference{ownerRef},
		},
		Spec: corev1.PodSpec{
			NodeName:   "node-1",
			Containers: []corev1.Container{{Name: "workspace", Image: "image-v1"}},
		},
		Status: corev1.PodStatus{
			Phase:  corev1.PodRunning,
			PodIP:  testNetworkedPodIP,
			PodIPs: []corev1.PodIP{{IP: testNetworkedPodIP}},
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			}},
		},
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:            member.Name,
			Namespace:       member.Namespace,
			UID:             types.UID(member.Name + "-svc-uid"),
			Labels:          map[string]string{sandboxcontrollers.SandboxNameHashLabel: nameHash},
			OwnerReferences: []metav1.OwnerReference{ownerRef},
		},
		Spec: corev1.ServiceSpec{
			ClusterIP: corev1.ClusterIPNone,
			Selector:  map[string]string{sandboxcontrollers.SandboxNameHashLabel: nameHash},
		},
	}
	return pod, svc
}

// TestSandboxClaimFastAdoptionConvergesInSinglePass verifies that with
// PostAdoptionSync wired to SandboxReconciler.SyncAdoptedSandbox, warm-pool
// adoption patches the backing Pod's labels, strips safe-to-evict, advances
// Sandbox Ready ObservedGeneration, and reports SandboxClaim Ready=True in a
// single Reconcile pass without waiting for an informer watch hop.
func TestSandboxClaimFastAdoptionConvergesInSinglePass(t *testing.T) {
	scheme := newScheme(t)
	template, pool, claim := adoptionReadyFixtures()
	member := buildReadyWarmMember(t, pool, template, "member")
	pod, svc := buildWarmPodAndService(member)

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(template, pool, member, pod, svc, claim).
		WithStatusSubresource(claim, member).
		WithIndex(&corev1.Pod{}, ".metadata.labels["+sandboxcontrollers.SandboxNameHashLabel+"]", func(obj client.Object) []string {
			if v, ok := obj.GetLabels()[sandboxcontrollers.SandboxNameHashLabel]; ok {
				return []string{v}
			}
			return nil
		}).
		WithIndex(&sandboxv1beta1.Sandbox{}, sandboxClaimOwnerUIDIndex, sandboxClaimOwnerUIDIndexer).
		WithInterceptorFuncs(bumpGenerationOnSandboxSpecPatch()).
		Build()

	sbReconciler := &sandboxcontrollers.SandboxReconciler{
		Client:        c,
		Scheme:        scheme,
		Tracer:        asmetrics.NewNoOp(),
		ClusterDomain: "cluster.local",
	}

	q := queue.NewSimpleSandboxQueue()
	q.Add(queue.GetNamespacedWarmPoolName(adoptionReadyNamespace, pool.Name), queue.SandboxKey{Namespace: adoptionReadyNamespace, Name: member.Name})

	r := &SandboxClaimReconciler{
		Client:                          c,
		APIReader:                       c,
		Scheme:                          scheme,
		Recorder:                        events.NewFakeRecorder(10),
		WarmSandboxQueue:                q,
		Tracer:                          asmetrics.NewNoOp(),
		DisableObservabilityAnnotations: true,
		PostAdoptionSync:                sbReconciler.SyncAdoptedSandbox,
		sandboxOwnerIndexed:             true,
	}

	req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: claim.Namespace, Name: claim.Name}}
	res, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.True(t, res.IsZero())

	gotPod := &corev1.Pod{}
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: adoptionReadyNamespace, Name: member.Name}, gotPod))
	require.Equal(t, "env-1", gotPod.Labels["sandbox.users.io/environment-id"], "Pod must carry claim additionalPodMetadata labels after pass 1")
	require.Equal(t, string(claim.UID), gotPod.Labels[extensionsv1beta1.SandboxIDLabel], "Pod must carry sandbox-id label after pass 1")
	require.NotContains(t, gotPod.Annotations, autoscalerSafeToEvictAnnotation, "safe-to-evict must be stripped after pass 1")

	gotSb := &sandboxv1beta1.Sandbox{}
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: adoptionReadyNamespace, Name: member.Name}, gotSb))
	require.Equal(t, int64(2), gotSb.Generation)
	sbReady := meta.FindStatusCondition(gotSb.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
	require.NotNil(t, sbReady)
	require.Equal(t, metav1.ConditionTrue, sbReady.Status)
	require.Equal(t, gotSb.Generation, sbReady.ObservedGeneration, "Sandbox Ready ObservedGeneration must match new generation after pass 1")

	gotClaim := &extensionsv1beta1.SandboxClaim{}
	require.NoError(t, c.Get(t.Context(), req.NamespacedName, gotClaim))
	require.Equal(t, member.Name, gotClaim.Annotations[extensionsv1beta1.AssignedSandboxNameAnnotation])
	require.Equal(t, member.Name, gotClaim.Status.SandboxStatus.Name)
	ready := claimReadyCondition(t, gotClaim)
	require.Equal(t, metav1.ConditionTrue, ready.Status, "Claim must already be Ready=True after pass 1 when Pod was synced in-process")
}

// TestSandboxClaimFastAdoptionRecoversWhenClaimUpdateFailsAfterSandboxPatch
// verifies that if the parallel claim annotation Update fails while the
// Sandbox ownership patch succeeds, the next reconcile recovers the already-
// owned Sandbox via sandboxClaimOwnerUIDIndex without adopting a second member.
func TestSandboxClaimFastAdoptionRecoversWhenClaimUpdateFailsAfterSandboxPatch(t *testing.T) {
	scheme := newScheme(t)
	template, pool, claim := adoptionReadyFixtures()
	member1 := buildReadyWarmMember(t, pool, template, "member-1")
	member2 := buildReadyWarmMember(t, pool, template, "member-2")

	failFirstClaimUpdate := true
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(template, pool, member1, member2, claim).
		WithStatusSubresource(claim, member1, member2).
		WithIndex(&sandboxv1beta1.Sandbox{}, sandboxClaimOwnerUIDIndex, sandboxClaimOwnerUIDIndexer).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*extensionsv1beta1.SandboxClaim); ok && failFirstClaimUpdate {
					failFirstClaimUpdate = false
					return k8errors.NewInternalError(errors.New("transient claim update failure"))
				}
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()

	q := queue.NewSimpleSandboxQueue()
	poolKey := queue.GetNamespacedWarmPoolName(adoptionReadyNamespace, pool.Name)
	q.Add(poolKey, queue.SandboxKey{Namespace: adoptionReadyNamespace, Name: member1.Name})
	q.Add(poolKey, queue.SandboxKey{Namespace: adoptionReadyNamespace, Name: member2.Name})

	r := &SandboxClaimReconciler{
		Client:                          c,
		APIReader:                       c,
		Scheme:                          scheme,
		Recorder:                        events.NewFakeRecorder(10),
		WarmSandboxQueue:                q,
		Tracer:                          asmetrics.NewNoOp(),
		DisableObservabilityAnnotations: true,
		sandboxOwnerIndexed:             true,
	}

	req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: claim.Namespace, Name: claim.Name}}
	_, err := r.Reconcile(t.Context(), req)
	require.Error(t, err, "first pass must surface transient claim update error")

	// Second pass must recover member-1 via owner index and leave member-2 in pool.
	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)

	gotClaim := &extensionsv1beta1.SandboxClaim{}
	require.NoError(t, c.Get(t.Context(), req.NamespacedName, gotClaim))
	require.Equal(t, member1.Name, gotClaim.Annotations[extensionsv1beta1.AssignedSandboxNameAnnotation])
	require.Equal(t, member1.Name, gotClaim.Status.SandboxStatus.Name)

	gotMember2 := &sandboxv1beta1.Sandbox{}
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: adoptionReadyNamespace, Name: member2.Name}, gotMember2))
	require.False(t, metav1.IsControlledBy(gotMember2, gotClaim), "second pool member must not be adopted during recovery")
}
