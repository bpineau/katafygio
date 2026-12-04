package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	informers "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	runtimecontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/bpineau/katafygio/internal/archive"
)

type watched struct {
	resource
	informer cache.Informer
	handler  informers.ResourceEventHandlerRegistration
}

type watcher struct {
	pending pending
	*Cluster
	cache  cache.Cache
	sink   archive.Sink
	mu     sync.RWMutex
	active map[schema.GroupResource]watched
	ready  atomic.Bool
}

type queue = workqueue.TypedRateLimitingInterface[archive.Key]

var errSyncing = errors.New("initial list still in progress")

// Drop status and field ownership before objects enter the cache.
func (c *Cluster) stripVolatile(raw any) (any, error) {
	if obj, ok := raw.(*unstructured.Unstructured); ok {
		if c.Policy.IgnoreOwned && archive.HasOwner(obj) {
			// An orphaned dependent can become eligible again.
			obj.Object = map[string]any{
				"kind":       obj.GetKind(),
				"apiVersion": obj.GetAPIVersion(),
				"metadata":   obj.Object["metadata"],
			}
		}
		delete(obj.Object, "status")
		unstructured.RemoveNestedField(obj.Object, "metadata", "managedFields")
	}
	return raw, nil
}

// Run watches the selected resources until the context is canceled.
func (c *Cluster) Run(
	ctx context.Context,
	cfg *rest.Config,
	sink archive.Sink,
	port int,
	publish manager.Runnable,
) error {
	selector, err := labels.Parse(c.Selector)
	if err != nil {
		return err
	}
	opts := cache.Options{
		DefaultLabelSelector:        selector,
		ReaderFailOnMissingInformer: true,
		DefaultTransform:            c.stripVolatile,
	}
	if c.Namespace != "" {
		opts.DefaultNamespaces = map[string]cache.Config{c.Namespace: {}}
	}
	w := &watcher{
		pending: pending{keys: map[archive.Key]uint64{}},
		Cluster: c,
		sink:    sink,
		active:  map[schema.GroupResource]watched{},
	}
	alive := http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintln(rw, "ok")
	})
	ready := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if !w.ready.Load() {
			http.Error(rw, "waiting for cache sync", http.StatusServiceUnavailable)
			return
		}
		alive.ServeHTTP(rw, r)
	})
	addr := "0"
	if port != 0 {
		addr = ":" + strconv.Itoa(port)
	}
	probes := map[string]http.Handler{"/health": alive, "/healthz": alive, "/readyz": ready}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Cache: opts, Metrics: server.Options{BindAddress: addr, ExtraHandlers: probes},
	})
	if err != nil {
		return err
	}
	w.cache = mgr.GetCache()
	control := runtimecontroller.TypedOptions[archive.Key]{
		Reconciler:              reconcile.TypedFunc[archive.Key](w.reconcile),
		MaxConcurrentReconciles: 4,
	}
	ctl, err := runtimecontroller.NewTyped("archive", mgr, control)
	if err != nil {
		return err
	}
	// The typed source supplies the queue. The manager owns the watches.
	queues := make(chan queue, 1)
	connect := func(_ context.Context, q queue) error {
		queues <- q
		return nil
	}
	if err = ctl.Watch(source.TypedFunc[archive.Key](connect)); err != nil {
		return err
	}
	err = mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return nil
		case q := <-queues:
			return w.run(ctx, q)
		}
	}))
	if err != nil {
		return err
	}
	if publish != nil {
		if err = mgr.Add(publish); err != nil {
			return err
		}
	}
	runCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	done := make(chan error, 1)
	go func() { done <- mgr.Start(runCtx) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		drainCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		drainErr := w.pending.drain(drainCtx)
		stop()
		return errors.Join(drainErr, <-done)
	}
}

func (w *watcher) run(ctx context.Context, q queue) error {
	syncing := make(map[resource]bool)
	for {
		w.refresh(ctx, q, syncing)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(w.refreshEvery):
		}
	}
}

func (w *watcher) refresh(ctx context.Context, q queue, syncing map[resource]bool) {
	resources, discoveryErr := w.resources(ctx)
	if discoveryErr != nil && ctx.Err() == nil {
		slog.Warn("incomplete API discovery", "error", discoveryErr)
	}
	// A partial discovery response cannot prove that a previously served resource disappeared.
	w.mu.Lock()
	if discoveryErr == nil {
		for gr, old := range w.active {
			if _, ok := resources.selected[gr]; !ok {
				w.retire(ctx, old)
				delete(w.active, gr)
			}
		}
	}
	w.mu.Unlock()
	if discoveryErr == nil {
		for r := range syncing {
			if resources.selected[r.GroupResource()] != r {
				_ = w.cache.RemoveInformer(ctx, r.object())
				delete(syncing, r)
			}
		}
		if err := w.pruneExcluded(ctx, resources, w.sink); err != nil {
			discoveryErr = err
			slog.Error("prune excluded resources", "error", err)
		}
	}
	var group errgroup.Group
	group.SetLimit(4)
	for gr, r := range resources.selected {
		if ctx.Err() != nil {
			break
		}
		w.mu.RLock()
		current, ok := w.active[gr]
		w.mu.RUnlock()
		if ok && current.resource == r {
			continue
		}
		first := !syncing[r]
		syncing[r] = true
		group.Go(func() error {
			err := w.attach(ctx, q, r, first)
			if err != nil && !errors.Is(err, errSyncing) && ctx.Err() == nil {
				watchErrors.WithLabelValues(gr.String()).Inc()
				slog.Warn("watch unavailable",
					"resource", gr.String(), "error", err)
			}
			return err
		})
	}
	syncErr := group.Wait()
	ok := discoveryErr == nil && syncErr == nil
	w.ready.Store(ok)
	w.mu.RLock()
	for r := range syncing {
		if w.active[r.GroupResource()].resource == r {
			delete(syncing, r)
		}
	}
	activeWatches.Set(float64(len(w.active)))
	w.mu.RUnlock()
	if ok {
		lastSync.SetToCurrentTime()
	}
}

func (w *watcher) retire(ctx context.Context, old watched) {
	_ = old.informer.RemoveEventHandler(old.handler)
	_ = w.cache.RemoveInformer(ctx, old.object())
}

func (w *watcher) attach(ctx context.Context, q queue, r resource, first bool) error {
	timeout, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	obj := r.object()
	informer, err := w.cache.GetInformer(timeout, obj, cache.BlockUntilSynced(false))
	if err != nil {
		return err
	}
	// Give new informers a chance to sync now. Later passes only check their progress.
	if !informer.HasSynced() && (!first ||
		!informers.WaitForCacheSync(timeout.Done(), informer.HasSynced)) {
		return errSyncing
	}
	owned, err := w.sink.Owned(timeout, r.GroupResource())
	if err != nil {
		return err
	}
	// Keep replayed adds from reconciling against the previous version.
	w.mu.Lock()
	handler, err := informer.AddEventHandler(w.events(r, q))
	if err == nil {
		if old, ok := w.active[r.GroupResource()]; ok {
			w.retire(ctx, old)
		}
		w.active[r.GroupResource()] = watched{r, informer, handler}
	}
	w.mu.Unlock()
	if err != nil {
		_ = w.cache.RemoveInformer(ctx, obj)
		return err
	}
	// Replay managed keys after the initial list to reconcile offline deletions.
	for _, k := range owned {
		w.pending.add(q, k)
	}
	return nil
}

func (w *watcher) events(r resource, q queue) informers.ResourceEventHandlerFuncs {
	enqueue := func(raw any) {
		o, ok := raw.(*unstructured.Unstructured)
		if !ok {
			return
		}
		k := r.key(o)
		if w.Policy.Includes(k, o) {
			w.pending.add(q, k)
		}
	}
	return informers.ResourceEventHandlerFuncs{
		AddFunc: enqueue,
		UpdateFunc: func(a, b any) {
			old := a.(*unstructured.Unstructured)
			next := b.(*unstructured.Unstructured)
			k := r.key(next)
			if w.Policy.Changed(k, old, next) {
				w.pending.add(q, k)
			}
		},
		DeleteFunc: func(raw any) {
			if tomb, ok := raw.(informers.DeletedFinalStateUnknown); ok {
				ns, name, keyErr := informers.SplitMetaNamespaceKey(tomb.Key)
				if keyErr == nil {
					k := archive.Key{
						GroupResource: r.GroupResource(),
						Namespace:     ns, Name: name,
					}
					w.pending.add(q, k)
				}
				return
			}
			enqueue(raw)
		},
	}
}

func (w *watcher) reconcile(ctx context.Context, k archive.Key) (reconcile.Result, error) {
	revision := w.pending.current(k)
	err := w.persist(ctx, k)
	if err == nil {
		w.pending.complete(k, revision)
	}
	return reconcile.Result{}, err
}

func (w *watcher) persist(ctx context.Context, k archive.Key) error {
	w.mu.RLock()
	defer w.mu.RUnlock()
	r, ok := w.active[k.GroupResource]
	if !ok {
		return nil
	}
	obj := r.object()
	err := w.cache.Get(ctx, client.ObjectKey{Namespace: k.Namespace, Name: k.Name}, obj)
	if apierrors.IsNotFound(err) {
		return w.sink.Delete(ctx, k)
	}
	if err != nil {
		return err
	}
	if !w.Policy.Includes(k, obj) {
		return w.sink.Delete(ctx, k)
	}
	return w.sink.Upsert(ctx, k, archive.Project(obj))
}
