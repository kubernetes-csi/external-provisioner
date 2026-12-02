/*
Copyright 2026 The Kubernetes Authors.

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

package controller

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-csi/csi-lib-utils/secretcache"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	fakeclientset "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	csitrans "k8s.io/csi-translation-lib"
	"sigs.k8s.io/sig-storage-lib-external-provisioner/v13/controller"
)

const (
	testSecretName = "creds"
	testSecretNs   = "default"
	testSecretKey  = "key"
	testSCName     = "sc-with-secret"
)

// newTestSecretCache returns the cache NewCSIProvisioner needs. ttl 0 disables caching.
func newTestSecretCache(client kubernetes.Interface, ttl time.Duration) *secretcache.Cache {
	c, err := secretcache.New(context.Background(), client, ttl, 10)
	if err != nil {
		panic(err)
	}
	return c
}

// secretTestEnv is a provisioner talking to a mock driver. It counts Secret reads and
// records the Secret value the driver received in each request.
type secretTestEnv struct {
	t     *testing.T
	p     controller.Provisioner
	cs    *fakeclientset.Clientset
	reads atomic.Int32

	mu        sync.Mutex
	seen      []string // value of testSecretKey in each request, "" if there were no secrets
	createE   error    // returned by CreateVolume
	deleteE   error    // returned by DeleteVolume
	createCap int64    // capacity CreateVolume reports
}

// newSecretTestEnv creates the env. secretValue "" means the Secret does not exist.
func newSecretTestEnv(t *testing.T, ttl time.Duration, secretValue string) *secretTestEnv {
	tmpdir := tempDir(t)
	t.Cleanup(func() { os.RemoveAll(tmpdir) })
	mockController, drv, _, controllerServer, csiConn, err := createMockServer(t, tmpdir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mockController.Finish)
	t.Cleanup(drv.Stop)

	e := &secretTestEnv{t: t, createCap: 100}
	sc := &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{Name: testSCName},
		Parameters: map[string]string{
			provisionerSecretNameKey:      testSecretName,
			provisionerSecretNamespaceKey: testSecretNs,
		},
	}
	objs := []runtime.Object{sc}
	if secretValue != "" {
		objs = append(objs, newTestSecret(secretValue))
	}
	e.cs = fakeclientset.NewSimpleClientset(objs...)
	e.cs.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		e.reads.Add(1)
		return false, nil, nil
	})

	record := func(secrets map[string]string, errp *error) (int64, error) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.seen = append(e.seen, secrets[testSecretKey])
		return e.createCap, *errp
	}
	controllerServer.EXPECT().CreateVolume(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
			capacity, err := record(req.Secrets, &e.createE)
			if err != nil {
				return nil, err
			}
			return &csi.CreateVolumeResponse{Volume: &csi.Volume{CapacityBytes: capacity, VolumeId: "vol"}}, nil
		}).AnyTimes()
	controllerServer.EXPECT().DeleteVolume(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
			if _, err := record(req.Secrets, &e.deleteE); err != nil {
				return nil, err
			}
			return &csi.DeleteVolumeResponse{}, nil
		}).AnyTimes()

	pluginCaps, controllerCaps := provisionCapabilities()
	var pvcNodeStore *InMemoryStore
	if SupportsTopology(pluginCaps) {
		pvcNodeStore = NewInMemoryStore()
	}
	scLister, _, _, _, vaLister, stopInformers := listers(e.cs)
	t.Cleanup(func() { close(stopInformers) })
	e.p = NewCSIProvisioner(e.cs, 5*time.Second, "test-provisioner", "test", 5,
		csiConn.conn, nil, driverName, pluginCaps, controllerCaps, "", false, true, csitrans.New(), scLister, nil, nil, nil, vaLister, nil, false, defaultfsType, nil, true, false, pvcNodeStore, newTestSecretCache(e.cs, ttl))
	return e
}

func newTestSecret(value string) *v1.Secret {
	return &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testSecretName, Namespace: testSecretNs},
		Data:       map[string][]byte{testSecretKey: []byte(value)},
	}
}

func (e *secretTestEnv) setSecret(value string) {
	e.t.Helper()
	if _, err := e.cs.CoreV1().Secrets(testSecretNs).Update(context.Background(), newTestSecret(value), metav1.UpdateOptions{}); err != nil {
		e.t.Fatal(err)
	}
}

// setDriverError sets the error of both CreateVolume and DeleteVolume.
func (e *secretTestEnv) setDriverError(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.createE, e.deleteE = err, err
}

func (e *secretTestEnv) seenValues() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.seen...)
}

// provision runs Provision with a StorageClass that names the Secret, or none if withSecret is false.
func (e *secretTestEnv) provision(withSecret bool) error {
	params := map[string]string{}
	if withSecret {
		params[provisionerSecretNameKey] = testSecretName
		params[provisionerSecretNamespaceKey] = testSecretNs
	}
	policy := v1.PersistentVolumeReclaimDelete
	_, _, err := e.p.Provision(context.Background(), controller.ProvisionOptions{
		StorageClass: &storagev1.StorageClass{ReclaimPolicy: &policy, Parameters: params},
		PVName:       "test-name",
		PVC:          createFakePVC(100),
	})
	return err
}

// deletePV runs Delete. viaAnnotation selects the deletion annotations instead of the StorageClass.
func (e *secretTestEnv) deletePV(viaAnnotation bool) error {
	pv := &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv"},
		Spec: v1.PersistentVolumeSpec{
			PersistentVolumeSource: v1.PersistentVolumeSource{
				CSI: &v1.CSIPersistentVolumeSource{Driver: driverName, VolumeHandle: "vol"},
			},
		},
	}
	if viaAnnotation {
		pv.Annotations = map[string]string{
			annDeletionProvisionerSecretRefName:      testSecretName,
			annDeletionProvisionerSecretRefNamespace: testSecretNs,
		}
	} else {
		pv.Spec.StorageClassName = testSCName
		pv.Spec.ClaimRef = &v1.ObjectReference{Name: "pvc", Namespace: testSecretNs}
	}
	return e.p.Delete(context.Background(), pv)
}

func TestSecretReads(t *testing.T) {
	const n = 5
	for name, tc := range map[string]struct {
		ttl       time.Duration
		wantReads int32
	}{
		"cache off: every Provision and Delete reads the Secret": {ttl: 0, wantReads: 2 * n},
		"cache on: one read for all Provisions and Deletes":      {ttl: time.Hour, wantReads: 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSecretTestEnv(t, tc.ttl, "v1")
			for range n {
				if err := e.provision(true); err != nil {
					t.Fatal(err)
				}
				if err := e.deletePV(true); err != nil {
					t.Fatal(err)
				}
			}
			if got := e.reads.Load(); got != tc.wantReads {
				t.Errorf("Secret reads: got %d, want %d", got, tc.wantReads)
			}
		})
	}
}

func TestCredentialsRefused(t *testing.T) {
	for _, op := range []string{"Provision", "Delete via annotation", "Delete via StorageClass"} {
		for name, tc := range map[string]struct {
			code        codes.Code
			wantRefresh bool
		}{
			"Unauthenticated":   {codes.Unauthenticated, true},
			"PermissionDenied":  {codes.PermissionDenied, true},
			"Internal":          {codes.Internal, false},
			"ResourceExhausted": {codes.ResourceExhausted, false},
			"Unavailable":       {codes.Unavailable, false},
			"InvalidArgument":   {codes.InvalidArgument, false},
		} {
			t.Run(op+"/"+name, func(t *testing.T) {
				e := newSecretTestEnv(t, time.Hour, "old")
				call := func() error {
					switch op {
					case "Provision":
						return e.provision(true)
					case "Delete via annotation":
						return e.deletePV(true)
					default:
						return e.deletePV(false)
					}
				}

				e.setDriverError(status.Error(tc.code, "no"))
				if err := call(); status.Code(err) != tc.code {
					t.Fatalf("first call: got error %v, want code %v", err, tc.code)
				}
				// The Secret is rotated; the driver accepts the next request.
				e.setSecret("new")
				e.setDriverError(nil)
				if err := call(); err != nil {
					t.Fatalf("second call: %v", err)
				}

				wantSeen, wantReads := []string{"old", "old"}, int32(1)
				if tc.wantRefresh {
					wantSeen, wantReads = []string{"old", "new"}, 2
				}
				if got := e.seenValues(); len(got) != 2 || got[0] != wantSeen[0] || got[1] != wantSeen[1] {
					t.Errorf("Secret values seen by the driver: got %v, want %v", got, wantSeen)
				}
				if got := e.reads.Load(); got != wantReads {
					t.Errorf("Secret reads: got %d, want %d", got, wantReads)
				}
			})
		}
	}
}

// With the cache off a refusal changes nothing: the Secret is read every time anyway.
func TestCredentialsRefusedCacheOff(t *testing.T) {
	e := newSecretTestEnv(t, 0, "old")
	e.setDriverError(status.Error(codes.Unauthenticated, "no"))
	if err := e.provision(true); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("got %v", err)
	}
	e.setSecret("new")
	e.setDriverError(nil)
	if err := e.provision(true); err != nil {
		t.Fatal(err)
	}
	if got, want := e.seenValues(), []string{"old", "new"}; len(got) != 2 || got[0] != want[0] || got[1] != want[1] || e.reads.Load() != 2 {
		t.Errorf("seen %v, reads %d", got, e.reads.Load())
	}
}

// A StorageClass without a provisioner Secret has no cache entry to drop: this must not panic or read.
func TestCredentialsRefusedWithoutSecretRef(t *testing.T) {
	e := newSecretTestEnv(t, time.Hour, "v1")
	e.setDriverError(status.Error(codes.Unauthenticated, "no"))
	if err := e.provision(false); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("got %v", err)
	}
	if got := e.reads.Load(); got != 0 {
		t.Errorf("Secret reads: got %d, want 0", got)
	}
}

// If the Secret cannot be read, Delete goes on without credentials and nothing is invalidated.
func TestDeleteSecretMissing(t *testing.T) {
	for _, viaAnnotation := range []bool{true, false} {
		e := newSecretTestEnv(t, time.Hour, "")
		e.setDriverError(status.Error(codes.Unauthenticated, "no"))
		// The error comes from the driver, so Delete did go on without credentials.
		if err := e.deletePV(viaAnnotation); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("viaAnnotation=%v: got %v", viaAnnotation, err)
		}
		if got := e.seenValues(); len(got) != 1 || got[0] != "" {
			t.Errorf("viaAnnotation=%v: driver saw %v, want one request without secrets", viaAnnotation, got)
		}

		// handleSecretsForDeletion must not hand out a ref when nothing was read.
		pv := &v1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv"}}
		if viaAnnotation {
			pv.Annotations = map[string]string{
				annDeletionProvisionerSecretRefName:      testSecretName,
				annDeletionProvisionerSecretRefNamespace: testSecretNs,
			}
		} else {
			pv.Spec.StorageClassName = testSCName
			pv.Spec.ClaimRef = &v1.ObjectReference{Name: "pvc", Namespace: testSecretNs}
		}
		req := &csi.DeleteVolumeRequest{}
		ref, err := e.p.(*csiProvisioner).handleSecretsForDeletion(context.Background(), pv, req, false)
		if err != nil || ref != nil || req.Secrets != nil {
			t.Errorf("viaAnnotation=%v: got ref %v, secrets %v, err %v; want all nil", viaAnnotation, ref, req.Secrets, err)
		}

		// Errors are not cached: once the Secret exists the next Delete uses it.
		if _, err := e.cs.CoreV1().Secrets(testSecretNs).Create(context.Background(), newTestSecret("v1"), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		e.setDriverError(nil)
		if err := e.deletePV(viaAnnotation); err != nil {
			t.Fatal(err)
		}
		if got := e.seenValues(); len(got) == 0 || got[len(got)-1] != "v1" {
			t.Errorf("viaAnnotation=%v: driver saw %v, want last value v1", viaAnnotation, got)
		}
	}
}

func TestIsCredentialsRefused(t *testing.T) {
	for code, want := range map[codes.Code]bool{
		codes.Unauthenticated:  true,
		codes.PermissionDenied: true,
		codes.Unknown:          false,
		codes.InvalidArgument:  false,
		codes.NotFound:         false,
		codes.Internal:         false,
	} {
		if got := isCredentialsRefused(status.Error(code, "x")); got != want {
			t.Errorf("%v: got %v, want %v", code, got, want)
		}
	}
	if isCredentialsRefused(nil) || isCredentialsRefused(context.DeadlineExceeded) {
		t.Error("nil and non-gRPC errors must not count as refused")
	}
}

// CreateVolume succeeds with too little capacity, so Provision deletes the volume again; that
// DeleteVolume is refused. The next Provision must read the rotated Secret.
func TestCredentialsRefusedDuringCleanup(t *testing.T) {
	e := newSecretTestEnv(t, time.Hour, "old")
	e.mu.Lock()
	e.createCap, e.deleteE = 50, status.Error(codes.Unauthenticated, "no")
	e.mu.Unlock()
	if err := e.provision(true); err == nil {
		t.Fatal("expected an error for the undersized volume")
	}
	e.setSecret("new")
	e.mu.Lock()
	e.createCap, e.deleteE = 100, nil
	e.mu.Unlock()
	if err := e.provision(true); err != nil {
		t.Fatal(err)
	}
	got := e.seenValues()
	if len(got) == 0 || got[len(got)-1] != "new" || e.reads.Load() != 2 {
		t.Errorf("driver saw %v, Secret reads %d; want last value new and 2 reads", got, e.reads.Load())
	}
}
