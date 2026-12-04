// Package controller attaches resource informers to a single level-based archive controller.
package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/samber/lo"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/bpineau/katafygio/internal/archive"
)

// Cluster discovers and reads the selected resources of one Kubernetes cluster.
type Cluster struct {
	Preview             bool
	refreshEvery        time.Duration
	discovery           *discovery.DiscoveryClient
	dynamic             dynamic.Interface
	Policy              *archive.Policy
	Namespace, Selector string
}

// New creates clients for discovery, watch registration and one-time snapshots.
func New(cfg *rest.Config, p *archive.Policy, namespace, selector string) (*Cluster, error) {
	d, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, err
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &Cluster{
		discovery:    d,
		dynamic:      client,
		Policy:       p,
		Namespace:    namespace,
		Selector:     selector,
		refreshEvery: 30 * time.Second,
	}, nil
}

type resource struct {
	schema.GroupVersionResource
	Kind string
}

func (r resource) object() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(r.GroupVersion().WithKind(r.Kind))
	return obj
}

func (r resource) key(obj *unstructured.Unstructured) archive.Key {
	return archive.Key{
		GroupResource: r.GroupResource(),
		Namespace:     obj.GetNamespace(),
		Name:          obj.GetName(),
	}
}

type catalog struct {
	selected map[schema.GroupResource]resource
	excluded []schema.GroupResource
}

func (c *Cluster) resources(ctx context.Context) (catalog, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	groups, err := c.discovery.ServerPreferredResourcesWithContext(ctx)
	failed, _ := discovery.GroupDiscoveryFailedErrorGroups(err)
	unavailable := map[string]bool{}
	for gv := range failed {
		unavailable[gv.Group] = true
	}
	types := catalog{selected: map[schema.GroupResource]resource{}}
	for _, group := range groups {
		gv, e := schema.ParseGroupVersion(group.GroupVersion)
		if e != nil {
			return types, e
		}
		if unavailable[gv.Group] {
			continue
		}
		for _, ar := range group.APIResources {
			if strings.Contains(ar.Name, "/") ||
				(!ar.Namespaced && c.Namespace != "") ||
				!slices.Contains(ar.Verbs, "list") ||
				!slices.Contains(ar.Verbs, "watch") {
				continue
			}
			r := resource{gv.WithResource(ar.Name), ar.Kind}
			if c.Policy.Watch(r.GroupResource(), ar) {
				types.selected[r.GroupResource()] = r
			} else {
				types.excluded = append(types.excluded, r.GroupResource())
			}
		}
	}
	return types, err
}

// An explicit exclusion may retire managed data without listing that type.
// A type absent from discovery is never an exclusion or evidence of deletion.
func (c *Cluster) pruneExcluded(ctx context.Context, types catalog, sink archive.Sink) error {
	for _, gr := range types.excluded {
		if c.Preview {
			slog.Info("resource excluded by policy", "resource", gr.String())
		}
		keys, err := sink.Owned(ctx, gr)
		if err != nil {
			return err
		}
		for _, k := range keys {
			if err := sink.Delete(ctx, k); err != nil {
				return err
			}
		}
	}
	return nil
}

// Identity returns the primary source UID and, when readable, a second UID for the same namespace.
func (c *Cluster) Identity(ctx context.Context) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	uid := func(client dynamic.ResourceInterface, name string) (string, error) {
		obj, err := client.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return "", fmt.Errorf("read source identity: %w", err)
		}
		if obj.GetUID() == "" {
			return "", errors.New("source identity has no UID")
		}
		return string(obj.GetUID()), nil
	}
	core := schema.GroupVersion{Version: "v1"}
	namespaces := c.dynamic.Resource(core.WithResource("namespaces"))
	ns, err := uid(namespaces, lo.CoalesceOrEmpty(c.Namespace, "kube-system"))
	if c.Namespace == "" || (err != nil && !apierrors.IsForbidden(err)) {
		return ns, "", err
	}
	configMaps := c.dynamic.Resource(core.WithResource("configmaps")).Namespace(c.Namespace)
	ca, caErr := uid(configMaps, "kube-root-ca.crt")
	if ns == "" {
		return ca, "", caErr
	}
	// The namespace already proves the source if its ConfigMap is unavailable.
	return ns, ca, nil
}

// Dump prunes only after observing every page of the selected resource successfully.
func (c *Cluster) Dump(ctx context.Context, sink archive.Sink) error {
	resources, err := c.resources(ctx)
	errs := []error{err}
	if err == nil {
		errs = append(errs, c.pruneExcluded(ctx, resources, sink))
	}
	for _, r := range resources.selected {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if e := c.dumpResource(ctx, r, sink); e != nil {
			errs = append(errs, fmt.Errorf("%s: %w", r.GroupResource(), e))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if dest, ok := sink.(interface{ Flush(context.Context) error }); ok {
		return dest.Flush(ctx)
	}
	return nil
}

func (c *Cluster) dumpResource(ctx context.Context, r resource, sink archive.Sink) error {
	owned, err := sink.Owned(ctx, r.GroupResource())
	if err != nil {
		return err
	}
	missing := lo.SliceToMap(owned, func(k archive.Key) (archive.Key, bool) { return k, true })
	counts := map[string]int{}
	opts := metav1.ListOptions{Limit: 500, LabelSelector: c.Selector}
	for {
		pageCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		page, err := c.dynamic.Resource(r.GroupVersionResource).
			Namespace(c.Namespace).
			List(pageCtx, opts)
		cancel()
		if err != nil {
			return err
		}
		for i := range page.Items {
			obj := &page.Items[i]
			key := r.key(obj)
			if reason := c.Policy.SkipReason(key, obj); reason != "" {
				if c.Preview {
					counts[reason]++
				}
				continue
			}
			if err = sink.Upsert(ctx, key, archive.Project(obj)); err != nil {
				return err
			}
			if c.Preview {
				counts["included"]++
			}
			delete(missing, key)
		}
		opts.Continue = page.GetContinue()
		if opts.Continue == "" {
			break
		}
	}
	if c.Preview {
		slog.Info("selection", "resource", r.GroupResource().String(), "objects", counts)
	}
	for key := range missing {
		if err := sink.Delete(ctx, key); err != nil {
			return err
		}
	}
	return nil
}
