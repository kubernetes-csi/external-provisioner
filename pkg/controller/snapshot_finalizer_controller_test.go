package controller

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-csi/csi-lib-utils/rpc"
	authorizationv1 "k8s.io/api/authorization/v1"
	v1 "k8s.io/api/core/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	crdv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	snapshotfake "github.com/kubernetes-csi/external-snapshotter/client/v8/clientset/versioned/fake"
)

func newFakeClaimLister(pvcs ...*v1.PersistentVolumeClaim) corelisters.PersistentVolumeClaimLister {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, pvc := range pvcs {
		indexer.Add(pvc)
	}
	return corelisters.NewPersistentVolumeClaimLister(indexer)
}

func fakeSnapshotFinalizerController(snapClient *snapshotfake.Clientset, claimLister corelisters.PersistentVolumeClaimLister, snapshots ...*crdv1.VolumeSnapshot) *SnapshotFinalizerController {
	controllerCapabilities := rpc.ControllerCapabilitySet{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT: true,
	}

	ctrl := NewSnapshotFinalizerController(
		snapClient,
		claimLister,
		controllerCapabilities,
		5*time.Minute,
	)

	// Replace the informer with one pre-populated with test data.
	snapshotInformer := cache.NewSharedInformer(
		&cache.ListWatch{
			ListFunc: func(options metav1.ListOptions) (runtime.Object, error) {
				return &crdv1.VolumeSnapshotList{}, nil
			},
			WatchFunc: func(options metav1.ListOptions) (watch.Interface, error) {
				return watch.NewFake(), nil
			},
		},
		&crdv1.VolumeSnapshot{},
		0,
	)
	for _, s := range snapshots {
		snapshotInformer.GetStore().Add(s)
	}
	ctrl.snapshotInformer = snapshotInformer
	return ctrl
}

func TestSyncSnapshot_RemoveFinalizerWhenNoPendingPVC(t *testing.T) {
	snapshotName := "test-snapshot"
	namespace := "default"

	snapshot := &crdv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      snapshotName,
			Namespace: namespace,
			Finalizers: []string{
				"snapshot.storage.kubernetes.io/volumesnapshot-bound-protection",
				snapshotSourceProtectionFinalizer,
			},
		},
	}

	boundPVC := &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "restored-pvc",
			Namespace: namespace,
			UID:       types.UID("pvc-uid-1"),
		},
		Spec: v1.PersistentVolumeClaimSpec{
			DataSource: &v1.TypedLocalObjectReference{
				Kind: snapshotKind,
				Name: snapshotName,
			},
		},
		Status: v1.PersistentVolumeClaimStatus{
			Phase: v1.ClaimBound,
		},
	}

	snapClient := snapshotfake.NewSimpleClientset(snapshot)
	claimLister := newFakeClaimLister(boundPVC)
	ctrl := fakeSnapshotFinalizerController(snapClient, claimLister, snapshot)

	ctrl.sweepOrphanedFinalizers(context.Background())

	updated, err := snapClient.SnapshotV1().VolumeSnapshots(namespace).Get(context.Background(), snapshotName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get snapshot: %v", err)
	}
	if checkFinalizer(updated, snapshotSourceProtectionFinalizer) {
		t.Error("expected snapshot source-protection finalizer to be removed")
	}
	if !checkFinalizer(updated, "snapshot.storage.kubernetes.io/volumesnapshot-bound-protection") {
		t.Error("expected other finalizers to be preserved")
	}
}

func TestSyncSnapshot_KeepFinalizerWhenPVCPending(t *testing.T) {
	snapshotName := "test-snapshot"
	namespace := "default"

	snapshot := &crdv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      snapshotName,
			Namespace: namespace,
			Finalizers: []string{
				snapshotSourceProtectionFinalizer,
			},
		},
	}

	pendingPVC := &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pending-pvc",
			Namespace: namespace,
			UID:       types.UID("pvc-uid-2"),
		},
		Spec: v1.PersistentVolumeClaimSpec{
			DataSource: &v1.TypedLocalObjectReference{
				Kind: snapshotKind,
				Name: snapshotName,
			},
		},
		Status: v1.PersistentVolumeClaimStatus{
			Phase: v1.ClaimPending,
		},
	}

	snapClient := snapshotfake.NewSimpleClientset(snapshot)
	claimLister := newFakeClaimLister(pendingPVC)
	ctrl := fakeSnapshotFinalizerController(snapClient, claimLister, snapshot)

	ctrl.sweepOrphanedFinalizers(context.Background())

	updated, err := snapClient.SnapshotV1().VolumeSnapshots(namespace).Get(context.Background(), snapshotName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get snapshot: %v", err)
	}
	if !checkFinalizer(updated, snapshotSourceProtectionFinalizer) {
		t.Error("expected finalizer to still be present")
	}
}

func TestSyncSnapshot_RemoveFinalizerWhenNoPVCExists(t *testing.T) {
	snapshotName := "test-snapshot"
	namespace := "default"

	snapshot := &crdv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      snapshotName,
			Namespace: namespace,
			Finalizers: []string{
				snapshotSourceProtectionFinalizer,
			},
		},
	}

	snapClient := snapshotfake.NewSimpleClientset(snapshot)
	claimLister := newFakeClaimLister()
	ctrl := fakeSnapshotFinalizerController(snapClient, claimLister, snapshot)

	ctrl.sweepOrphanedFinalizers(context.Background())

	updated, err := snapClient.SnapshotV1().VolumeSnapshots(namespace).Get(context.Background(), snapshotName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get snapshot: %v", err)
	}
	if checkFinalizer(updated, snapshotSourceProtectionFinalizer) {
		t.Error("expected finalizer to be removed when no PVCs reference the snapshot")
	}
}

func TestSyncSnapshot_MultiplePVCs(t *testing.T) {
	snapshotName := "test-snapshot"
	namespace := "default"

	snapshot := &crdv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      snapshotName,
			Namespace: namespace,
			Finalizers: []string{
				snapshotSourceProtectionFinalizer,
			},
		},
	}

	boundPVC := &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "bound-pvc", Namespace: namespace},
		Spec: v1.PersistentVolumeClaimSpec{
			DataSource: &v1.TypedLocalObjectReference{Kind: snapshotKind, Name: snapshotName},
		},
		Status: v1.PersistentVolumeClaimStatus{Phase: v1.ClaimBound},
	}
	pendingPVC := &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pending-pvc", Namespace: namespace},
		Spec: v1.PersistentVolumeClaimSpec{
			DataSource: &v1.TypedLocalObjectReference{Kind: snapshotKind, Name: snapshotName},
		},
		Status: v1.PersistentVolumeClaimStatus{Phase: v1.ClaimPending},
	}

	snapClient := snapshotfake.NewSimpleClientset(snapshot)
	claimLister := newFakeClaimLister(boundPVC, pendingPVC)
	ctrl := fakeSnapshotFinalizerController(snapClient, claimLister, snapshot)

	ctrl.sweepOrphanedFinalizers(context.Background())

	updated, err := snapClient.SnapshotV1().VolumeSnapshots(namespace).Get(context.Background(), snapshotName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get snapshot: %v", err)
	}
	if !checkFinalizer(updated, snapshotSourceProtectionFinalizer) {
		t.Error("expected finalizer to still be present while provisioning is active")
	}
}

func TestNewSnapshotFinalizerController_NilSnapshotClient(t *testing.T) {
	ctrl := NewSnapshotFinalizerController(nil, newFakeClaimLister(), nil, 5*time.Minute)
	if ctrl != nil {
		t.Error("expected nil controller when snapshotClient is nil")
	}
}

func TestNewSnapshotFinalizerController_NoSnapshotCapability(t *testing.T) {
	capabilities := rpc.ControllerCapabilitySet{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME: true,
	}
	ctrl := NewSnapshotFinalizerController(
		snapshotfake.NewSimpleClientset(),
		newFakeClaimLister(),
		capabilities,
		5*time.Minute,
	)
	if ctrl != nil {
		t.Error("expected nil controller when driver lacks snapshot capability")
	}
}

func TestSweepOrphanedFinalizers(t *testing.T) {
	namespace := "default"

	orphanSnapshot := &crdv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "orphan-snap",
			Namespace:  namespace,
			Finalizers: []string{snapshotSourceProtectionFinalizer},
		},
	}
	cleanSnapshot := &crdv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "clean-snap",
			Namespace:  namespace,
			Finalizers: []string{"other-finalizer"},
		},
	}

	snapClient := snapshotfake.NewSimpleClientset(orphanSnapshot, cleanSnapshot)
	claimLister := newFakeClaimLister()
	ctrl := fakeSnapshotFinalizerController(snapClient, claimLister, orphanSnapshot, cleanSnapshot)

	ctrl.sweepOrphanedFinalizers(context.Background())

	updated, err := snapClient.SnapshotV1().VolumeSnapshots(namespace).Get(context.Background(), "orphan-snap", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get snapshot: %v", err)
	}
	if checkFinalizer(updated, snapshotSourceProtectionFinalizer) {
		t.Error("expected sweep to remove orphaned finalizer")
	}

	clean, err := snapClient.SnapshotV1().VolumeSnapshots(namespace).Get(context.Background(), "clean-snap", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get snapshot: %v", err)
	}
	if !checkFinalizer(clean, "other-finalizer") {
		t.Error("expected clean snapshot's finalizer to be untouched")
	}
}

func TestSweepOrphanedFinalizers_RetainsPendingPVC(t *testing.T) {
	namespace := "default"
	snapshotName := "active-snap"

	snapshot := &crdv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:       snapshotName,
			Namespace:  namespace,
			Finalizers: []string{snapshotSourceProtectionFinalizer},
		},
	}

	pendingPVC := &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "still-provisioning", Namespace: namespace},
		Spec: v1.PersistentVolumeClaimSpec{
			DataSource: &v1.TypedLocalObjectReference{Kind: snapshotKind, Name: snapshotName},
		},
		Status: v1.PersistentVolumeClaimStatus{Phase: v1.ClaimPending},
	}

	snapClient := snapshotfake.NewSimpleClientset(snapshot)
	claimLister := newFakeClaimLister(pendingPVC)
	ctrl := fakeSnapshotFinalizerController(snapClient, claimLister, snapshot)

	ctrl.sweepOrphanedFinalizers(context.Background())

	updated, err := snapClient.SnapshotV1().VolumeSnapshots(namespace).Get(context.Background(), snapshotName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get snapshot: %v", err)
	}
	if !checkFinalizer(updated, snapshotSourceProtectionFinalizer) {
		t.Error("expected sweep to retain finalizer while PVC is still Pending")
	}
}

func TestIsSnapshotSourcePVC(t *testing.T) {
	snapshotAPIGroup := "snapshot.storage.k8s.io"
	tests := []struct {
		name   string
		pvc    *v1.PersistentVolumeClaim
		expect bool
	}{
		{
			name: "DataSource with snapshot kind",
			pvc: &v1.PersistentVolumeClaim{
				Spec: v1.PersistentVolumeClaimSpec{
					DataSource: &v1.TypedLocalObjectReference{Kind: snapshotKind, Name: "snap"},
				},
			},
			expect: true,
		},
		{
			name: "DataSourceRef with snapshot kind",
			pvc: &v1.PersistentVolumeClaim{
				Spec: v1.PersistentVolumeClaimSpec{
					DataSourceRef: &v1.TypedObjectReference{APIGroup: &snapshotAPIGroup, Kind: snapshotKind, Name: "snap"},
				},
			},
			expect: true,
		},
		{
			name: "DataSource with PVC kind",
			pvc: &v1.PersistentVolumeClaim{
				Spec: v1.PersistentVolumeClaimSpec{
					DataSource: &v1.TypedLocalObjectReference{Kind: pvcKind, Name: "pvc"},
				},
			},
			expect: false,
		},
		{
			name: "No data source",
			pvc: &v1.PersistentVolumeClaim{
				Spec: v1.PersistentVolumeClaimSpec{},
			},
			expect: false,
		},
		{
			name: "DataSource with wrong APIGroup is not a snapshot",
			pvc: &v1.PersistentVolumeClaim{
				Spec: v1.PersistentVolumeClaimSpec{
					DataSource: &v1.TypedLocalObjectReference{
						APIGroup: func() *string { s := "example.com"; return &s }(),
						Kind:     snapshotKind,
						Name:     "snap",
					},
				},
			},
			expect: false,
		},
		{
			name: "DataSourceRef with wrong APIGroup is not a snapshot",
			pvc: &v1.PersistentVolumeClaim{
				Spec: v1.PersistentVolumeClaimSpec{
					DataSourceRef: &v1.TypedObjectReference{
						APIGroup: func() *string { s := "example.com"; return &s }(),
						Kind:     snapshotKind,
						Name:     "snap",
					},
				},
			},
			expect: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isSnapshotSourcePVC(tt.pvc); got != tt.expect {
				t.Errorf("isSnapshotSourcePVC() = %v, want %v", got, tt.expect)
			}
		})
	}
}

func TestSnapshotNameFromPVC_CrossNamespace(t *testing.T) {
	snapshotAPIGroup := "snapshot.storage.k8s.io"
	otherNs := "other-namespace"

	pvc := &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc1", Namespace: "local-ns"},
		Spec: v1.PersistentVolumeClaimSpec{
			DataSourceRef: &v1.TypedObjectReference{
				APIGroup:  &snapshotAPIGroup,
				Kind:      snapshotKind,
				Name:      "remote-snapshot",
				Namespace: &otherNs,
			},
		},
	}

	ns, name := snapshotNameFromPVC(pvc)
	if ns != "other-namespace" {
		t.Errorf("expected namespace %q, got %q", "other-namespace", ns)
	}
	if name != "remote-snapshot" {
		t.Errorf("expected name %q, got %q", "remote-snapshot", name)
	}
}

func TestSyncSnapshot_DataSourceRefPending(t *testing.T) {
	snapshotName := "test-snapshot"
	namespace := "default"
	snapshotAPIGroup := "snapshot.storage.k8s.io"

	snapshot := &crdv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:       snapshotName,
			Namespace:  namespace,
			Finalizers: []string{snapshotSourceProtectionFinalizer},
		},
	}

	pendingPVC := &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pending-pvc", Namespace: namespace},
		Spec: v1.PersistentVolumeClaimSpec{
			DataSourceRef: &v1.TypedObjectReference{APIGroup: &snapshotAPIGroup, Kind: snapshotKind, Name: snapshotName},
		},
		Status: v1.PersistentVolumeClaimStatus{Phase: v1.ClaimPending},
	}

	snapClient := snapshotfake.NewSimpleClientset(snapshot)
	claimLister := newFakeClaimLister(pendingPVC)
	ctrl := fakeSnapshotFinalizerController(snapClient, claimLister, snapshot)

	ctrl.sweepOrphanedFinalizers(context.Background())

	updated, err := snapClient.SnapshotV1().VolumeSnapshots(namespace).Get(context.Background(), snapshotName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get snapshot: %v", err)
	}
	if !checkFinalizer(updated, snapshotSourceProtectionFinalizer) {
		t.Error("expected finalizer to still be present when DataSourceRef PVC is Pending")
	}
}

func newSnapshotCapabilities() rpc.ControllerCapabilitySet {
	return rpc.ControllerCapabilitySet{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT: true,
	}
}

func newFakeKubeClientForSSAR(allowed bool, createErr error, inspect func(*authorizationv1.SelfSubjectAccessReview)) *k8sfake.Clientset {
	kubeClient := k8sfake.NewSimpleClientset()
	kubeClient.PrependReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction, ok := action.(k8stesting.CreateAction)
		if !ok {
			return false, nil, nil
		}
		sar, ok := createAction.GetObject().(*authorizationv1.SelfSubjectAccessReview)
		if !ok {
			return false, nil, nil
		}
		if inspect != nil {
			inspect(sar)
		}
		if createErr != nil {
			return true, nil, createErr
		}
		resp := sar.DeepCopy()
		resp.Status.Allowed = allowed
		if !allowed {
			resp.Status.Reason = "missing update verb on volumesnapshots"
		}
		return true, resp, nil
	})
	return kubeClient
}

func runWithTimeout(t *testing.T, ctrl *SnapshotFinalizerController, ctx context.Context, wg *sync.WaitGroup, timeout time.Duration) bool {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctrl.Run(ctx, wg)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

func TestSnapshotFinalizerController_Run_WatchForbiddenDisablesController(t *testing.T) {
	snapClient := snapshotfake.NewSimpleClientset()
	var listCalls atomic.Int32
	var watchCalls atomic.Int32

	snapClient.PrependReactor("list", "volumesnapshots", func(action k8stesting.Action) (bool, runtime.Object, error) {
		listCalls.Add(1)
		return true, &crdv1.VolumeSnapshotList{
			ListMeta: metav1.ListMeta{ResourceVersion: "42"},
		}, nil
	})
	snapClient.PrependWatchReactor("volumesnapshots", func(action k8stesting.Action) (bool, watch.Interface, error) {
		watchCalls.Add(1)
		return true, nil, apierrs.NewForbidden(
			schema.GroupResource{Group: snapshotAPIGroup, Resource: "volumesnapshots"},
			"",
			errors.New("cannot watch volumesnapshots"),
		)
	})

	ctrl := NewSnapshotFinalizerController(
		snapClient,
		newFakeClaimLister(),
		newSnapshotCapabilities(),
		10*time.Millisecond,
		WithKubeClient(newFakeKubeClientForSSAR(true, nil, nil)),
	)
	ctrl.preflightBackoff = wait.Backoff{Duration: time.Millisecond, Factor: 1.0, Steps: 5}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	exited := runWithTimeout(t, ctrl, ctx, &sync.WaitGroup{}, 2*time.Second)
	if !exited {
		cancel()
		t.Fatal("expected Run to exit cleanly when watch on volumesnapshots is forbidden")
	}
	if listCalls.Load() != 1 {
		t.Errorf("expected exactly 1 preflight list call (no informer list), got %d", listCalls.Load())
	}
	if watchCalls.Load() != 1 {
		t.Errorf("expected exactly 1 preflight watch call, got %d", watchCalls.Load())
	}
	if ctrl.snapshotInformer.HasSynced() {
		t.Error("expected snapshotInformer not to be started/synced")
	}
}

func TestSnapshotFinalizerController_Run_ListForbiddenDisablesController(t *testing.T) {
	snapClient := snapshotfake.NewSimpleClientset()
	var watchCalls atomic.Int32

	snapClient.PrependReactor("list", "volumesnapshots", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrs.NewForbidden(
			schema.GroupResource{Group: snapshotAPIGroup, Resource: "volumesnapshots"},
			"",
			errors.New("cannot list volumesnapshots"),
		)
	})
	snapClient.PrependWatchReactor("volumesnapshots", func(action k8stesting.Action) (bool, watch.Interface, error) {
		watchCalls.Add(1)
		return true, watch.NewFake(), nil
	})

	ctrl := NewSnapshotFinalizerController(
		snapClient,
		newFakeClaimLister(),
		newSnapshotCapabilities(),
		10*time.Millisecond,
		WithKubeClient(newFakeKubeClientForSSAR(true, nil, nil)),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if !runWithTimeout(t, ctrl, ctx, &sync.WaitGroup{}, 2*time.Second) {
		cancel()
		t.Fatal("expected Run to exit cleanly when list on volumesnapshots is forbidden")
	}
	if watchCalls.Load() != 0 {
		t.Errorf("expected 0 watch calls when list is forbidden, got %d", watchCalls.Load())
	}
}

func TestSnapshotFinalizerController_Run_UpdateDeniedDisablesController(t *testing.T) {
	snapClient := snapshotfake.NewSimpleClientset()
	var listCalls atomic.Int32
	fakeWatch := watch.NewFake()

	snapClient.PrependReactor("list", "volumesnapshots", func(action k8stesting.Action) (bool, runtime.Object, error) {
		listCalls.Add(1)
		return true, &crdv1.VolumeSnapshotList{
			ListMeta: metav1.ListMeta{ResourceVersion: "7"},
		}, nil
	})
	snapClient.PrependWatchReactor("volumesnapshots", func(action k8stesting.Action) (bool, watch.Interface, error) {
		return true, fakeWatch, nil
	})

	var gotAttrs *authorizationv1.ResourceAttributes
	kubeClient := newFakeKubeClientForSSAR(false, nil, func(sar *authorizationv1.SelfSubjectAccessReview) {
		if sar.Spec.ResourceAttributes != nil {
			copied := *sar.Spec.ResourceAttributes
			gotAttrs = &copied
		}
	})

	ctrl := NewSnapshotFinalizerController(
		snapClient,
		newFakeClaimLister(),
		newSnapshotCapabilities(),
		10*time.Millisecond,
		WithKubeClient(kubeClient),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if !runWithTimeout(t, ctrl, ctx, &sync.WaitGroup{}, 2*time.Second) {
		cancel()
		t.Fatal("expected Run to exit cleanly when update permission on volumesnapshots is denied")
	}
	if !fakeWatch.IsStopped() {
		t.Error("expected preflight watcher to be stopped")
	}
	if listCalls.Load() != 1 {
		t.Errorf("expected exactly 1 preflight list call (no informer list), got %d", listCalls.Load())
	}
	if ctrl.snapshotInformer.HasSynced() {
		t.Error("expected snapshotInformer not to be started/synced")
	}
	if gotAttrs == nil {
		t.Fatal("expected SelfSubjectAccessReview to be submitted")
	}
	if gotAttrs.Group != snapshotAPIGroup || gotAttrs.Version != crdv1.SchemeGroupVersion.Version || gotAttrs.Resource != "volumesnapshots" || gotAttrs.Verb != "update" || gotAttrs.Namespace != "" {
		t.Errorf("unexpected SelfSubjectAccessReview attributes: %+v", gotAttrs)
	}
}

func TestSnapshotFinalizerController_Run_SSARForbiddenFallsBackAndSweeps(t *testing.T) {
	orphanSnapshot := &crdv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "orphan-snap",
			Namespace:  "default",
			Finalizers: []string{snapshotSourceProtectionFinalizer},
		},
	}
	snapClient := snapshotfake.NewSimpleClientset(orphanSnapshot)
	kubeClient := newFakeKubeClientForSSAR(false, apierrs.NewForbidden(
		schema.GroupResource{Group: authorizationv1.GroupName, Resource: "selfsubjectaccessreviews"},
		"",
		errors.New("ssar forbidden"),
	), nil)

	ctrl := NewSnapshotFinalizerController(
		snapClient,
		newFakeClaimLister(),
		newSnapshotCapabilities(),
		10*time.Millisecond,
		WithKubeClient(kubeClient),
	)
	ctrl.preflightBackoff = wait.Backoff{Duration: time.Millisecond, Factor: 1.0, Steps: 5}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		ctrl.Run(ctx, &sync.WaitGroup{})
	}()

	err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 2*time.Second, true, func(ctx context.Context) (bool, error) {
		updated, err := snapClient.SnapshotV1().VolumeSnapshots("default").Get(ctx, "orphan-snap", metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		return !checkFinalizer(updated, snapshotSourceProtectionFinalizer), nil
	})
	cancel()
	<-done

	if err != nil {
		t.Fatalf("expected orphaned finalizer to be removed when SSAR itself is forbidden: %v", err)
	}
}

func TestSnapshotFinalizerController_Run_TransientListErrorRetriesAndCatchesWatchForbidden(t *testing.T) {
	snapClient := snapshotfake.NewSimpleClientset()
	var listAttempts atomic.Int32
	var watchCalls atomic.Int32

	snapClient.PrependReactor("list", "volumesnapshots", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if listAttempts.Add(1) == 1 {
			return true, nil, apierrs.NewServiceUnavailable("apiserver temporarily unavailable")
		}
		return true, &crdv1.VolumeSnapshotList{
			ListMeta: metav1.ListMeta{ResourceVersion: "10"},
		}, nil
	})
	snapClient.PrependWatchReactor("volumesnapshots", func(action k8stesting.Action) (bool, watch.Interface, error) {
		watchCalls.Add(1)
		return true, nil, apierrs.NewForbidden(
			schema.GroupResource{Group: snapshotAPIGroup, Resource: "volumesnapshots"},
			"",
			errors.New("cannot watch volumesnapshots"),
		)
	})

	ctrl := NewSnapshotFinalizerController(
		snapClient,
		newFakeClaimLister(),
		newSnapshotCapabilities(),
		10*time.Millisecond,
		WithKubeClient(newFakeKubeClientForSSAR(true, nil, nil)),
	)
	ctrl.preflightBackoff = wait.Backoff{Duration: time.Millisecond, Factor: 1.0, Steps: 5}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if !runWithTimeout(t, ctrl, ctx, &sync.WaitGroup{}, 2*time.Second) {
		cancel()
		t.Fatal("expected Run to retry transient list error and disable controller on watch 403")
	}
	if listAttempts.Load() != 2 {
		t.Errorf("expected 2 preflight list attempts (no informer list), got %d", listAttempts.Load())
	}
	if watchCalls.Load() != 1 {
		t.Errorf("expected 1 preflight watch call after list retry succeeded, got %d", watchCalls.Load())
	}
	if ctrl.snapshotInformer.HasSynced() {
		t.Error("expected snapshotInformer not to be started/synced")
	}
}

func TestSnapshotFinalizerController_Run_TransientWatchErrorRetriesAndSweeps(t *testing.T) {
	orphanSnapshot := &crdv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "orphan-snap",
			Namespace:  "default",
			Finalizers: []string{snapshotSourceProtectionFinalizer},
		},
	}
	snapClient := snapshotfake.NewSimpleClientset(orphanSnapshot)
	var watchAttempts atomic.Int32

	snapClient.PrependWatchReactor("volumesnapshots", func(action k8stesting.Action) (bool, watch.Interface, error) {
		if watchAttempts.Add(1) == 1 {
			return true, nil, apierrs.NewServiceUnavailable("transient watch error")
		}
		return false, nil, nil
	})

	ctrl := NewSnapshotFinalizerController(
		snapClient,
		newFakeClaimLister(),
		newSnapshotCapabilities(),
		10*time.Millisecond,
		WithKubeClient(newFakeKubeClientForSSAR(true, nil, nil)),
	)
	ctrl.preflightBackoff = wait.Backoff{Duration: time.Millisecond, Factor: 1.0, Steps: 5}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		ctrl.Run(ctx, &sync.WaitGroup{})
	}()

	err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 2*time.Second, true, func(ctx context.Context) (bool, error) {
		updated, err := snapClient.SnapshotV1().VolumeSnapshots("default").Get(ctx, "orphan-snap", metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		return !checkFinalizer(updated, snapshotSourceProtectionFinalizer), nil
	})
	cancel()
	<-done

	if err != nil {
		t.Fatalf("expected controller to recover after transient watch error and sweep finalizer: %v", err)
	}
	if watchAttempts.Load() < 2 {
		t.Errorf("expected watch to be retried after transient failure, got %d attempt(s)", watchAttempts.Load())
	}
}

func TestSnapshotFinalizerController_Run_ContextCanceledDuringPreflightBackoff(t *testing.T) {
	snapClient := snapshotfake.NewSimpleClientset()
	listCalled := make(chan struct{}, 1)

	snapClient.PrependReactor("list", "volumesnapshots", func(action k8stesting.Action) (bool, runtime.Object, error) {
		select {
		case listCalled <- struct{}{}:
		default:
		}
		return true, nil, apierrs.NewServiceUnavailable("apiserver unavailable")
	})

	ctrl := NewSnapshotFinalizerController(
		snapClient,
		newFakeClaimLister(),
		newSnapshotCapabilities(),
		10*time.Millisecond,
		WithKubeClient(newFakeKubeClientForSSAR(true, nil, nil)),
	)
	ctrl.preflightBackoff = wait.Backoff{Duration: 10 * time.Second, Factor: 1.0, Steps: 5}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctrl.Run(ctx, &sync.WaitGroup{})
	}()

	select {
	case <-listCalled:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for first preflight list attempt")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("expected Run to exit promptly when context is canceled during preflight backoff")
	}
}
