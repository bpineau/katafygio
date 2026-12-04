// Package archive defines resource selection and the storage-independent document contract.
package archive

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/samber/lo"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Key identifies a resource independently of the API version used to read it.
type Key struct {
	schema.GroupResource
	Namespace string
	Name      string
}

func (k Key) String() string {
	return strings.Join(
		lo.Compact([]string{k.GroupResource.String(), k.Namespace, k.Name}),
		"/",
	)
}

// Document is a read-only projection. Retained values may share storage with the informer cache.
type Document = map[string]any

// Sink persists the latest state of each key. Writes and deletes must be safe to repeat.
type Sink interface {
	Upsert(context.Context, Key, Document) error
	Delete(context.Context, Key) error
	Owned(context.Context, schema.GroupResource) ([]Key, error)
}

// Rules describes operator-selected resource and object filters.
type Rules struct {
	Profile string

	IgnoreOwned         bool
	IncludeSecrets      bool
	ExcludeHelmReleases bool

	OnlyKinds         []string
	IncludeKinds      []string
	ExcludeKinds      []string
	ExcludeObjects    []string
	ExcludeNamespaces []string
}

// Policy contains validated selection rules shared by watches and one-shot lists.
type Policy struct {
	Rules
	namespaces []*regexp.Regexp
	names      map[string]bool
}

// NewPolicy compiles the filters shared by watch and dump modes.
func NewPolicy(r Rules) (*Policy, error) {
	if r.Profile != "quiet" && r.Profile != "legacy" {
		return nil, fmt.Errorf("unknown archive profile %q", r.Profile)
	}
	p := &Policy{Rules: r, names: map[string]bool{}}
	for _, expr := range r.ExcludeNamespaces {
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, err
		}
		p.namespaces = append(p.namespaces, re)
	}
	for _, name := range r.ExcludeObjects {
		kind, path, ok := strings.Cut(name, ":")
		if !ok || kind == "" || path == "" {
			return nil, fmt.Errorf("invalid kind:path exclusion %q", name)
		}
		p.names[strings.ToLower(kind)+":"+path] = true
	}
	return p, nil
}

// Scope identifies the selection independently of filter order or spelling of kind names.
func (p *Policy) Scope(namespace, selector string) string {
	sorted := func(values []string, fold bool) []string {
		out := make([]string, len(values))
		for i, value := range values {
			if fold {
				value = strings.ToLower(value)
			}
			out[i] = value
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	rules := p.Rules
	rules.IncludeKinds = sorted(rules.IncludeKinds, true)
	rules.ExcludeKinds = sorted(rules.ExcludeKinds, true)
	rules.OnlyKinds = sorted(rules.OnlyKinds, true)
	rules.ExcludeObjects = slices.Sorted(maps.Keys(p.names))
	rules.ExcludeNamespaces = sorted(rules.ExcludeNamespaces, false)
	var defaults []string
	if rules.Profile == "quiet" {
		defaults = sorted(quietKinds, false)
	}
	scope, _ := json.Marshal(struct {
		Rules
		Namespace, Selector string
		Defaults            []string
	}{rules, namespace, selector, defaults})
	return fmt.Sprintf("%x", sha256.Sum256(scope))
}

// Watch reports whether to list and watch a discovered resource.
func (p *Policy) Watch(gr schema.GroupResource, ar metav1.APIResource) bool {
	aliases := []string{gr.String(), ar.Name, ar.Kind, ar.SingularName}
	aliases = append(aliases, ar.ShortNames...)
	matches := func(rule string) bool {
		return slices.ContainsFunc(
			aliases,
			func(s string) bool { return strings.EqualFold(s, rule) },
		)
	}
	if len(p.OnlyKinds) > 0 && !slices.ContainsFunc(p.OnlyKinds, matches) {
		return false
	}
	if gr.Group == "" && gr.Resource == "secrets" && !p.IncludeSecrets {
		return false
	}
	if slices.ContainsFunc(p.ExcludeKinds, matches) {
		return false
	}
	if p.Profile == "legacy" || slices.ContainsFunc(p.IncludeKinds, matches) {
		return true
	}
	return !slices.Contains(quietKinds, gr.String())
}

// Match fully qualified resources so a CRD with the same plural remains eligible.
var quietKinds = []string{
	"events", "events.events.k8s.io",
	"leases.coordination.k8s.io", "leasecandidates.coordination.k8s.io",
	"endpoints", "endpointslices.discovery.k8s.io",
	"replicasets.apps", "controllerrevisions.apps",
	"volumeattachments.storage.k8s.io", "csistoragecapacities.storage.k8s.io",
	"resourceslices.resource.k8s.io", "pods.metrics.k8s.io", "nodes.metrics.k8s.io",
}

// DefaultExclusions returns the resource names omitted by the quiet profile.
func DefaultExclusions() []string { return slices.Clone(quietKinds) }

// HasOwner reports whether an object belongs to another Kubernetes object.
func HasOwner(obj *unstructured.Unstructured) bool {
	refs, _, _ := unstructured.NestedFieldNoCopy(obj.Object, "metadata", "ownerReferences")
	owners, _ := refs.([]any)
	return len(owners) > 0
}

// SkipReason explains why an object is excluded. An empty reason means it is included.
func (p *Policy) SkipReason(k Key, obj *unstructured.Unstructured) string {
	if p.ExcludeHelmReleases && k.Group == "" && k.Resource == "configmaps" &&
		strings.HasPrefix(k.Name, "sh.helm.release.v1.") {
		owner, _, _ := unstructured.NestedString(obj.Object, "metadata", "labels", "owner")
		if owner == "helm" {
			return "Helm release"
		}
	}
	if p.IgnoreOwned && HasOwner(obj) {
		return "ownerReference"
	}
	if len(p.names) > 0 {
		name := strings.Join(lo.Compact([]string{k.Namespace, k.Name}), "/")
		if p.names[strings.ToLower(obj.GetKind())+":"+name] ||
			p.names[k.GroupResource.String()+":"+name] {
			return "excluded object"
		}
	}
	if k.Namespace != "" {
		for _, re := range p.namespaces {
			if re.MatchString(k.Namespace) {
				return "excluded namespace"
			}
		}
	}
	return ""
}

// Includes reports whether a discovered object belongs in the archive.
func (p *Policy) Includes(k Key, obj *unstructured.Unstructured) bool {
	return p.SkipReason(k, obj) == ""
}

// Changed compares membership and the archived fields of two versions of an object.
func (p *Policy) Changed(k Key, old, next *unstructured.Unstructured) bool {
	before, after := p.Includes(k, old), p.Includes(k, next)
	if before != after || !after {
		return before != after
	}
	if !equalFields(
		old.Object,
		next.Object,
		func(k string) bool { return k == "status" || k == "metadata" },
	) {
		return true
	}
	a := objectMap(old.Object["metadata"])
	b := objectMap(next.Object["metadata"])
	if !equalFields(a, b, func(k string) bool { return k == "annotations" || volatile(k) }) {
		return true
	}
	return !equalFields(
		objectMap(a["annotations"]),
		objectMap(b["annotations"]),
		ignoredAnnotation(next),
	)
}

func objectMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// Iterate the projected fields in place on the hot path. Building two disposable documents
// for every status update would allocate in proportion to event rate.
func equalFields(a, b map[string]any, skip func(string) bool) bool {
	n := 0
	for k, v := range a {
		if skip != nil && skip(k) {
			continue
		}
		other, ok := b[k]
		if !ok || !equalValue(v, other) {
			return false
		}
		n++
	}
	if skip == nil {
		return n == len(b)
	}
	for k := range b {
		if !skip(k) {
			n--
		}
	}
	return n == 0
}

func equalValue(a, b any) bool {
	switch v := a.(type) {
	case map[string]any:
		w, ok := b.(map[string]any)
		return ok && equalFields(v, w, nil)
	case []any:
		w, ok := b.([]any)
		return ok && slices.EqualFunc(v, w, equalValue)
	default:
		return a == b
	}
}

func volatile(key string) bool {
	switch key {
	case "selfLink", "uid", "resourceVersion", "generation", "managedFields",
		"creationTimestamp", "deletionTimestamp",
		"deletionGracePeriodSeconds", "clusterName":
		return true
	}
	return false
}

func ignoredAnnotation(obj *unstructured.Unstructured) func(string) bool {
	return func(key string) bool {
		switch key {
		case "kubectl.kubernetes.io/last-applied-configuration":
			return true
		case "control-plane.alpha.kubernetes.io/leader":
			return coreKind(obj, "ConfigMap", "Endpoints")
		case "endpoints.kubernetes.io/last-change-trigger-time":
			return coreKind(obj, "Endpoints") || obj.GetKind() == "EndpointSlice" &&
				obj.GroupVersionKind().Group == "discovery.k8s.io"
		case "deployment.kubernetes.io/revision",
			"deployment.kubernetes.io/revision-history",
			"deployment.kubernetes.io/desired-replicas",
			"deployment.kubernetes.io/max-replicas":
			return obj.GroupVersionKind().Group == "apps" &&
				(obj.GetKind() == "Deployment" || obj.GetKind() == "ReplicaSet")
		case "pv.kubernetes.io/bind-completed", "pv.kubernetes.io/bound-by-controller":
			return coreKind(obj, "PersistentVolume", "PersistentVolumeClaim")
		default:
			return false
		}
	}
}

func coreKind(obj *unstructured.Unstructured, kinds ...string) bool {
	return obj.GetAPIVersion() == "v1" && slices.Contains(kinds, obj.GetKind())
}

// Project returns a stable, read-only view of the declarative fields.
func Project(obj *unstructured.Unstructured) Document {
	doc := maps.Clone(obj.Object)
	delete(doc, "status")
	md := maps.Clone(objectMap(doc["metadata"]))
	maps.DeleteFunc(md, func(k string, _ any) bool { return volatile(k) })
	if annotations, ok := md["annotations"].(map[string]any); ok {
		a := maps.Clone(annotations)
		ignore := ignoredAnnotation(obj)
		maps.DeleteFunc(a, func(k string, _ any) bool { return ignore(k) })
		if len(a) == 0 {
			delete(md, "annotations")
		} else {
			md["annotations"] = a
		}
	}
	doc["metadata"] = md
	return doc
}
