package output

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/bpineau/katafygio/internal/archive"
)

func gitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s (%v)", args, out, err)
	}
	return strings.TrimSpace(string(out))
}

func TestBatchIsolationAndRecovery(t *testing.T) {
	ctx := t.Context()
	remote := t.TempDir()
	gitCmd(t, remote, "init", "--bare")
	o := Options{Directory: t.TempDir(), Source: "one", Scope: "one"}
	g, err := OpenGit(ctx, o, remote, time.Second*10)
	if err != nil {
		t.Fatal(err)
	}
	doc := archive.Document{
		"kind":     "ConfigMap",
		"metadata": map[string]any{"name": "example", "namespace": "default"},
	}
	if err = g.Upsert(ctx, sample, doc); err != nil {
		t.Fatal(err)
	}
	if ok, commitErr := g.Commit(ctx); commitErr != nil || !ok {
		t.Fatal(ok, commitErr)
	}
	if err = g.Push(ctx); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(
		filepath.Join(o.Directory, "notes"),
		[]byte("unrelated"),
		0600,
	); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, o.Directory, "add", "notes")
	doc["data"] = map[string]any{"value": "next"}
	if err = g.Upsert(ctx, sample, doc); err != nil {
		t.Fatal(err)
	}
	if ok, commitErr := g.Commit(ctx); commitErr != nil || !ok {
		t.Fatal(ok, commitErr)
	}
	if got := gitCmd(
		t,
		o.Directory,
		"diff-tree",
		"--name-only",
		"--no-commit-id",
		"-r",
		"HEAD",
	); got != canonical(sample) {
		t.Fatal(got)
	}
	if staged := gitCmd(t, o.Directory, "diff", "--cached", "--name-only"); staged != "notes" {
		t.Fatal(staged)
	}
	if got := gitCmd(t, o.Directory, "status", "--short"); strings.Contains(
		got,
		"writer.lock",
	) {
		t.Fatal(got)
	}
	// A local commit outlives a failed push. Reopen with a clean managed worktree.
	moved := remote + "-offline"
	if err = os.Rename(remote, moved); err != nil {
		t.Fatal(err)
	}
	err = g.Push(ctx)
	if restore := os.Rename(moved, remote); restore != nil {
		t.Fatal(restore)
	}
	if err == nil {
		t.Fatal("push succeeded with remote offline")
	}
	g.Close()
	g, err = OpenGit(ctx, o, remote, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err = g.Push(ctx); err != nil {
		t.Fatal(err)
	}
	if gitCmd(t, remote, "rev-parse", "HEAD") != gitCmd(t, o.Directory, "rev-parse", "HEAD") {
		t.Fatal("remote did not catch up")
	}
	if err = g.Delete(ctx, sample); err != nil {
		t.Fatal(err)
	}
	g.Close()
	g, err = OpenGit(ctx, o, remote, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if ok, commitErr := g.Commit(ctx); commitErr != nil || !ok {
		t.Fatal("recover delete", ok, commitErr)
	}
	if got := gitCmd(
		t,
		o.Directory,
		"ls-tree",
		"-r",
		"--name-only",
		"HEAD",
	); strings.Contains(got, "example") ||
		strings.Contains(got, "notes") {
		t.Fatal(got)
	}
	// Create then revert within the batch.
	if err = g.Upsert(ctx, sample, doc); err != nil {
		t.Fatal(err)
	}
	if err = g.Delete(ctx, sample); err != nil {
		t.Fatal(err)
	}
	if ok, err := g.Commit(ctx); err != nil || ok {
		t.Fatal(ok, err)
	}
}

func TestRemoteValidation(t *testing.T) {
	for _, s := range []string{
		"https://user:token@example.org/repo",
		"https://secret@example.org",
		"ext::helper",
		"https://example.org/repo?credential=x",
	} {
		if ValidateRemote(s) == nil {
			t.Error("accepted credentials or helper")
		}
	}
	for _, s := range []string{
		"",
		"git@example.org:org/repo",
		"ssh://git@example.org/repo",
		"https://example.org/repo",
	} {
		if err := ValidateRemote(s); err != nil {
			t.Error(err)
		}
	}
}

func TestCommitCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var commits atomic.Int32
		var pending atomic.Bool
		pending.Store(true)
		go batchAt(ctx, 5*time.Minute, func() {
			if pending.Swap(false) {
				commits.Add(1)
			}
		})
		synctest.Wait()
		for range 4 {
			time.Sleep(time.Minute)
			pending.Store(true)
			synctest.Wait()
			if commits.Load() != 0 {
				t.Fatal("early commit")
			}
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if commits.Load() != 1 {
			t.Fatal("missed deadline", commits.Load())
		}
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if commits.Load() != 1 {
			t.Fatal("empty commit")
		}
	})
}

func TestRestartRecoversIgnoredNewManifest(t *testing.T) {
	o := Options{Directory: t.TempDir(), Source: "one", Scope: "scope"}
	gitCmd(t, o.Directory, "init")
	if err := os.WriteFile(
		filepath.Join(o.Directory, ".gitignore"),
		[]byte("*.yaml\n/.katafygio/\n"),
		0600,
	); err != nil {
		t.Fatal(err)
	}
	g, err := OpenGit(t.Context(), o, "", time.Second*5)
	if err != nil {
		t.Fatal(err)
	}
	doc := archive.Document{"kind": "ConfigMap"}
	if err = g.Upsert(t.Context(), sample, doc); err != nil {
		t.Fatal(err)
	}
	g.Close()
	g, err = OpenGit(t.Context(), o, "", time.Second*5)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if _, err = g.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	tree := gitCmd(t, o.Directory, "ls-tree", "-r", "--name-only", "HEAD")
	for _, name := range []string{canonical(sample), marker(sample), binding} {
		if !slices.Contains(strings.Split(tree, "\n"), name) {
			t.Fatalf("missing %s from %s", name, tree)
		}
	}
}

func TestAttachRemoteToExistingLocalArchive(t *testing.T) {
	o := Options{Directory: t.TempDir(), Source: "one", Scope: "one"}
	ctx := t.Context()
	g, err := OpenGit(ctx, o, "", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = g.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	g.Close()
	remote := t.TempDir()
	gitCmd(t, remote, "init", "--bare")
	g, err = OpenGit(ctx, o, remote, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if err = g.Push(ctx); err != nil {
		t.Fatal(err)
	}
	if gitCmd(t, remote, "rev-parse", "HEAD") != gitCmd(t, o.Directory, "rev-parse", "HEAD") {
		t.Fatal("local history was not published")
	}
}

func TestIncompletePairNeverPublished(t *testing.T) {
	o := Options{Directory: t.TempDir(), Source: "one", Scope: "one"}
	ctx := t.Context()
	g, err := OpenGit(ctx, o, "", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// Manufacture the on-disk boundary between reserving a path and writing its contents.
	c := claim{sample, canonical(sample)}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if err = g.write(marker(sample), raw); err != nil {
		t.Fatal(err)
	}
	g.Close()
	g, err = OpenGit(ctx, o, "", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if _, err = g.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := gitCmd(t, o.Directory, "ls-tree", "-r", "--name-only", "HEAD"); got != binding {
		t.Fatal(got)
	}
	if err = g.Upsert(ctx, sample, archive.Document{"kind": "ConfigMap"}); err != nil {
		t.Fatal(err)
	}
	if _, err = g.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := gitCmd(
		t,
		o.Directory,
		"ls-tree",
		"-r",
		"--name-only",
		"HEAD",
	); !strings.Contains(got, marker(sample)) ||
		!strings.Contains(got, "\n"+canonical(sample)) {
		t.Fatal(got)
	}
}

func TestAdoptIdenticalFileIncludesManifestInFirstCommit(t *testing.T) {
	o := Options{Directory: t.TempDir(), Source: "one", Scope: "one", Adopt: true}
	g, err := OpenGit(t.Context(), o, "", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	doc := archive.Document{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"namespace": "default", "name": "example"},
	}
	data, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(filepath.Join(o.Directory, "default"), 0700); err != nil {
		t.Fatal(err)
	}
	path := "default/configmap-example.yaml"
	if err = os.WriteFile(filepath.Join(o.Directory, path), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err = g.Upsert(t.Context(), sample, doc); err != nil {
		t.Fatal(err)
	}
	if _, err = g.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := gitCmd(t, o.Directory, "show", "HEAD:"+path); got != strings.TrimSpace(
		string(data),
	) {
		t.Fatal(got)
	}
}

func TestPublishAfterRestart(t *testing.T) {
	ctx := t.Context()
	remote := t.TempDir()
	gitCmd(t, remote, "init", "--bare", "--initial-branch=main")
	options := Options{Directory: t.TempDir(), Source: "source", Scope: "scope"}
	g, err := OpenGit(ctx, options, remote, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	doc := archive.Document{"kind": "ConfigMap", "data": map[string]any{"color": "blue"}}
	if err = g.Upsert(ctx, sample, doc); err != nil {
		t.Fatal(err)
	}
	if err = g.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	first := gitCmd(t, remote, "rev-parse", "HEAD")
	doc["data"] = map[string]any{"color": "green"}
	if err = g.Upsert(ctx, sample, doc); err != nil {
		t.Fatal(err)
	}
	g.Close()
	g, err = OpenGit(ctx, options, remote, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- g.Run(runCtx, 20*time.Millisecond) }()
	defer func() {
		stop()
		if runErr := <-done; runErr != nil {
			t.Error(runErr)
		}
	}()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if gitCmd(t, remote, "rev-parse", "HEAD") != first {
			data := gitCmd(t, remote, "show", "HEAD:"+canonical(sample))
			if !strings.Contains(data, "green") {
				t.Fatal(data)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("pending local changes never reached the remote")
}
