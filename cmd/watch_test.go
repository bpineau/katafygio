package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Serve the list/watch protocol to exercise the CLI and membership changes without envtest.
func TestWatchStream(t *testing.T) {
	configMap := func() *unstructured.Unstructured {
		o := &unstructured.Unstructured{}
		o.SetAPIVersion("v1")
		o.SetKind("ConfigMap")
		return o
	}
	o := configMap()
	o.SetNamespace("demo")
	o.SetName("settings")
	o.SetResourceVersion("1")
	o.Object["spec"] = map[string]any{"value": "original"}
	events := make(chan map[string]any, 5)
	watch := func(w http.ResponseWriter, req *http.Request) {
		enc := json.NewEncoder(w)
		send := func(event map[string]any) bool {
			if err := enc.Encode(event); err != nil {
				return false
			}
			w.(http.Flusher).Flush()
			return true
		}
		if req.URL.Query().Get("sendInitialEvents") == "true" {
			if !send(map[string]any{"type": "ADDED", "object": o}) {
				return
			}
			b := configMap()
			b.SetResourceVersion("1")
			b.SetAnnotations(map[string]string{"k8s.io/initial-events-end": "true"})
			if !send(map[string]any{"type": "BOOKMARK", "object": b}) {
				return
			}
		}
		w.(http.Flusher).Flush()
		for {
			select {
			case <-req.Context().Done():
				return
			case event := <-events:
				if !send(event) {
					return
				}
			}
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var result any
		switch req.URL.Path {
		case "/api":
			result = metav1.APIVersions{Versions: []string{"v1"}}
		case "/apis":
			result = metav1.APIGroupList{}
		case "/api/v1/namespaces/demo":
			result = map[string]any{"apiVersion": "v1", "kind": "Namespace",
				"metadata": map[string]string{"uid": "fixture"}}
		case "/api/v1":
			result = metav1.APIResourceList{GroupVersion: "v1",
				APIResources: []metav1.APIResource{
					{Name: "configmaps", Namespaced: true, Kind: "ConfigMap",
						Verbs: metav1.Verbs{"get", "list", "watch"}},
				}}
		case "/api/v1/namespaces/demo/configmaps":
			if req.URL.Query().Get("watch") == "true" {
				watch(w, req)
				return
			}
			result = map[string]any{"apiVersion": "v1", "kind": "ConfigMapList",
				"metadata": map[string]string{"resourceVersion": "1"},
				"items":    []any{o}}
		default:
			http.NotFound(w, req)
			return
		}
		if err := json.NewEncoder(w).Encode(result); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	path := filepath.Join(dir, "namespaces", "demo", "core", "configmaps", "settings.yaml")
	ctx, stop := context.WithCancel(t.Context())
	command := New()
	command.SetArgs([]string{"--config", os.DevNull, "--kubeconfig", fixtureConfig(t, srv.URL),
		"--namespace", "demo", "--no-git", "--local-dir", dir})
	done := make(chan error, 1)
	go func() { done <- command.ExecuteContext(ctx) }()
	t.Cleanup(func() {
		stop()
		if runErr := <-done; runErr != nil {
			t.Error(runErr)
		}
	})
	await := func(check func() bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if check() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("watch did not converge")
	}
	contains := func(value string) bool {
		data, err := os.ReadFile(path)
		return err == nil && bytes.Contains(data, []byte(value))
	}
	missing := func() bool {
		_, err := os.Stat(path)
		return os.IsNotExist(err)
	}
	await(func() bool { return contains("original") })
	owned := o.DeepCopy()
	owned.SetOwnerReferences([]metav1.OwnerReference{{Name: "deployment"}})
	owned.SetResourceVersion("2")
	events <- map[string]any{"type": "MODIFIED", "object": owned}
	await(missing)
	next := o.DeepCopy()
	next.SetResourceVersion("3")
	next.Object["spec"] = map[string]any{"value": "orphaned"}
	events <- map[string]any{"type": "MODIFIED", "object": next}
	await(func() bool { return contains("orphaned") })
	events <- map[string]any{"type": "DELETED", "object": next}
	await(missing)
}
