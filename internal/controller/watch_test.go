package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/bpineau/katafygio/internal/archive"
)

type memory struct {
	sync.Mutex
	docs   map[archive.Key]archive.Document
	writes int
}

func (m *memory) Upsert(_ context.Context, k archive.Key, d archive.Document) error {
	m.Lock()
	defer m.Unlock()
	m.docs[k] = d
	m.writes++
	return nil
}

func (m *memory) Delete(_ context.Context, k archive.Key) error {
	m.Lock()
	defer m.Unlock()
	delete(m.docs, k)
	return nil
}

func (m *memory) Owned(_ context.Context, gr schema.GroupResource) ([]archive.Key, error) {
	m.Lock()
	defer m.Unlock()
	var keys []archive.Key
	for k := range m.docs {
		if k.GroupResource == gr {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

func (m *memory) value(k archive.Key) any {
	m.Lock()
	defer m.Unlock()
	val, _, _ := unstructured.NestedFieldNoCopy(m.docs[k], "spec", "value")
	return val
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func eventually(t *testing.T, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("condition did not converge")
}

type buffered struct {
	*memory
	flushing  chan struct{}
	delivered chan error
}

func (b *buffered) Flush(ctx context.Context) error {
	close(b.flushing)
	select {
	case err := <-b.delivered:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestDynamicWatch(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("requires envtest API server and etcd")
	}
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if stopErr := env.Stop(); stopErr != nil {
			t.Error(stopErr)
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	cfg.QPS = 100
	cfg.Burst = 100
	api, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	const slowGroup = "a.example.org"
	const slowPath = "/apis/" + slowGroup + "/v1/widgets"
	var liveGets, slowLists atomic.Int64
	slowListDone := make(chan struct{})
	observed := rest.CopyConfig(cfg)
	observed.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet && r.URL.Path == slowPath &&
				(r.URL.Query().Get("watch") != "true" ||
					r.URL.Query().Get("sendInitialEvents") == "true") &&
				slowLists.Add(1) == 1 {
				defer close(slowListDone)
				select {
				case <-time.After(45 * time.Second):
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			}
			if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/widgets/example") {
				liveGets.Add(1)
			}
			return rt.RoundTrip(r)
		})
	})
	p, _ := archive.NewPolicy(
		archive.Rules{Profile: "quiet", IgnoreOwned: true, OnlyKinds: []string{"widgets"}},
	)
	cluster, err := New(observed, p, "", "")
	if err != nil {
		t.Fatal(err)
	}
	cluster.refreshEvery = 200 * time.Millisecond
	sink := &memory{docs: map[archive.Key]archive.Document{}}
	done := make(chan error, 1)
	go func() { done <- cluster.Run(ctx, observed, sink, 0, nil) }()
	t.Cleanup(func() {
		cancel()
		select {
		case runErr := <-done:
			if runErr != nil {
				t.Error(runErr)
			}
		case <-time.After(10 * time.Second):
			t.Error("manager did not stop")
		}
	})
	crds := api.Resource(
		schema.GroupVersionResource{
			Group:    "apiextensions.k8s.io",
			Version:  "v1",
			Resource: "customresourcedefinitions",
		})
	version := func(name string, storage bool) any {
		return map[string]any{
			"name":    name,
			"served":  true,
			"storage": storage,
			"schema": map[string]any{
				"openAPIV3Schema": map[string]any{
					"type":                                 "object",
					"x-kubernetes-preserve-unknown-fields": true,
				},
			},
		}
	}
	for _, group := range []string{slowGroup, "b.example.org"} {
		crd := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "apiextensions.k8s.io/v1",
				"kind":       "CustomResourceDefinition",
				"metadata":   map[string]any{"name": "widgets." + group},
				"spec": map[string]any{
					"group": group,
					"scope": "Namespaced",
					"names": map[string]any{
						"kind":   "Widget",
						"plural": "widgets",
					},
					"versions": []any{version("v1", true)},
				},
			},
		}
		if _, err = crds.Create(ctx, crd, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		widgets := schema.GroupResource{Group: group, Resource: "widgets"}
		r := api.Resource(widgets.WithVersion("v1")).Namespace("default")
		obj := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": group + "/v1",
				"kind":       "Widget",
				"metadata":   map[string]any{"name": "example"},
				"spec":       map[string]any{"value": group},
			},
		}
		eventually(t, func() bool {
			_, createErr := r.Create(ctx, obj, metav1.CreateOptions{})
			return createErr == nil
		})
		if group == slowGroup {
			eventually(t, func() bool { return slowLists.Load() > 0 })
			continue
		}
		k := archive.Key{
			Group: group, Resource: "widgets",
			Namespace: "default",
			Name:      "example",
		}
		eventually(t, func() bool { return sink.value(k) == group })
	}
	gr := schema.GroupResource{Group: slowGroup, Resource: "widgets"}
	key := archive.Key{GroupResource: gr, Namespace: "default", Name: "example"}
	select {
	case <-slowListDone:
		t.Fatal("second type was not archived during the slow initial list")
	default:
	}
	<-slowListDone
	eventually(t, func() bool { return sink.value(key) == slowGroup })
	if n := slowLists.Load(); n != 1 {
		t.Fatalf("slow initial list started %d times, want 1", n)
	}
	crd, err := crds.Get(ctx, "widgets."+gr.Group, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err = unstructured.SetNestedSlice(
		crd.Object,
		[]any{version("v1", true), version("v2", false)},
		"spec",
		"versions",
	); err != nil {
		t.Fatal(err)
	}
	if _, err = crds.Update(ctx, crd, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		sink.Lock()
		defer sink.Unlock()
		return sink.docs[key]["apiVersion"] == gr.Group+"/v2"
	})
	r := api.Resource(gr.WithVersion("v2")).Namespace("default")
	obj, err := r.Get(ctx, key.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if err = unstructured.SetNestedField(
			obj.Object,
			fmt.Sprint(i),
			"spec",
			"value",
		); err != nil {
			t.Fatal(err)
		}
		obj, err = r.Update(ctx, obj, metav1.UpdateOptions{})
		if err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, func() bool { return sink.value(key) == "4" })
	if err = r.Delete(ctx, key.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return sink.value(key) == nil })
	if liveGets.Load() != 0 {
		t.Fatalf("watch generated %d per-object GETs", liveGets.Load())
	}
	dest := &buffered{
		&memory{docs: map[archive.Key]archive.Document{}},
		make(chan struct{}),
		make(chan error, 1),
	}
	result := make(chan error, 1)
	go func() { result <- cluster.Dump(ctx, dest) }()
	select {
	case <-dest.flushing:
	case <-time.After(5 * time.Second):
		t.Fatal("dump never reached output barrier")
	}
	select {
	case early := <-result:
		t.Log(early)
		t.Fatal("dump returned before delivery")
	default:
	}
	failed := errors.New("destination offline")
	dest.delivered <- failed
	if err := <-result; !errors.Is(err, failed) {
		t.Fatal("delivery error lost", err)
	}
}

func TestDrainWaitsForLatestAcceptedRevision(t *testing.T) {
	p := pending{keys: map[archive.Key]uint64{}}
	q := workqueue.NewTypedRateLimitingQueue(
		workqueue.DefaultTypedControllerRateLimiter[archive.Key](),
	)
	defer q.ShutDown()
	key := archive.Key{Name: "accepted"}
	p.add(q, key)
	first := p.current(key)
	p.add(q, key)
	latest := p.current(key)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.drain(ctx) }()
	eventually(t, func() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.draining })
	p.add(q, archive.Key{Name: "late"})
	p.complete(key, first)
	select {
	case early := <-done:
		t.Log(early)
		t.Fatal("drain completed before latest revision")
	default:
	}
	p.complete(key, latest)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestDeleteTombstone(t *testing.T) {
	r := resource{Kind: "Widget"}
	r.Group, r.Resource = "example.org", "widgets"
	limiter := workqueue.DefaultTypedControllerRateLimiter[archive.Key]()
	q := workqueue.NewTypedRateLimitingQueue(limiter)
	defer q.ShutDown()
	w := &watcher{pending: pending{keys: map[archive.Key]uint64{}}}
	handler := w.events(r, q)
	handler.OnDelete(toolscache.DeletedFinalStateUnknown{Key: "not/a/key"})
	handler.OnDelete(struct{}{})
	if q.Len() != 0 {
		t.Fatal("invalid tombstone entered the queue")
	}
	handler.OnDelete(toolscache.DeletedFinalStateUnknown{Key: "ns/deleted"})
	key, _ := q.Get()
	q.Done(key)
	want := archive.Key{GroupResource: r.GroupResource(), Namespace: "ns", Name: "deleted"}
	if key != want {
		t.Fatal(key)
	}
}
