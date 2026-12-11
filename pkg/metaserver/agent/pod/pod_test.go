/*
Copyright 2022 The Katalyst Authors.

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

package pod

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	metaserverconf "github.com/kubewharf/katalyst-core/pkg/config/agent/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/cgroup/common"
)

func Test_getCgroupRootPaths(t *testing.T) {
	t.Parallel()

	root := "/sys/fs/cgroup/cpu"
	if common.CheckCgroup2UnifiedMode() {
		root = "/sys/fs/cgroup"
	}
	want := []string{
		filepath.Join(root, "kubepods"),
		filepath.Join(root, "kubepods/besteffort"),
		filepath.Join(root, "kubepods/burstable"),
	}

	if got := common.GetKubernetesCgroupRootPathWithSubSys("cpu"); !reflect.DeepEqual(got, want) {
		t.Errorf("getAbsCgroupRootPaths() \n got = %v, \n want = %v\n", got, want)
	}

	common.InitKubernetesCGroupPath(common.CgroupTypeSystemd, []string{"/kubepods/test.slice"})

	want = []string{
		filepath.Join(root, "kubepods.slice"),
		filepath.Join(root, "kubepods.slice/kubepods-besteffort.slice"),
		filepath.Join(root, "kubepods.slice/kubepods-burstable.slice"),
		filepath.Join(root, "kubepods/test.slice"),
	}

	if got := common.GetKubernetesCgroupRootPathWithSubSys("cpu"); !reflect.DeepEqual(got, want) {
		t.Errorf("getAbsCgroupRootPaths() \n got = %v, \n want = %v\n", got, want)
	}
}

type countingKubeletPodFetcher struct {
	callCount int32
}

type snapshotSource struct {
	pods []*v1.Pod
	err  error
}

func (s *snapshotSource) GetPodList(context.Context, func(*v1.Pod) bool) ([]*v1.Pod, error) {
	return s.pods, s.err
}

// TestPodListSnapshotPublishesSuccessfulGenerations verifies notifications,
// empty-cache startup protection and isolation from consumer mutations.
func TestPodListSnapshotPublishesSuccessfulGenerations(t *testing.T) {
	source := &snapshotSource{}
	w := &podFetcherImpl{kubeletPodFetcher: source, emitter: metrics.DummyMetrics{}, podConf: &metaserverconf.PodConfiguration{KubeletPodCacheSyncEmptyThreshold: 2}}
	_, ready, ch := w.PodListSnapshot()
	require.False(t, ready)
	source.err = errors.New("kubelet not ready")
	w.syncKubeletPod(context.Background())
	select {
	case <-ch:
		t.Fatal("failed refresh must not publish")
	default:
	}
	source.err = nil
	source.pods = []*v1.Pod{{ObjectMeta: metav1.ObjectMeta{UID: "p1", Labels: map[string]string{"key": "original"}}}}
	w.syncKubeletPod(context.Background())
	select {
	case <-ch:
	default:
		t.Fatal("successful refresh did not notify")
	}
	pods, ready, next := w.PodListSnapshot()
	require.True(t, ready)
	require.Len(t, pods, 1)
	pods[0].Labels["key"] = "mutated"
	pods, _, same := w.PodListSnapshot()
	require.True(t, next == same)
	require.Equal(t, "original", pods[0].Labels["key"])
	source.pods = nil
	w.syncKubeletPod(context.Background())
	_, ready, _ = w.PodListSnapshot()
	require.False(t, ready)
	w.syncKubeletPod(context.Background())
	pods, ready, _ = w.PodListSnapshot()
	require.True(t, ready)
	require.Empty(t, pods)
}

// TestGetPodListFreshNeverFallsBackToCache checks that cleanup receives fresh
// data or an error, while ordinary cache readers and notifications are unaffected.
func TestGetPodListFreshNeverFallsBackToCache(t *testing.T) {
	cached := &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "cached"}}
	fresh := &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "fresh"}}
	source := &snapshotSource{}
	w := &podFetcherImpl{
		kubeletPodFetcher: source,
		kubeletPodsCache:  map[string]*v1.Pod{"cached": cached},
	}
	_, _, changed := w.PodListSnapshot()
	for _, tt := range []struct {
		name string
		pods []*v1.Pod
		err  error
	}{
		{name: "fresh", pods: []*v1.Pod{fresh}},
		{name: "failed request", err: errors.New("kubelet unavailable")},
		{name: "partial response with error", pods: []*v1.Pod{fresh}, err: errors.New("incomplete response")},
		{name: "empty response"},
		{name: "nil Pod", pods: []*v1.Pod{nil}},
		{name: "missing UID", pods: []*v1.Pod{{}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			source.pods, source.err = tt.pods, tt.err
			got, err := w.GetPodListFresh(context.Background())
			if tt.name == "fresh" {
				require.NoError(t, err)
				require.Equal(t, []*v1.Pod{fresh}, got)
			} else {
				require.Error(t, err)
				require.Nil(t, got)
				if tt.err != nil {
					require.ErrorIs(t, err, tt.err)
				}
			}
			cachedPods, ready, same := w.PodListSnapshot()
			require.True(t, ready)
			require.Equal(t, []*v1.Pod{cached}, cachedPods)
			require.True(t, changed == same)
			select {
			case <-changed:
				t.Fatal("fresh query must not publish a cache generation")
			default:
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := w.GetPodListFresh(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

func (f *countingKubeletPodFetcher) GetPodList(_ context.Context, _ func(*v1.Pod) bool) ([]*v1.Pod, error) {
	atomic.AddInt32(&f.callCount, 1)
	return []*v1.Pod{{}}, nil
}

func waitForCondition(t *testing.T, condition func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal(msg)
}

func TestStartSyncKubeletPods(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	existingPodDir := filepath.Join(rootDir, "pod-existing")
	if err := os.Mkdir(existingPodDir, 0o755); err != nil {
		t.Fatalf("create existing pod dir failed: %v", err)
	}

	fetcher := &countingKubeletPodFetcher{}
	pf := &podFetcherImpl{
		kubeletPodFetcher: fetcher,
		emitter:           metrics.DummyMetrics{},
		podConf: &metaserverconf.PodConfiguration{
			KubeletPodCacheSyncPeriod:    time.Hour,
			KubeletPodCacheSyncMaxRate:   rate.Limit(100),
			KubeletPodCacheSyncBurstBulk: 100,
		},
		cgroupRootPaths: []string{rootDir},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pf.startSyncKubeletPods(ctx)

	initialCount := atomic.LoadInt32(&fetcher.callCount)

	if err := os.WriteFile(filepath.Join(rootDir, "root-file"), []byte("test"), 0o644); err != nil {
		t.Fatalf("create root file failed: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if got := atomic.LoadInt32(&fetcher.callCount); got != initialCount {
		t.Fatalf("root file creation should not trigger sync, got call count %d want %d", got, initialCount)
	}

	if err := os.Remove(existingPodDir); err != nil {
		t.Fatalf("remove existing pod dir failed: %v", err)
	}
	waitForCondition(t, func() bool {
		return atomic.LoadInt32(&fetcher.callCount) >= initialCount+1
	}, "existing pod dir removal should trigger sync")

	afterRemoveCount := atomic.LoadInt32(&fetcher.callCount)
	newPodDir := filepath.Join(rootDir, "pod-new")
	if err := os.Mkdir(newPodDir, 0o755); err != nil {
		t.Fatalf("create new pod dir failed: %v", err)
	}
	waitForCondition(t, func() bool {
		return atomic.LoadInt32(&fetcher.callCount) >= afterRemoveCount+1
	}, "new pod dir creation should trigger sync")

	afterCreateCount := atomic.LoadInt32(&fetcher.callCount)
	containerDir := filepath.Join(newPodDir, "container-new")
	if err := os.Mkdir(containerDir, 0o755); err != nil {
		t.Fatalf("create container dir failed: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if got := atomic.LoadInt32(&fetcher.callCount); got != afterCreateCount {
		t.Fatalf("container dir creation should not trigger sync, got call count %d want %d", got, afterCreateCount)
	}
}
