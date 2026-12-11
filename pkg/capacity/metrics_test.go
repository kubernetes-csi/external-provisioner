/*
Copyright 2020 The Kubernetes Authors.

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

package capacity

import (
	"fmt"
	"testing"

	"github.com/kubernetes-csi/external-provisioner/v6/pkg/capacity/topology"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/component-base/metrics"
)

func newCapacityMetricsController() (*Controller, metrics.KubeRegistry) {
	// Populate the informer store directly. The informer does not need to run.
	informer := informers.NewSharedInformerFactory(nil, 0).Storage().V1().CSIStorageCapacities()
	c := &Controller{
		driverName:  driverName,
		managedByID: managedByID,
		cInformer:   informer,
		capacities:  make(map[WorkItem]*storagev1.CSIStorageCapacity),
	}
	registry := metrics.NewKubeRegistry()
	registry.CustomMustRegister(c)
	return c, registry
}

func metricsCapacity(name, class string, selector *metav1.LabelSelector) *storagev1.CSIStorageCapacity {
	return &storagev1.CSIStorageCapacity{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				DriverNameLabel: driverName,
				ManagedByLabel:  managedByID,
			},
		},
		StorageClassName: class,
		NodeTopology:     selector,
	}
}

// TestCapacityMetricsObsolete checks that each object without an exact topology match counts as obsolete.
func TestCapacityMetricsObsolete(t *testing.T) {
	for _, tc := range []struct {
		name     string
		segment  topology.Segment
		selector *metav1.LabelSelector
		obsolete int64
	}{
		{name: "same labels", segment: deep, selector: deep.GetLabelSelector()},
		{name: "different label value", segment: deep, selector: deepOther.GetLabelSelector(), obsolete: 2},
		{name: "absent selector", obsolete: 2},
		{name: "nil versus empty labels", selector: &metav1.LabelSelector{MatchLabels: map[string]string{}}, obsolete: 2},
		{name: "empty expressions", selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{}}, obsolete: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, registry := newCapacityMetricsController()
			c.capacities[WorkItem{segment: &tc.segment, storageClassName: "fast"}] = nil
			store := c.cInformer.Informer().GetStore()
			// Objects with the same topology key still count individually.
			for _, name := range []string{"first", "second"} {
				if err := store.Add(metricsCapacity(name, "fast", tc.selector)); err != nil {
					t.Fatal(err)
				}
			}
			if err := (objects{goal: 1, obsolete: tc.obsolete}).verify(registry); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestCapacityMetricsSendsOutsideLock checks that a blocked metric send leaves the capacity lock available.
func TestCapacityMetricsSendsOutsideLock(t *testing.T) {
	c, _ := newCapacityMetricsController()
	ch := make(chan metrics.Metric)
	go func() {
		defer close(ch)
		c.CollectWithStability(ch)
	}()
	<-ch
	unlocked := c.capacitiesLock.TryLock()
	if unlocked {
		c.capacitiesLock.Unlock()
	}
	for range ch {
	}
	if !unlocked {
		t.Error("metric emission holds the capacity lock")
	}
}

// BenchmarkCapacityMetricsGather measures gather time and allocations as the number of nodes grows.
func BenchmarkCapacityMetricsGather(b *testing.B) {
	for _, count := range []int{100, 500, 1000, 2000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			c, registry := newCapacityMetricsController()
			store := c.cInformer.Informer().GetStore()
			for i := range count {
				name := fmt.Sprintf("node-%d", i)
				segment := topology.Segment{{Key: "topology.example.com/node", Value: name}}
				capacity := metricsCapacity(name, "fast", segment.GetLabelSelector())
				c.capacities[WorkItem{segment: &segment, storageClassName: "fast"}] = capacity
				if err := store.Add(capacity); err != nil {
					b.Fatal(err)
				}
			}

			b.ReportAllocs()
			for b.Loop() {
				if _, err := registry.Gather(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
