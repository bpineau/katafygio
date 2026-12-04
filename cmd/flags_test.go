package cmd

import (
	"bytes"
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

func TestConfigPrecedenceAndContext(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "settings.yaml")
	settings := []byte("profile: legacy\ncommit-interval: 30s\nonly-kind: [pods]\n")
	if err := os.WriteFile(cfg, settings, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KF_COMMIT_INTERVAL", "5m")
	cmd := New()
	cmd.SetArgs([]string{
		"--config", cfg, "--kube-config", filepath.Join(dir, "missing"),
		"--context", "wrong",
		"--commit-interval", "2m", "--local-dir", filepath.Join(dir, "absent"),
	})
	if err := cmd.ExecuteContext(t.Context()); err == nil {
		t.Fatal("accepted nonexistent kubeconfig")
	}
	f := cmd.Flags()
	if f.Lookup("commit-interval").Value.String() != "2m0s" ||
		f.Lookup("profile").Value.String() != "legacy" {
		t.Fatal("bad precedence")
	}
	if _, err := os.Stat(filepath.Join(dir, "absent")); !os.IsNotExist(err) {
		t.Fatal("touched destination on config error")
	}
	var help bytes.Buffer
	cmd = New()
	cmd.SetOut(&help)
	cmd.SetArgs([]string{"--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(help.String(), "resync-interval") {
		t.Fatal("resync is internal")
	}
}

func TestContextSelectsEndpoint(t *testing.T) {
	for _, selected := range []string{"east", "west"} {
		t.Run(selected, func(t *testing.T) {
			var hits [2]atomic.Int64
			endpoints := map[string]string{}
			for i, name := range []string{"east", "west"} {
				handle := func(w http.ResponseWriter, _ *http.Request) {
					hits[i].Add(1)
					http.Error(w, "identity denied", http.StatusForbidden)
				}
				server := httptest.NewServer(http.HandlerFunc(handle))
				defer server.Close()
				endpoints[name] = server.URL
			}
			file := filepath.Join(t.TempDir(), "kubeconfig")
			config := api.NewConfig()
			config.CurrentContext = "east"
			for name, server := range endpoints {
				config.Clusters[name] = &api.Cluster{Server: server}
				config.Contexts[name] = &api.Context{Cluster: name}
			}
			if err := clientcmd.WriteToFile(*config, file); err != nil {
				t.Fatal(err)
			}
			cmd := New()
			settings := filepath.Join(t.TempDir(), "settings.yaml")
			configYAML := []byte("kube-config: " + file)
			if err := os.WriteFile(settings, configYAML, 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "unused"))
			cmd.SetArgs([]string{
				"--config", settings,
				"--context", selected, "--dump-only", "--dry-run",
			})
			err := cmd.ExecuteContext(t.Context())
			if err == nil || !strings.Contains(err.Error(), "identity") {
				t.Fatal(err)
			}
			for i, name := range []string{"east", "west"} {
				if (hits[i].Load() > 0) != (selected == name) {
					t.Fatalf(
						"context %s contacted %s: %d",
						selected,
						name,
						hits[i].Load(),
					)
				}
			}
		})
	}
}
