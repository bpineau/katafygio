package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"

	"github.com/bpineau/katafygio/internal/archive"
)

func TestIncompleteListRetainsOwnedDocuments(t *testing.T) {
	gr := schema.GroupResource{Resource: "configmaps"}
	key := archive.Key{GroupResource: gr, Namespace: "default", Name: "saved"}
	r := resource{gr.WithVersion("v1"), "ConfigMap"}
	for _, status := range []int{http.StatusForbidden, http.StatusGone, http.StatusOK} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			handle := func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				page := map[string]any{
					"apiVersion": "v1", "kind": "ConfigMapList",
					"items": []any{},
				}
				if req.URL.Query().Get("continue") == "" {
					page["metadata"] = map[string]string{"continue": "next"}
				} else if status != http.StatusOK {
					w.WriteHeader(status)
					page = map[string]any{
						"apiVersion": "v1", "kind": "Status",
						"status": "Failure", "code": status,
					}
				}
				if err := json.NewEncoder(w).Encode(page); err != nil {
					t.Error(err)
				}
			}
			srv := httptest.NewServer(http.HandlerFunc(handle))
			defer srv.Close()
			p, _ := archive.NewPolicy(archive.Rules{Profile: "quiet"})
			c, err := New(&rest.Config{Host: srv.URL}, p, "default", "")
			if err != nil {
				t.Fatal(err)
			}
			m := &memory{
				docs: map[archive.Key]archive.Document{key: {"kind": "ConfigMap"}},
			}
			err = c.dumpResource(t.Context(), r, m)
			_, retained := m.docs[key]
			if retained != (status != http.StatusOK) || (err != nil) != retained {
				t.Fatalf("status %d retained %t error %v", status, retained, err)
			}
		})
	}
}

func TestIdentityFailureDoesNotSwitchSource(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var fallback atomic.Int32
			handle := func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/namespaces/demo" {
					http.Error(w, "identity unavailable", status)
					return
				}
				fallback.Add(1)
				w.Header().Set("Content-Type", "application/json")
				obj := map[string]any{
					"apiVersion": "v1", "kind": "ConfigMap",
					"metadata": map[string]string{"uid": "stable"},
				}
				if err := json.NewEncoder(w).Encode(obj); err != nil {
					t.Error(err)
				}
			}
			server := httptest.NewServer(http.HandlerFunc(handle))
			defer server.Close()
			c, err := New(&rest.Config{Host: server.URL}, nil, "demo", "")
			if err != nil {
				t.Fatal(err)
			}
			id, _, err := c.Identity(t.Context())
			if status == http.StatusForbidden {
				if err != nil || id != "stable" || fallback.Load() != 1 {
					t.Fatal(id, err, fallback.Load())
				}
			} else if err == nil || fallback.Load() != 0 {
				t.Fatal("transient error switched source identity", id, err)
			}
		})
	}
}
