// Copyright 2026 The OpenSandbox Authors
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

package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

type issue3309Fixture struct {
	t      *testing.T
	ctx    context.Context
	r      *PoolReconciler
	pool   *sandboxv1alpha1.Pool
	podKey client.ObjectKey
	podUID types.UID
	execs  atomic.Int32
}

func newIssue3309Fixture(t *testing.T, clients ...client.Client) *issue3309Fixture {
	t.Helper()
	pool := recycleGuardTestPool(sandboxv1alpha1.RecycleTypeRestart)
	pool.Annotations = map[string]string{"sandbox.opensandbox.io/restart-config": `{"retryInterval":"1h","maxRetries":3}`}
	pod := recycleGuardTestPod(t, pool, "one-pod")
	pod.UID = "same-pod-uid"
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", ContainerID: "containerd://initial", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	f := &issue3309Fixture{t: t, ctx: context.Background(), pool: pool, podKey: client.ObjectKeyFromObject(pod)}
	if len(clients) > 0 {
		c := clients[0]
		pool.UID = ""
		require.NoError(t, c.Create(f.ctx, pool))
		pod.UID = ""
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(pool, sandboxv1alpha1.GroupVersion.WithKind("Pool"))}
		pod.Spec.Containers = []corev1.Container{{Name: "main", Image: "unused:test"}}
		podStatus := pod.Status.DeepCopy()
		require.NoError(t, c.Create(f.ctx, pod))
		pod.Status = *podStatus
		require.NoError(t, c.Status().Update(f.ctx, pod))
		f.r = &PoolReconciler{Client: c, APIReader: c, Allocator: NewDefaultAllocator(c, c)}
	} else {
		f.r = newRecycleGuardTestReconciler(pool, pod)
	}
	f.podUID = pod.UID
	f.r.Recorder = record.NewFakeRecorder(1000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost {
			f.execs.Add(1)
		}
		http.Error(w, "container not running", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	f.r.RestConfig = &rest.Config{Host: server.URL}
	return f
}

func (f *issue3309Fixture) create(name string) *sandboxv1alpha1.BatchSandbox {
	replicas := int32(1)
	sb := &sandboxv1alpha1.BatchSandbox{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name + "-uid")}, Spec: sandboxv1alpha1.BatchSandboxSpec{PoolRef: f.pool.Name, Replicas: &replicas}}
	require.NoError(f.t, f.r.Create(f.ctx, sb))
	return sb
}

func (f *issue3309Fixture) latest(sb *sandboxv1alpha1.BatchSandbox) *sandboxv1alpha1.BatchSandbox {
	out := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(f.t, f.r.Get(f.ctx, client.ObjectKeyFromObject(sb), out))
	return out
}

func (f *issue3309Fixture) pod() *corev1.Pod {
	pod := &corev1.Pod{}
	require.NoError(f.t, f.r.Get(f.ctx, f.podKey, pod))
	require.Equal(f.t, f.podUID, pod.UID)
	return pod
}

func (f *issue3309Fixture) round(sandboxes ...*sandboxv1alpha1.BatchSandbox) *scheduleResult {
	result, err := f.r.scheduleSandbox(f.ctx, f.pool, sandboxes, []*corev1.Pod{f.pod()})
	require.NoError(f.t, err)
	var rec struct {
		ID         string `json:"id"`
		RetryCount int    `json:"retryCount"`
	}
	if raw := f.pod().Annotations["sandbox.opensandbox.io/restart-record"]; raw != "" {
		require.NoError(f.t, json.Unmarshal([]byte(raw), &rec))
	}
	f.t.Logf("allocation=%v record=%s retry=%d execs=%d pending=%v", result.LatestAllocation, rec.ID, rec.RetryCount, f.execs.Load(), result.RecyclePending)
	return result
}

func (f *issue3309Fixture) release(sb *sandboxv1alpha1.BatchSandbox, deleting bool) *sandboxv1alpha1.BatchSandbox {
	sb = f.latest(sb)
	if deleting {
		require.NoError(f.t, f.r.Delete(f.ctx, sb))
	} else {
		sb.Annotations[annoAllocReleaseKey] = `{"pods":["one-pod"]}`
		require.NoError(f.t, f.r.Update(f.ctx, sb))
	}
	return f.latest(sb)
}

func (f *issue3309Fixture) restarted(id string) {
	pod := f.pod()
	pod.Status.ContainerStatuses[0].ContainerID = "containerd://" + id
	require.NoError(f.t, f.r.Status().Update(f.ctx, pod))
}

// Both paths use production Schedule/doAllocate/doRelease, not alternating
// IDs on TryRestart. Only the API storage and container exec are substituted.
func TestIssue3309FreshHandoff(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		for _, recover := range []bool{false, true} {
			name := "explicit"
			if deleting {
				name = "deletion"
			}
			if recover {
				name += "-allocator-recovery"
			}
			t.Run(name, func(t *testing.T) {
				f := newIssue3309Fixture(t)
				a := f.create("a")
				require.Equal(t, "a", f.round(a).LatestAllocation[f.podKey.Name])
				a = f.release(a, deleting)
				b := f.create("b")
				for i := 0; i < 5; i++ {
					if recover && i == 1 {
						f.r.Allocator = NewDefaultAllocator(f.r.Client, f.r.APIReader)
					}
					result := f.round(f.latest(a), f.latest(b))
					require.Equal(t, "a", result.LatestAllocation[f.podKey.Name])
					require.True(t, result.RecyclePending)
					allocated, err := f.r.Allocator.GetSandboxAllocation(f.ctx, f.latest(b))
					require.NoError(t, err)
					require.Empty(t, allocated, "B must wait while A is still restarting")
				}
				require.EqualValues(t, 1, f.execs.Load())
				f.restarted("after-a")
				result := f.round(f.latest(a), f.latest(b))
				require.Empty(t, result.LatestAllocation)
				if deleting {
					result = f.round(f.latest(b))
				} else {
					result = f.round(f.latest(a), f.latest(b))
				}
				require.Equal(t, "b", result.LatestAllocation[f.podKey.Name])
				b = f.release(b, false)
				if deleting {
					result = f.round(b)
				} else {
					result = f.round(f.latest(a), b)
				}
				require.Equal(t, "b", result.LatestAllocation[f.podKey.Name])
				require.True(t, result.RecyclePending)
				require.EqualValues(t, 2, f.execs.Load())
			})
		}
	}
}

// Hold one pre-release informer snapshot across the next round. APIReader still
// reads current objects, as it does in production. No allocation/record is forged.
func TestIssue3309StaleCompletedRelease(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		name := "explicit"
		if deleting {
			name = "deletion"
		}
		t.Run(name, func(t *testing.T) { runIssue3309StaleCompletedRelease(t, newIssue3309Fixture(t), deleting) })
	}
}

func runIssue3309StaleCompletedRelease(t *testing.T, f *issue3309Fixture, deleting bool) {
	previous := f.create("previous")
	f.round(previous)
	previous = f.release(previous, deleting)
	stalePrevious := previous.DeepCopy()
	a := f.create("a")
	f.round(f.latest(previous), f.latest(a))
	f.restarted("previous-complete")
	require.Empty(t, f.round(f.latest(previous), f.latest(a)).LatestAllocation)

	result := f.round(stalePrevious.DeepCopy(), f.latest(a))
	allocated, err := f.r.Allocator.GetSandboxAllocation(f.ctx, f.latest(a))
	require.NoError(t, err)
	require.Equal(t, []string{f.podKey.Name}, allocated)
	require.Equal(t, "a", result.LatestAllocation[f.podKey.Name], "replaying an already-completed release must not drop A's newly persisted reservation")
	round := func(sandboxes ...*sandboxv1alpha1.BatchSandbox) *scheduleResult {
		current := &sandboxv1alpha1.BatchSandbox{}
		err := f.r.Get(f.ctx, client.ObjectKeyFromObject(previous), current)
		if !apierrors.IsNotFound(err) {
			require.NoError(t, err)
			sandboxes = append([]*sandboxv1alpha1.BatchSandbox{current}, sandboxes...)
		}
		return f.round(sandboxes...)
	}

	// The old snapshot now converges. Start A's recycle, then ask for B while
	// A's container ID remains unchanged: B must not acquire that same Pod UID.
	a = f.release(a, true)
	require.True(t, round(a).RecyclePending)
	b := f.create("b")
	result = round(f.latest(a), f.latest(b))
	bAllocated, err := f.r.Allocator.GetSandboxAllocation(f.ctx, f.latest(b))
	require.NoError(t, err)
	t.Logf("A still restarting; B persisted allocation=%v; pool allocation=%v", bAllocated, result.LatestAllocation)
	require.Empty(t, bAllocated, "same Pod must not be assigned to B before A's restart completes")

	// Replay again after A has its own restart record. The old release must
	// neither restart A's container nor reset its retry budget.
	record := f.pod().Annotations["sandbox.opensandbox.io/restart-record"]
	for i := 0; i < 3; i++ {
		result = f.round(stalePrevious.DeepCopy(), f.latest(a), f.latest(b))
		require.Equal(t, "a", result.LatestAllocation[f.podKey.Name])
		require.True(t, result.RecyclePending)
		require.Equal(t, record, f.pod().Annotations["sandbox.opensandbox.io/restart-record"])
		require.EqualValues(t, 2, f.execs.Load())
	}

	f.restarted("a-complete")
	require.Empty(t, round(f.latest(a), f.latest(b)).LatestAllocation)
	require.True(t, apierrors.IsNotFound(f.r.Get(f.ctx, client.ObjectKeyFromObject(a), &sandboxv1alpha1.BatchSandbox{})), "A's pool finalizer must clear")
	require.Equal(t, "b", round(f.latest(b)).LatestAllocation[f.podKey.Name])
	b = f.release(b, true)
	require.True(t, round(b).RecyclePending)
	require.EqualValues(t, 3, f.execs.Load(), "a new owner starts a new recycle normally")
	f.restarted("b-complete")
	require.Empty(t, round(f.latest(b)).LatestAllocation)
	require.True(t, apierrors.IsNotFound(f.r.Get(f.ctx, client.ObjectKeyFromObject(b), &sandboxv1alpha1.BatchSandbox{})), "B's pool finalizer must clear")

}

func TestIssue3309EnvtestStaleCompletedRelease(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		name := "explicit"
		if deleting {
			name = "deletion"
		}
		t.Run(name, func(t *testing.T) { runIssue3309Envtest(t, deleting) })
	}
}

func runIssue3309Envtest(t *testing.T, deleting bool) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	require.NotEmpty(t, assets, "set KUBEBUILDER_ASSETS to run the real API-server reproduction")
	environment := &envtest.Environment{
		BinaryAssetsDirectory: assets,
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	config, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	c, err := client.New(config, client.Options{Scheme: testscheme})
	require.NoError(t, err)
	runIssue3309StaleCompletedRelease(t, newIssue3309Fixture(t, c), deleting)
}

// Completed-release lists include historical Pods as well as the latest success.
// Both release entry points must compare owners for every Pod under the store lock.
func TestIssue3309ReleaseChecksOwner(t *testing.T) {
	for _, orphan := range []bool{false, true} {
		name := "sandbox"
		if orphan {
			name = "orphan"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			pool := recycleGuardTestPool(sandboxv1alpha1.RecycleTypeNoop)
			previous := terminatingPoolSandbox("previous", pool.Name, nil)
			setSandboxAllocation(previous, sandboxAllocation{Pods: []string{"historical", "current"}})
			r := newRecycleGuardTestReconciler(pool, previous)
			_, err := r.Allocator.GetPoolAllocation(ctx, pool)
			require.NoError(t, err)
			allocator := r.Allocator.(*defaultAllocator)
			allocator.store.UpdateAllocation(ctx, pool.Namespace, pool.Name, "new-owner", []string{"historical"})
			for i := 0; i < 2; i++ {
				if orphan {
					allocator.ReleasePodsAllocation(ctx, pool.Namespace, pool.Name, previous.Name, []string{"historical", "current", "missing"})
				} else {
					require.NoError(t, allocator.SyncSandboxReleased(ctx, previous, []string{"historical", "current", "missing"}))
				}
				allocation, err := allocator.GetPoolAllocation(ctx, pool)
				require.NoError(t, err)
				require.Equal(t, map[string]string{"historical": "new-owner"}, allocation)
			}
		})
	}
}

func TestIssue3309CompletedReleaseSkipsRecycle(t *testing.T) {
	f := newIssue3309Fixture(t)
	previous := f.create("previous")
	f.round(previous)
	previous = f.release(previous, false)

	// Observe the durable completion before its in-memory reservation is cleared.
	// Even with an old reservation, alloc-released makes this request a no-op.
	previous.Annotations[annoAllocReleasedKey] = `{"pods":["one-pod"]}`
	require.NoError(t, f.r.Update(f.ctx, previous))
	outcome, err := f.r.doRecycle(f.ctx, f.pool, []*corev1.Pod{f.pod()}, map[string][]string{previous.Name: {f.podKey.Name}})
	require.NoError(t, err)
	require.Empty(t, outcome.succeeded)
	require.Empty(t, outcome.toDelete)
	require.False(t, outcome.inProgress)
	require.Zero(t, f.execs.Load())
	require.Empty(t, f.pod().Annotations["sandbox.opensandbox.io/restart-record"])
}
