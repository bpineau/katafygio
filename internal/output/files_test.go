package output

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/bpineau/katafygio/internal/archive"
)

var sample = archive.Key{
	Resource:  "configmaps",
	Namespace: "default",
	Name:      "example",
}

func TestOwnershipAndPreview(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	options := Options{Directory: dir, Source: "cluster-A", AlternateUID: "ca-A", Scope: "one"}
	f, err := Open(options)
	if err != nil {
		t.Fatal(err)
	}
	doc := archive.Document{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "example", "namespace": "default"},
	}
	if err = f.Upsert(ctx, sample, doc); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err = os.Stat(
		filepath.Join(dir, "namespaces/default/core/configmaps/example.yaml"),
	); err != nil {
		t.Fatal(err)
	}
	options.Source, options.AlternateUID = "cluster-B", "ca-B"
	if _, err = Open(options); err == nil {
		t.Fatal("different cluster accepted")
	}
	options.Source, options.AlternateUID = "cluster-A", ""
	options.DryRun = true
	f, err = Open(options)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Upsert(ctx, sample, doc); err != nil {
		t.Fatal(err)
	}
	if err = f.Delete(ctx, sample); err != nil {
		t.Fatal(err)
	}
	if keys, readErr := f.Owned(ctx, sample.GroupResource); readErr != nil || len(keys) != 1 {
		t.Fatal("dry run wrote inventory")
	}
	f.Close()
	options.DryRun = false
	f, err = Open(options)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = f.Delete(ctx, sample); err != nil {
		t.Fatal(err)
	}
	if keys, readErr := f.Owned(ctx, sample.GroupResource); readErr != nil || len(keys) != 0 {
		t.Fatal("delete did not remove claim")
	}
}

func TestOwnershipWriteOrdering(t *testing.T) {
	o := Options{Directory: t.TempDir(), Source: "a", Scope: "scope"}
	ctx := t.Context()
	g, err := Open(o)
	if err != nil {
		t.Fatal(err)
	}
	doc := archive.Document{
		"kind":       "ConfigMap",
		"apiVersion": "v1",
		"metadata":   map[string]any{"name": sample.Name, "namespace": sample.Namespace},
	}
	if err = g.Upsert(ctx, sample, doc); err != nil {
		t.Fatal(err)
	}
	g.Close()
	// Both an interrupted create and an interrupted delete can leave only the durable claim.
	path := filepath.Join(o.Directory, canonical(sample))
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	g, err = Open(o)
	if err != nil {
		t.Fatal(err)
	}
	if err = g.Upsert(ctx, sample, doc); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err = g.Delete(ctx, sample); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("written by another tool"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = g.Upsert(ctx, sample, doc); err == nil {
		t.Fatal("claimed foreign file")
	}
	if err = g.Delete(ctx, sample); err != nil {
		t.Fatal(err)
	}
	g.Close()
	if data, err := os.ReadFile(path); err != nil || string(data) != "written by another tool" {
		t.Fatal("foreign file changed", err)
	}
}

func TestLayoutAdoptionMigration(t *testing.T) {
	o := Options{Directory: t.TempDir(), Source: "a", Scope: "one", Adopt: true}
	root := filepath.Join(o.Directory, "default")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(root, "configmap-example.yaml")
	data := []byte(
		"apiVersion: v1\nkind: ConfigMap\nmetadata:\n" +
			"  name: example\n  namespace: default\n",
	)
	if err := os.WriteFile(old, data, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := Open(o)
	if err != nil {
		t.Fatal(err)
	}
	doc := archive.Document{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "example", "namespace": "default"},
	}
	if err = f.Upsert(t.Context(), sample, doc); err != nil {
		t.Fatal(err)
	}
	if f.claims[sample.GroupResource][sample] != "default/configmap-example.yaml" {
		t.Fatal("did not adopt")
	}
	if err = f.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err = os.Stat(old); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	f, err = Open(o)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if data, err = f.read(canonical(sample)); err != nil || len(data) == 0 {
		t.Fatal(err)
	}
	if f.claims[sample.GroupResource][sample] != canonical(sample) {
		t.Fatal("lost claim")
	}
}

func TestPortablePaths(t *testing.T) {
	names := []string{"system:aggregate-to-admin", "v1.", strings.Repeat("x", 253),
		"CON", "Service.Reader"}
	for _, name := range names {
		k := sample
		k.Name = name
		path := canonical(k)
		if path == canonical(sample) || strings.Contains(path, ":") ||
			len(filepath.Base(path)) > 255 {
			t.Fatal(path)
		}
		f, err := Open(Options{Directory: t.TempDir(), Source: "a", Scope: "one"})
		if err != nil {
			t.Fatal(err)
		}
		doc := archive.Document{
			"kind":     "ConfigMap",
			"metadata": map[string]any{"name": name, "namespace": k.Namespace},
		}
		if err = f.Upsert(t.Context(), k, doc); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
}

func TestMissingBindingDoesNotRebindOwnedFiles(t *testing.T) {
	o := Options{Directory: t.TempDir(), Source: "one", Scope: "one"}
	f, err := Open(o)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Upsert(t.Context(), sample, archive.Document{"kind": "ConfigMap"}); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err = os.Remove(filepath.Join(o.Directory, binding)); err != nil {
		t.Fatal(err)
	}
	o.Source = "another"
	f, err = Open(o)
	if err == nil {
		f.Close()
		t.Fatal("adopted existing inventory without identity")
	}
	if _, err = os.Stat(filepath.Join(o.Directory, binding)); !os.IsNotExist(err) {
		t.Fatal("replaced lost identity")
	}
}

func TestResumeInterruptedLayout(t *testing.T) {
	for _, renamed := range []bool{false, true} {
		o := Options{Directory: t.TempDir(), Source: "one", Scope: "one", Adopt: true}
		f, err := Open(o)
		if err != nil {
			t.Fatal(err)
		}
		old := "default/configmap-example.yaml"
		doc := archive.Document{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata":   map[string]any{"name": "example", "namespace": "default"},
		}
		data, err := yaml.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err = f.write(old, data); err != nil {
			t.Fatal(err)
		}
		if err = f.Upsert(t.Context(), sample, doc); err != nil {
			t.Fatal(err)
		}
		journal, err := json.Marshal(move{claim{sample, old}, sha256.Sum256(data)})
		if err != nil {
			t.Fatal(err)
		}
		if err = f.write(moveJournal, journal); err != nil {
			t.Fatal(err)
		}
		if renamed {
			dest := canonical(sample)
			if err = f.root.MkdirAll(filepath.Dir(dest), 0700); err != nil {
				t.Fatal(err)
			}
			if err = f.root.Rename(old, dest); err != nil {
				t.Fatal(err)
			}
		}
		f.Close()
		f, err = Open(o)
		if err != nil {
			t.Fatal(err)
		}
		if f.claims[sample.GroupResource][sample] != canonical(sample) {
			t.Fatal("incomplete recovery")
		}
		if _, err = f.read(old); !os.IsNotExist(err) {
			t.Fatal("legacy path still present")
		}
		f.Close()
	}
}
