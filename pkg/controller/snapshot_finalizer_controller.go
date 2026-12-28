package controller

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-csi/csi-lib-utils/rpc"
	"github.com/kubernetes-csi/external-provisioner/v6/pkg/features"
	authorizationv1 "k8s.io/api/authorization/v1"
	v1 "k8s.io/api/core/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	crdv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	snapclientset "github.com/kubernetes-csi/external-snapshotter/client/v8/clientset/versioned"
)

const defaultPreflightTimeout = 30 * time.Second

var defaultPreflightBackoff = wait.Backoff{
	Duration: time.Second,
	Factor:   2.0,
	Jitter:   0.1,
	Steps:    math.MaxInt32,
	Cap:      30 * time.Second,
}

// SnapshotFinalizerOption configures optional dependencies on SnapshotFinalizerController.
type SnapshotFinalizerOption func(*SnapshotFinalizerController)

// WithKubeClient configures a Kubernetes client used during preflight to verify
// update permission on VolumeSnapshots via SelfSubjectAccessReview.
func WithKubeClient(kubeClient kubernetes.Interface) SnapshotFinalizerOption {
	return func(c *SnapshotFinalizerController) {
		c.kubeClient = kubeClient
	}
}

// SnapshotFinalizerController periodically sweeps all VolumeSnapshots (via a
// local informer cache) looking for the provisioner's source-protection
// finalizer. When it finds one, it checks whether any Pending PVC still
// references that snapshot. If not, the finalizer is orphaned and is removed.
//
// This handles the case where the finalizer becomes orphaned due to:
//   - Provisioner crash between setting and removing the finalizer
//   - Duplicate provisioning race where the second attempt fails permanently
//   - PVC deletion while provisioning is still in progress
type SnapshotFinalizerController struct {
	kubeClient       kubernetes.Interface
	snapshotClient   snapclientset.Interface
	snapshotInformer cache.SharedInformer
	claimLister      corelisters.PersistentVolumeClaimLister

	resyncInterval   time.Duration
	preflightTimeout time.Duration
	preflightBackoff wait.Backoff
}

// NewSnapshotFinalizerController creates a new controller for removing orphaned
// snapshot source-protection finalizers after provisioning completes or fails.
// Returns nil if the snapshot client is nil or the driver lacks snapshot capability.
func NewSnapshotFinalizerController(
	snapshotClient snapclientset.Interface,
	claimLister corelisters.PersistentVolumeClaimLister,
	controllerCapabilities rpc.ControllerCapabilitySet,
	sweepInterval time.Duration,
	opts ...SnapshotFinalizerOption,
) *SnapshotFinalizerController {
	if snapshotClient == nil {
		return nil
	}
	if !controllerCapabilities[csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT] {
		return nil
	}

	snapshotInformer := cache.NewSharedInformer(
		cache.ToListWatcherWithWatchListSemantics(
			&cache.ListWatch{
				ListFunc: func(options metav1.ListOptions) (runtime.Object, error) {
					return snapshotClient.SnapshotV1().VolumeSnapshots("").List(context.Background(), options)
				},
				WatchFunc: func(options metav1.ListOptions) (watch.Interface, error) {
					return snapshotClient.SnapshotV1().VolumeSnapshots("").Watch(context.Background(), options)
				},
			},
			snapshotClient,
		),
		&crdv1.VolumeSnapshot{},
		10*time.Minute,
	)

	c := &SnapshotFinalizerController{
		snapshotClient:   snapshotClient,
		snapshotInformer: snapshotInformer,
		claimLister:      claimLister,
		resyncInterval:   sweepInterval,
		preflightTimeout: defaultPreflightTimeout,
		preflightBackoff: defaultPreflightBackoff,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// Run starts the controller's periodic sweep loop.
func (c *SnapshotFinalizerController) Run(ctx context.Context, wg *sync.WaitGroup) {
	klog.Info("Starting SnapshotFinalizerProtection controller")
	defer utilruntime.HandleCrash()

	if !c.preflight(ctx) {
		return
	}

	go c.snapshotInformer.Run(ctx.Done())

	if !cache.WaitForCacheSync(ctx.Done(), c.snapshotInformer.HasSynced) {
		klog.Error("SnapshotFinalizerProtection: failed to sync informer caches")
		return
	}

	if utilfeature.DefaultFeatureGate.Enabled(features.ReleaseLeaderElectionOnExit) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wait.Until(func() { c.sweepOrphanedFinalizers(ctx) }, c.resyncInterval, ctx.Done())
		}()
	} else {
		go wait.Until(func() { c.sweepOrphanedFinalizers(ctx) }, c.resyncInterval, ctx.Done())
	}

	klog.Info("Started SnapshotFinalizerProtection controller")
	<-ctx.Done()
	klog.Info("Shutting down SnapshotFinalizerProtection controller")
}

// preflight verifies that the provisioner has the optional RBAC permissions
// ("list", "watch", and "update") on VolumeSnapshots before starting the
// informer. It returns true when the controller should proceed, and false when
// missing permissions or context cancellation should disable it. Transient
// errors are retried with backoff instead of starting the informer unverified.
func (c *SnapshotFinalizerController) preflight(ctx context.Context) bool {
	backoff := c.preflightBackoff
	if backoff.Steps <= 0 {
		backoff = defaultPreflightBackoff
	}
	timeout := c.preflightTimeout
	if timeout <= 0 {
		timeout = defaultPreflightTimeout
	}

	var permitted bool
	err := wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		ok, err := c.checkPermissions(ctx, timeout)
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			klog.Warningf("SnapshotFinalizerProtection: transient error checking volumesnapshot permissions, will retry: %v", err)
			return false, nil
		}
		permitted = ok
		return true, nil
	})
	if err != nil {
		return false
	}
	return permitted
}

func (c *SnapshotFinalizerController) checkPermissions(ctx context.Context, timeout time.Duration) (bool, error) {
	listCtx, listCancel := context.WithTimeout(ctx, timeout)
	list, err := c.snapshotClient.SnapshotV1().VolumeSnapshots("").List(listCtx, metav1.ListOptions{Limit: 1})
	listCancel()
	if err != nil {
		if apierrs.IsForbidden(err) {
			klog.V(3).Infof("SnapshotFinalizerProtection: disabled, missing list permission on volumesnapshots: %v", err)
			return false, nil
		}
		return false, err
	}

	var resourceVersion string
	if list != nil {
		resourceVersion = list.ResourceVersion
	}

	watchCtx, watchCancel := context.WithTimeout(ctx, timeout)
	timeoutSeconds := int64(1)
	watcher, err := c.snapshotClient.SnapshotV1().VolumeSnapshots("").Watch(watchCtx, metav1.ListOptions{
		ResourceVersion: resourceVersion,
		TimeoutSeconds:  &timeoutSeconds,
	})
	watchCtxErr := watchCtx.Err()
	if watcher != nil {
		watcher.Stop()
	}
	watchCancel()
	if err == nil && watchCtxErr != nil {
		// client-go's Request.Watch converts timeout errors into (emptyWatch, nil).
		err = watchCtxErr
	}
	if err != nil {
		if apierrs.IsForbidden(err) {
			klog.V(3).Infof("SnapshotFinalizerProtection: disabled, missing watch permission on volumesnapshots: %v", err)
			return false, nil
		}
		return false, err
	}

	if c.kubeClient != nil {
		sarCtx, sarCancel := context.WithTimeout(ctx, timeout)
		sar, err := c.kubeClient.AuthorizationV1().SelfSubjectAccessReviews().Create(
			sarCtx,
			&authorizationv1.SelfSubjectAccessReview{
				Spec: authorizationv1.SelfSubjectAccessReviewSpec{
					ResourceAttributes: &authorizationv1.ResourceAttributes{
						Group:    snapshotAPIGroup,
						Version:  crdv1.SchemeGroupVersion.Version,
						Resource: "volumesnapshots",
						Verb:     "update",
					},
				},
			},
			metav1.CreateOptions{},
		)
		sarCancel()
		if err != nil {
			if apierrs.IsForbidden(err) || apierrs.IsNotFound(err) {
				klog.V(4).Infof("SnapshotFinalizerProtection: unable to verify update permission via SelfSubjectAccessReview, proceeding with list/watch permissions: %v", err)
				return true, nil
			}
			return false, err
		}
		if sar == nil || !sar.Status.Allowed {
			reason := ""
			if sar != nil {
				reason = sar.Status.Reason
			}
			klog.V(3).Infof("SnapshotFinalizerProtection: disabled, missing update permission on volumesnapshots (reason: %q)", reason)
			return false, nil
		}
	}

	return true, nil
}

// sweepOrphanedFinalizers iterates VolumeSnapshots from the local informer cache
// and checks whether any still carry the provisioner's finalizer without a
// corresponding Pending PVC. This catches cases where PVC deletion events were
// missed (e.g., controller was not running when the PVC was deleted).
func (c *SnapshotFinalizerController) sweepOrphanedFinalizers(ctx context.Context) {
	snapshots := c.snapshotInformer.GetStore().List()

	// Build an index of snapshots that have at least one Pending PVC referencing
	// them. This makes the per-snapshot check O(1) instead of scanning all PVCs.
	pendingSnapshots := c.buildPendingSnapshotIndex()

	for _, obj := range snapshots {
		if ctx.Err() != nil {
			return
		}
		snapshot, ok := obj.(*crdv1.VolumeSnapshot)
		if !ok {
			continue
		}
		if !checkFinalizer(snapshot, snapshotSourceProtectionFinalizer) {
			continue
		}
		key := snapshot.Namespace + "/" + snapshot.Name
		if pendingSnapshots.Has(key) {
			continue
		}
		c.removeSnapshotFinalizer(ctx, snapshot)
	}
}

// buildPendingSnapshotIndex returns a set of "namespace/name" keys for snapshots
// that are currently referenced by at least one PVC whose provisioning has not
// yet completed (Phase is Pending or empty).
func (c *SnapshotFinalizerController) buildPendingSnapshotIndex() sets.Set[string] {
	allPVCs, err := c.claimLister.List(labels.Everything())
	if err != nil {
		klog.V(3).Infof("SnapshotFinalizerProtection: failed to list PVCs: %v", err)
		return nil
	}

	pending := sets.New[string]()
	for _, pvc := range allPVCs {
		if pvc.Status.Phase != v1.ClaimPending && pvc.Status.Phase != "" {
			continue
		}
		if !isSnapshotSourcePVC(pvc) {
			continue
		}
		snapNs, snapName := snapshotNameFromPVC(pvc)
		pending.Insert(snapNs + "/" + snapName)
	}
	return pending
}

// removeSnapshotFinalizer removes the provisioner's source-protection finalizer
// from the given snapshot.
func (c *SnapshotFinalizerController) removeSnapshotFinalizer(ctx context.Context, snapshot *crdv1.VolumeSnapshot) {
	namespace := snapshot.Namespace
	snapshotName := snapshot.Name

	// No Pending PVC references this snapshot. Remove the finalizer.
	finalizers := make([]string, 0, len(snapshot.Finalizers))
	for _, f := range snapshot.Finalizers {
		if f != snapshotSourceProtectionFinalizer {
			finalizers = append(finalizers, f)
		}
	}

	clone := snapshot.DeepCopy()
	clone.Finalizers = finalizers
	if _, err := c.snapshotClient.SnapshotV1().VolumeSnapshots(namespace).Update(ctx, clone, metav1.UpdateOptions{}); err != nil {
		if apierrs.IsNotFound(err) || apierrs.IsConflict(err) {
			klog.V(4).Infof("SnapshotFinalizerProtection: transient error removing finalizer from snapshot %s/%s, will retry: %v", namespace, snapshotName, err)
			return
		}
		if apierrs.IsForbidden(err) {
			klog.V(3).Infof("SnapshotFinalizerProtection: unable to remove finalizer from snapshot %s/%s due to missing RBAC permissions: %v", namespace, snapshotName, err)
			return
		}
		klog.Warningf("SnapshotFinalizerProtection: failed to remove finalizer from snapshot %s/%s: %v", namespace, snapshotName, err)
		return
	}

	klog.Infof("SnapshotFinalizerProtection: removed orphaned finalizer from snapshot %s/%s", namespace, snapshotName)
}

func isSnapshotSourcePVC(pvc *v1.PersistentVolumeClaim) bool {
	if pvc.Spec.DataSource != nil && pvc.Spec.DataSource.Kind == snapshotKind &&
		(pvc.Spec.DataSource.APIGroup == nil || *pvc.Spec.DataSource.APIGroup == snapshotAPIGroup) {
		return true
	}
	if pvc.Spec.DataSourceRef != nil && pvc.Spec.DataSourceRef.Kind == snapshotKind &&
		(pvc.Spec.DataSourceRef.APIGroup == nil || *pvc.Spec.DataSourceRef.APIGroup == snapshotAPIGroup) {
		return true
	}
	return false
}

// snapshotNameFromPVC returns the snapshot name and namespace referenced by a PVC.
// It checks both DataSource and DataSourceRef fields. For cross-namespace references
// via DataSourceRef, the snapshot namespace may differ from the PVC namespace.
func snapshotNameFromPVC(pvc *v1.PersistentVolumeClaim) (namespace, name string) {
	if pvc.Spec.DataSource != nil && pvc.Spec.DataSource.Kind == snapshotKind &&
		(pvc.Spec.DataSource.APIGroup == nil || *pvc.Spec.DataSource.APIGroup == snapshotAPIGroup) {
		return pvc.Namespace, pvc.Spec.DataSource.Name
	}
	if pvc.Spec.DataSourceRef != nil && pvc.Spec.DataSourceRef.Kind == snapshotKind &&
		(pvc.Spec.DataSourceRef.APIGroup == nil || *pvc.Spec.DataSourceRef.APIGroup == snapshotAPIGroup) {
		ns := pvc.Namespace
		if pvc.Spec.DataSourceRef.Namespace != nil && len(*pvc.Spec.DataSourceRef.Namespace) > 0 {
			ns = *pvc.Spec.DataSourceRef.Namespace
		}
		return ns, pvc.Spec.DataSourceRef.Name
	}
	return "", ""
}
