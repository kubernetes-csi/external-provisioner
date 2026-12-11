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
	"context"
	"fmt"
	"sync"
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
		queue:       &rateLimitingQueue{},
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

func TestCapacityMetrics(t *testing.T) {
	var nilSegment topology.Segment
	empty := topology.Segment{}
	regionZone := topology.Segment{{Key: "region", Value: "west"}, {Key: "zone", Value: "a"}}
	for _, tc := range []struct {
		name     string
		segment  *topology.Segment
		selector *metav1.LabelSelector
		obsolete int64
	}{
		{name: "multiple labels", segment: &regionZone, selector: &metav1.LabelSelector{MatchLabels: map[string]string{"zone": "a", "region": "west"}}},
		{name: "subset of labels", segment: &regionZone, selector: &metav1.LabelSelector{MatchLabels: map[string]string{"zone": "a"}}, obsolete: 1},
		{name: "different label value", segment: &regionZone, selector: &metav1.LabelSelector{MatchLabels: map[string]string{"zone": "b", "region": "west"}}, obsolete: 1},
		{name: "absent selector", segment: &nilSegment, obsolete: 1},
		{name: "nil labels", segment: &nilSegment, selector: &metav1.LabelSelector{}},
		{name: "empty labels", segment: &empty, selector: &metav1.LabelSelector{MatchLabels: map[string]string{}}},
		{name: "empty desired labels with nil observed labels", segment: &empty, selector: &metav1.LabelSelector{}, obsolete: 1},
		{name: "nil desired labels with empty observed labels", segment: &nilSegment, selector: &metav1.LabelSelector{MatchLabels: map[string]string{}}, obsolete: 1},
		{name: "empty expressions", segment: &nilSegment, selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{}}, obsolete: 1},
		{name: "expression", segment: &regionZone, selector: &metav1.LabelSelector{
			MatchLabels: map[string]string{"region": "west", "zone": "a"},
			MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: "zone", Operator: metav1.LabelSelectorOpIn, Values: []string{"a"}},
			},
		}, obsolete: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, registry := newCapacityMetricsController()
			c.capacities[WorkItem{segment: tc.segment, storageClassName: "fast"}] = nil
			store := c.cInformer.Informer().GetStore()
			if err := store.Add(metricsCapacity("observed", "fast", tc.selector)); err != nil {
				t.Fatal(err)
			}
			if err := (objects{goal: 1, obsolete: tc.obsolete}).verify(registry); err != nil {
				t.Fatal(err)
			}
		})
	}

	t.Run("classes, adoption and duplicates", func(t *testing.T) {
		c, registry := newCapacityMetricsController()
		selector := regionZone.GetLabelSelector()
		current := metricsCapacity("current", "fast", selector)
		c.capacities[WorkItem{segment: &regionZone, storageClassName: "fast"}] = current
		c.capacities[WorkItem{segment: &regionZone, storageClassName: "slow"}] = nil
		unmanaged := metricsCapacity("unmanaged", "unknown", selector)
		unmanaged.Labels[ManagedByLabel] = "other"
		foreign := metricsCapacity("foreign", "unknown", selector)
		foreign.Labels[DriverNameLabel] = "other"
		store := c.cInformer.Informer().GetStore()
		for _, capacity := range []*storagev1.CSIStorageCapacity{
			current, metricsCapacity("awaiting-adoption", "slow", selector),
			metricsCapacity("duplicate", "fast", selector),
			metricsCapacity("obsolete", "unknown", selector),
			metricsCapacity("another-obsolete", "unknown", selector), unmanaged, foreign,
		} {
			if err := store.Add(capacity); err != nil {
				t.Fatal(err)
			}
		}
		if err := (objects{goal: 2, current: 1, obsolete: 2}).verify(registry); err != nil {
			t.Fatal(err)
		}
	})
}

func TestCapacityMetricsConcurrent(t *testing.T) {
	c, registry := newCapacityMetricsController()
	segment := topology.Segment{{Key: "node", Value: "node-1"}}
	c.capacities[WorkItem{segment: &segment, storageClassName: "fast"}] = nil
	store := c.cInformer.Informer().GetStore()
	ctx := context.Background()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 2 {
		wg.Go(func() {
			<-start
			for range 100 {
				if _, err := registry.Gather(); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Go(func() {
		<-start
		for i := range 100 {
			capacity := metricsCapacity("capacity", "fast", segment.GetLabelSelector())
			capacity.ResourceVersion = fmt.Sprint(i)
			if err := store.Add(capacity); err != nil {
				t.Error(err)
				return
			}
			c.onCAddOrUpdate(ctx, capacity)
			if err := store.Delete(capacity); err != nil {
				t.Error(err)
				return
			}
			c.onCDelete(ctx, capacity)
		}
	})
	close(start)
	wg.Wait()
	if err := (objects{goal: 1}).verify(registry); err != nil {
		t.Fatal(err)
	}
}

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
