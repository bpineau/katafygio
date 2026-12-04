package output

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bpineau/katafygio/internal/archive"
)

func TestInventoryRejectsInvalidRecords(t *testing.T) {
	opts := Options{Source: "a", Scope: "one"}
	for _, tc := range []struct {
		name, file, content string
	}{
		{"malformed", marker(sample), "{"},
		{"wrong marker", marker(sample) + "-other", ""},
		{"foreign path", marker(sample), "unmanaged"},
		{"invalid key", marker(sample), "../invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts.Directory = t.TempDir()
			f, err := Open(opts)
			if err != nil {
				t.Fatal(err)
			}
			f.Close()
			c := claim{Key: sample, Path: canonical(sample)}
			switch tc.content {
			case "unmanaged":
				c.Path = tc.content
			case "../invalid":
				c.Key.Name = tc.content
			}
			record, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			if tc.content == "{" {
				record = []byte(tc.content)
			}
			path := filepath.Join(opts.Directory, tc.file)
			if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(path, record, 0600); err != nil {
				t.Fatal(err)
			}
			if f, err = Open(opts); err == nil {
				f.Close()
				t.Fatal("corrupt inventory accepted")
			}
		})
	}
}

func TestWriterLockScopeAndSymlinks(t *testing.T) {
	opts := Options{Source: "source", Scope: "original", Directory: t.TempDir()}
	f, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	if second, lockErr := Open(opts); lockErr == nil {
		second.Close()
		t.Fatal("both writers acquired the archive")
	}
	f.Close()
	opts.Scope = "narrow"
	if f, err = Open(opts); err == nil {
		f.Close()
		t.Fatal("silently accepted changed selection")
	}
	opts.AcceptScope = true
	f, err = Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = os.Symlink(t.TempDir(), filepath.Join(opts.Directory, "namespaces")); err != nil {
		t.Fatal(err)
	}
	if err = f.Upsert(t.Context(), sample, archive.Document{}); err == nil {
		t.Fatal("followed symlink in manifest path")
	}
	canceled, stop := context.WithCancel(t.Context())
	stop()
	if _, err = f.Owned(canceled, sample.GroupResource); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err = f.Delete(canceled, sample); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestMigrationPreviewAndConflict(t *testing.T) {
	ctx := t.Context()
	o := Options{Directory: t.TempDir(), Source: "a", Scope: "one", Adopt: true}
	doc := archive.Document{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": sample.Name, "namespace": sample.Namespace},
	}
	old := joinLegacy(t, o.Directory, doc)
	g, err := OpenGit(ctx, o, "", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err = g.Upsert(ctx, sample, doc); err != nil {
		t.Fatal(err)
	}
	if err = g.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	g.Close()
	o.DryRun = true
	preview, err := Open(o)
	if err != nil {
		t.Fatal(err)
	}
	if err = preview.Migrate(ctx); err != nil || preview.Summary()["rename"] != 1 {
		t.Fatal("migration preview", err)
	}
	preview.Close()
	o.DryRun = false
	g, err = OpenGit(ctx, o, "", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	target := filepath.Join(o.Directory, canonical(sample))
	if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(target, []byte("foreign"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = g.Migrate(ctx); err == nil {
		t.Fatal("silently overwrote a conflicting file")
	}
	if err = os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err = g.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(old); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("legacy file survived migration", err)
	}
	if data := gitCmd(t, o.Directory, "show", "HEAD:"+canonical(sample)); !strings.Contains(
		data, "kind: ConfigMap",
	) {
		t.Fatal(data)
	}
}

func joinLegacy(t *testing.T, dir string, doc archive.Document) string {
	t.Helper()
	root := filepath.Join(dir, sample.Namespace)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "configmap-"+sample.Name+".yaml")
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWrongOriginLeavesArchiveUntouched(t *testing.T) {
	o := Options{Directory: t.TempDir(), Source: "other", Scope: "new", AcceptScope: true}
	gitCmd(t, o.Directory, "init")
	const remote = "https://git.example.org/archive.git"
	gitCmd(t, o.Directory, "remote", "add", "origin", remote)
	gitCmd(t, o.Directory, "config", "--add", "remote.origin.pushurl", remote)
	gitCmd(t, o.Directory, "config", "--add", "remote.origin.pushurl", remote+"-other")
	if g, err := OpenGit(t.Context(), o, remote, time.Second); err == nil {
		g.Close()
		t.Fatal("accepted multiple push destinations")
	}
	_, err := os.Stat(filepath.Join(o.Directory, stateDir))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("opening the wrong origin modified the archive: %v", err)
	}
}

func TestInterruptedBindingCheckLeavesArchiveUntouched(t *testing.T) {
	o := Options{Directory: t.TempDir(), Source: "other"}
	gitCmd(t, o.Directory, "init")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if g, err := OpenGit(ctx, o, "", time.Minute); !errors.Is(err, context.Canceled) {
		if g != nil {
			g.Close()
		}
		t.Fatalf("expected a canceled binding check, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(o.Directory, binding)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("interrupted check created an archive binding: %v", err)
	}
}

func TestInterruptedCommitRetriesDeletions(t *testing.T) {
	opts := Options{Directory: t.TempDir(), Source: "source"}
	g, err := OpenGit(t.Context(), opts, "", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	doc := archive.Document{"kind": "ConfigMap"}
	if err = g.Upsert(t.Context(), sample, doc); err != nil {
		t.Fatal(err)
	}
	if err = g.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = g.Delete(t.Context(), sample); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = g.Commit(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("ignored interrupted Git operation", err)
	}
	transient := sample
	transient.Name = "short-lived"
	if err = g.Upsert(t.Context(), transient, doc); err != nil {
		t.Fatal(err)
	}
	// Git staged the batch, then the short-lived object disappeared before the restart.
	gitCmd(t, g.dir, "add", "-A", "--", canonical(sample), marker(sample),
		canonical(transient), marker(transient))
	if err = g.Delete(t.Context(), transient); err != nil {
		t.Fatal(err)
	}
	g.Close()
	g, err = OpenGit(t.Context(), opts, "", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if err = g.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := gitCmd(t, g.dir, "ls-tree", "HEAD", "--", canonical(sample)); got != "" {
		t.Fatal("lost the pending deletion", got)
	}
	if staged := gitCmd(t, g.dir, "diff", "--cached", "--name-only"); staged != "" {
		t.Fatal("stale staged additions", staged)
	}
}

func TestUnreadableDeletedRecordStopsRecovery(t *testing.T) {
	o := Options{Directory: t.TempDir(), Source: "source"}
	g, err := OpenGit(t.Context(), o, "", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err = g.Upsert(t.Context(), sample, archive.Document{"kind": "ConfigMap"}); err != nil {
		t.Fatal(err)
	}
	if err = g.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	g.Close()
	path := filepath.Join(o.Directory, marker(sample))
	if err = os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, o.Directory, "-c", "user.name=test", "-c", "user.email=test@example.invalid",
		"commit", "-am", "damaged ownership record", "--no-gpg-sign")
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if g, err = OpenGit(t.Context(), o, "", time.Minute); err == nil {
		g.Close()
		t.Fatal("ignored unreadable ownership record at HEAD")
	}
}
