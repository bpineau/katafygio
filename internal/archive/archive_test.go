package archive

import (
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestProjection(t *testing.T) {
	p, err := NewPolicy(Rules{Profile: "quiet", IgnoreOwned: true})
	if err != nil {
		t.Fatal(err)
	}
	key := Key{
		Resource:  "configmaps",
		Namespace: "n",
		Name:      "cm",
	}
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":            "cm",
				"namespace":       "n",
				"resourceVersion": "123",
			},
			"data":   map[string]any{"literal": "0123"},
			"status": map[string]any{"changed": true},
		},
	}
	if !p.Includes(key, obj) {
		t.Fatal("standalone object excluded")
	}
	doc := Project(obj)
	if _, ok := doc["status"]; ok || doc["data"].(map[string]any)["literal"] != "0123" ||
		obj.Object["status"] == nil {
		t.Fatal(doc)
	}
	cp := obj.DeepCopy()
	cp.SetResourceVersion("124")
	cp.Object["status"] = "different"
	if p.Changed(key, obj, cp) {
		t.Fatal("noise counted as change")
	}
	cp.SetOwnerReferences([]metav1.OwnerReference{{Name: "parent"}})
	if !p.Changed(key, obj, cp) || p.Includes(key, cp) {
		t.Fatal("lost membership transition")
	}
}

func TestArchivePolicy(t *testing.T) {
	p, err := NewPolicy(
		Rules{
			Profile:           "quiet",
			IgnoreOwned:       true,
			IncludeKinds:      []string{"ep"},
			ExcludeNamespaces: []string{"^ci-"},
			ExcludeObjects:    []string{"configmaps:demo/drop"},
		})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		group, resource string
		short           []string
		want            bool
	}{
		{"coordination.k8s.io", "leases", nil, false},
		{"other.example.org", "leases", nil, true},
		{"", "events", nil, false},
		{"events.k8s.io", "events", nil, false},
		{"", "endpoints", []string{"ep"}, true},
		{"", "secrets", nil, false},
		{"", "pods", nil, true},
	} {
		gr := schema.GroupResource{Group: test.group, Resource: test.resource}
		ar := metav1.APIResource{Name: test.resource, ShortNames: test.short}
		if got := p.Watch(gr, ar); got != test.want {
			t.Errorf("%s got %t", gr, got)
		}
	}
}

func TestPredicateMatchesProjection(t *testing.T) {
	p, _ := NewPolicy(Rules{Profile: "quiet"})
	k := Key{
		Group: "apps", Resource: "deployments",
		Namespace: "n",
		Name:      "example",
	}
	old := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata":   map[string]any{"name": "example", "namespace": "n"},
			"spec":       map[string]any{"replicas": int64(1)},
		},
	}
	for _, tc := range []struct {
		field   []string
		value   any
		changed bool
	}{
		{[]string{"metadata", "annotations", "deployment.kubernetes.io/revision"},
			"42", false},
		{[]string{"metadata", "annotations", "example.org/setting"}, "42", true},
		{[]string{"metadata", "labels", "track"}, "blue", true},
		{[]string{"metadata", "resourceVersion"}, "44", false},
		{[]string{"spec", "replicas"}, int64(9007199254740993), true},
		{[]string{"status", "replicas"}, int64(1), false},
	} {
		next := old.DeepCopy()
		if err := unstructured.SetNestedField(
			next.Object,
			tc.value,
			tc.field...); err != nil {
			t.Fatal(err)
		}
		if got := p.Changed(k, old, next); got != tc.changed ||
			got == reflect.DeepEqual(Project(old), Project(next)) {
			t.Fatalf("projection mismatch for %s", tc.field)
		}
	}
}

func TestNoiseAllocationBudget(t *testing.T) {
	p, _ := NewPolicy(Rules{Profile: "quiet", IgnoreOwned: true})
	base := &unstructured.Unstructured{
		Object: map[string]any{
			"kind":     "ConfigMap",
			"metadata": map[string]any{"name": "sample", "resourceVersion": "1"},
			"data":     map[string]any{"config": "value"},
		},
	}
	next := base.DeepCopy()
	next.SetResourceVersion("2")
	next.Object["status"] = map[string]any{"ready": true}
	key := Key{Resource: "configmaps", Name: "sample"}
	if n := testing.AllocsPerRun(100, func() {
		if p.Changed(key, base, next) {
			t.Fatal("noise enqueued")
		}
	}); n > 0 {
		t.Errorf("status-only update allocated %.0f times", n)
	}
}

func TestHelmConfigMapScope(t *testing.T) {
	p, _ := NewPolicy(Rules{Profile: "quiet", ExcludeHelmReleases: true})
	k := Key{
		Resource:  "configmaps",
		Namespace: "n",
		Name:      "sh.helm.release.v1.archive.v1",
	}
	o := &unstructured.Unstructured{
		Object: map[string]any{
			"kind":     "ConfigMap",
			"metadata": map[string]any{"labels": map[string]any{"owner": "helm"}},
		},
	}
	if p.Includes(k, o) {
		t.Fatal("retained Helm release data")
	}
	k.Name = "application-settings"
	if !p.Includes(k, o) {
		t.Fatal("excluded unrelated Helm-managed configuration")
	}
}

func TestQuietKindsAndOverrides(t *testing.T) {
	quiet, _ := NewPolicy(Rules{Profile: "quiet"})
	for _, name := range DefaultExclusions() {
		gr := schema.ParseGroupResource(name)
		ar := metav1.APIResource{Name: gr.Resource}
		if quiet.Watch(gr, ar) {
			t.Errorf("opened a watch for %s", name)
		}
		p, _ := NewPolicy(Rules{Profile: "quiet", IncludeKinds: []string{name}})
		if !p.Watch(gr, ar) {
			t.Errorf("could not opt in to %s", name)
		}
		p.ExcludeKinds = []string{name}
		if p.Watch(gr, ar) {
			t.Errorf("explicit exclusion ignored for %s", name)
		}
		custom := schema.GroupResource{Group: "custom.io", Resource: gr.Resource}
		if !quiet.Watch(custom, ar) {
			t.Errorf("excluded custom resource named %s", gr.Resource)
		}
	}
}

func TestControllerAnnotations(t *testing.T) {
	p, _ := NewPolicy(Rules{Profile: "quiet"})
	for _, tc := range []struct {
		apiVersion, kind, key string
		keep                  bool
	}{
		{"v1", "ConfigMap", "control-plane.alpha.kubernetes.io/leader", false},
		{"v1", "Endpoints", "endpoints.kubernetes.io/last-change-trigger-time", false},
		{"discovery.k8s.io/v1", "EndpointSlice",
			"endpoints.kubernetes.io/last-change-trigger-time", false},
		{"v1", "PersistentVolumeClaim", "pv.kubernetes.io/bind-completed", false},
		{"v1", "PersistentVolume", "pv.kubernetes.io/bound-by-controller", false},
		{"apps/v1", "ReplicaSet", "deployment.kubernetes.io/desired-replicas", false},
		{"example.io/v1", "ConfigMap", "control-plane.alpha.kubernetes.io/leader", true},
		{"v1", "PersistentVolumeClaim", "volume.kubernetes.io/selected-node", true},
		{"apps/v1", "Deployment", "kubernetes.io/change-cause", true},
	} {
		t.Run(tc.kind+"/"+tc.key, func(t *testing.T) {
			old := &unstructured.Unstructured{}
			old.SetAPIVersion(tc.apiVersion)
			old.SetKind(tc.kind)
			old.SetName("example")
			obj := old.DeepCopy()
			obj.SetAnnotations(map[string]string{tc.key: "value"})
			changed := p.Changed(Key{Name: "example"}, old, obj)
			projected := &unstructured.Unstructured{Object: Project(obj)}
			_, kept := projected.GetAnnotations()[tc.key]
			if changed != tc.keep || kept != tc.keep {
				t.Fatalf("changed=%t kept=%t want=%t", changed, kept, tc.keep)
			}
		})
	}
}

func TestDeclarativeMetadata(t *testing.T) {
	o := &unstructured.Unstructured{}
	o.SetName("sample")
	o.SetGenerateName("sample-")
	o.SetFinalizers([]string{"example.org/finalizer"})
	o.SetOwnerReferences([]metav1.OwnerReference{{Name: "parent", UID: "original"}})
	err := unstructured.SetNestedField(o.Object, "legacy", "metadata", "clusterName")
	if err != nil {
		t.Fatal(err)
	}
	saved := &unstructured.Unstructured{Object: Project(o)}
	if _, exists := objectMap(saved.Object["metadata"])["clusterName"]; exists {
		t.Fatal("retained historical server metadata")
	}
	if saved.GetGenerateName() != "sample-" || len(saved.GetFinalizers()) != 1 ||
		saved.GetOwnerReferences()[0].UID != "original" {
		t.Fatal("lost declarative metadata")
	}
}

func TestScopeTracksEffectiveSelection(t *testing.T) {
	a := Rules{Profile: "quiet", OnlyKinds: []string{"Pod", "ConfigMap", "Pod"},
		ExcludeObjects: []string{"ClusterRole:system:Reader"}}
	b := Rules{Profile: "quiet", OnlyKinds: []string{"configmap", "POD"},
		ExcludeObjects: []string{"clusterrole:system:Reader"}}
	first, _ := NewPolicy(a)
	second, _ := NewPolicy(b)
	if first.Scope("ns", "app=web") != second.Scope("ns", "app=web") {
		t.Fatal("filter order, case or duplicates changed the archive identity")
	}
	b.ExcludeObjects = []string{"clusterrole:system:reader"}
	third, _ := NewPolicy(b)
	if first.Scope("ns", "app=web") == third.Scope("ns", "app=web") {
		t.Fatal("case-sensitive resource name was lost")
	}
}
