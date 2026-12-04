package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"k8s.io/client-go/tools/clientcmd"
	api "k8s.io/client-go/tools/clientcmd/api"
)

// Exercise the CLI, API discovery and both production sinks as an operator would.
func TestDumpAndPreview(t *testing.T) {
	object := map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]string{"name": "settings", "namespace": "demo"},
		"data":     map[string]string{"color": "blue"},
	}
	resources := []map[string]any{
		{"name": "configmaps", "kind": "ConfigMap", "namespaced": true,
			"verbs": []string{"list", "watch"}},
		{"name": "events", "kind": "Event", "namespaced": true,
			"verbs": []string{"list", "watch"}},
	}
	const namespace = "/api/v1/namespaces/demo"
	const rootCA = namespace + "/configmaps/kube-root-ca.crt"
	responses := map[string]any{
		"/api":    map[string]any{"kind": "APIVersions", "versions": []string{"v1"}},
		"/apis":   map[string]any{"kind": "APIGroupList", "groups": []any{}},
		"/api/v1": map[string]any{"groupVersion": "v1", "resources": resources},
		namespace: map[string]any{
			"apiVersion": "v1", "kind": "Namespace",
			"metadata": map[string]string{"uid": "namespace-id"},
		},
		rootCA: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]string{"uid": "stable-id"},
		},
		"/api/v1/namespaces/demo/configmaps": map[string]any{
			"apiVersion": "v1", "kind": "ConfigMapList", "items": []any{object},
		},
	}
	var denied atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == denied.Load() {
			status := http.StatusForbidden
			if r.URL.Path == rootCA {
				status = http.StatusServiceUnavailable
			}
			http.Error(w, http.StatusText(status), status)
			return
		}
		reply, ok := responses[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(reply); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	kubeconfig := fixtureConfig(t, server.URL)
	modes := map[string]string{"--no-git": namespace, "--dump-only": rootCA}
	for mode, initiallyDenied := range modes {
		t.Run(mode, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "archive")
			args := []string{"--config", os.DevNull, "--kubeconfig", kubeconfig,
				"--namespace", "demo", "--local-dir", dir, "--dump-only", mode}
			run := func(extra ...string) {
				t.Helper()
				command := New()
				command.SetArgs(append(args, extra...))
				if err := command.ExecuteContext(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			denied.Store(initiallyDenied)
			run("--dry-run")
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("preview touched destination: %v", err)
			}
			run()
			path := filepath.Join(dir, "namespaces/demo/core/configmaps/settings.yaml")
			data, err := os.ReadFile(path)
			if err != nil || !bytes.Contains(data, []byte("color: blue")) {
				t.Fatalf("archived manifest: %s (%v)", data, err)
			}
			denied.Store("")
			run()
			denied.Store(rootCA)
			run()
			denied.Store(namespace)
			run("--dry-run")
			run("--migrate-layout")
		})
	}
}

func TestCommandValidation(t *testing.T) {
	for _, args := range [][]string{
		{"--commit-interval=-1s"}, {"--healthcheck-port=65536"},
		{"--namespace=a", "--exclude-namespaces=b"}, {"--git-url=ext::helper"},
		{"--profile=typo"}, {"--exclude-namespaces=["}, {"--filter=("},
		{"--log-level=other"}, {"--log-output=syslog"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cmd := New()
			cmd.SetArgs(append([]string{"--config", os.DevNull}, args...))
			if err := cmd.ExecuteContext(t.Context()); err == nil {
				t.Fatal("invalid configuration succeeded")
			}
		})
	}
	var out bytes.Buffer
	cmd := New()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"version"})
	if err := cmd.Execute(); err != nil || !strings.Contains(out.String(), version) {
		t.Fatal(out.String(), err)
	}
}

func TestSettingsSources(t *testing.T) {
	for _, tc := range []struct {
		yaml  string
		env   string
		want  string
		valid bool
	}{
		{"only-kind: [pods, services]", "", "[pods,services]", true},
		{"only-kind: 'pods,services'", "", "[pods,services]", true},
		{"only-kind: []", "deployments, pods", "[deployments,pods]", true},
		{"only-kind: ''", "", "[]", true},
		{"only-kind: 123", "", "", false}, {"only-kind: [42]", "", "", false},
		{"no-git: maybe", "", "", false}, {"unknown: field", "", "", false},
		{"invalid: [", "", "", false},
		{"kube-config: first\nkubeconfig: second", "", "", false},
	} {
		t.Run(tc.yaml, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("KF_CONFIG", path)
			if tc.env != "" {
				t.Setenv("KF_ONLY_KIND", tc.env)
			}
			cmd := New()
			err := (&options{}).load(cmd.Flags())
			if (err == nil) != tc.valid {
				t.Fatalf("unexpected result: %v", err)
			}
			got := cmd.Flags().Lookup("only-kind").Value.String()
			if tc.valid && got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func fixtureConfig(t *testing.T, url string) string {
	t.Helper()
	cfg := api.NewConfig()
	cfg.CurrentContext = "fixture"
	cfg.Clusters["test"] = &api.Cluster{Server: url}
	cfg.Contexts["fixture"] = &api.Context{Cluster: "test"}
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := clientcmd.WriteToFile(*cfg, kubeconfig); err != nil {
		t.Fatal(err)
	}
	return kubeconfig
}
