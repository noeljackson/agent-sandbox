// Copyright 2025 The Kubernetes Authors.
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
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

const (
	// podMetadataSyncTTL bounds how long a recent-patch dedup record survives
	// in memory if the backing Pod is deleted before the informer delivers the
	// post-patch ResourceVersion.
	podMetadataSyncTTL = 30 * time.Second
	// podMetadataSyncMaxEntries triggers opportunistic pruning of expired
	// dedup entries so map size stays bounded under churn.
	podMetadataSyncMaxEntries = 256
)

type podLockEntry struct {
	mu   sync.Mutex
	refs int
}

type syncedPodPatch struct {
	podUID      types.UID
	prePatchRV  string
	postPatchRV string
	patchData   string
	syncedAt    time.Time
}

// podMetadataSync serializes concurrent metadata-only Pod patches between
// SandboxClaimReconciler.SyncAdoptedPodMetadata and SandboxReconciler.reconcilePod
// on the same Pod, and suppresses a duplicate PATCH when a second pass reads
// the same pre-patch Pod ResourceVersion from the informer cache and computes
// the identical merge patch bytes.
//
// Zero-value safe so unit tests constructing &SandboxReconciler{} directly need
// no extra initialization. Never holds unpersisted mutation state: losing it on
// restart or failover only lets the next reconcile issue the same idempotent
// merge patch.
type podMetadataSync struct {
	mu      sync.Mutex
	locks   map[types.NamespacedName]*podLockEntry
	entries map[types.NamespacedName]syncedPodPatch

	// now is overridable in tests; nil means time.Now.
	now func() time.Time
}

func (s *podMetadataSync) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// lock acquires an exclusive per-Pod mutex for key and returns its release
// function. Unrelated Pods never contend with each other, and lock entries are
// removed as soon as the last holder releases.
func (s *podMetadataSync) lock(key types.NamespacedName) func() {
	s.mu.Lock()
	if s.locks == nil {
		s.locks = make(map[types.NamespacedName]*podLockEntry)
	}
	entry := s.locks[key]
	if entry == nil {
		entry = &podLockEntry{}
		s.locks[key] = entry
	}
	entry.refs++
	s.mu.Unlock()

	entry.mu.Lock()

	return func() {
		entry.mu.Unlock()
		s.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(s.locks, key)
		}
		s.mu.Unlock()
	}
}

// alreadySynced reports whether the exact merge patch (patchData) was already
// committed to the apiserver for this Pod incarnation (podUID) from this exact
// pre-patch ResourceVersion (prePatchRV), and has not expired.
func (s *podMetadataSync) alreadySynced(key types.NamespacedName, podUID types.UID, prePatchRV, patchData string) bool {
	if podUID == "" || prePatchRV == "" || patchData == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[key]
	if !ok {
		return false
	}
	if s.currentTime().Sub(entry.syncedAt) > podMetadataSyncTTL {
		delete(s.entries, key)
		return false
	}
	return entry.podUID == podUID &&
		entry.prePatchRV == prePatchRV &&
		entry.postPatchRV != "" &&
		entry.postPatchRV != prePatchRV &&
		entry.patchData == patchData
}

// record remembers a committed metadata-only Pod PATCH so a racing sibling
// pass reading the stale prePatchRV from cache can skip a duplicate write.
func (s *podMetadataSync) record(key types.NamespacedName, podUID types.UID, prePatchRV, postPatchRV, patchData string) {
	if podUID == "" || prePatchRV == "" || postPatchRV == "" || postPatchRV == prePatchRV || patchData == "" {
		return
	}
	now := s.currentTime()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[types.NamespacedName]syncedPodPatch)
	}
	if len(s.entries) >= podMetadataSyncMaxEntries {
		for k, v := range s.entries {
			if now.Sub(v.syncedAt) > podMetadataSyncTTL {
				delete(s.entries, k)
			}
		}
	}
	s.entries[key] = syncedPodPatch{
		podUID:      podUID,
		prePatchRV:  prePatchRV,
		postPatchRV: postPatchRV,
		patchData:   patchData,
		syncedAt:    now,
	}
}

// clearIfCaughtUp drops the dedup entry once the informer cache has advanced
// past prePatchRV (or switched to a different Pod incarnation).
func (s *podMetadataSync) clearIfCaughtUp(key types.NamespacedName, podUID types.UID, currentRV string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[key]
	if !ok {
		return
	}
	if entry.podUID != podUID || currentRV != entry.prePatchRV {
		delete(s.entries, key)
	}
}

// clear unconditionally removes any dedup entry for key.
func (s *podMetadataSync) clear(key types.NamespacedName) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, key)
}
