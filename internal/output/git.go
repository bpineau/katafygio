package output

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Git serializes local batches independently of remote availability.
type Git struct {
	dir, remote string
	timeout     time.Duration
	*Files
}

// ValidateRemote accepts Git transports that can be used without credentials in the URL.
func ValidateRemote(raw string) error {
	if raw == "" {
		return nil
	}
	if strings.HasPrefix(raw, "-") || strings.ContainsAny(raw, "\r\n") ||
		strings.Contains(raw, "::") {
		return errors.New("invalid Git remote")
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil ||
			!slices.Contains([]string{"http", "https", "ssh", "file"}, u.Scheme) ||
			u.RawQuery != "" ||
			u.Fragment != "" {
			return errors.New("invalid Git remote URL")
		}
		if u.User != nil {
			_, pass := u.User.Password()
			if u.Scheme != "ssh" || pass {
				return errors.New(
					"supply Git credentials through SSH or a credential helper",
				)
			}
		}
	}
	return nil
}

func (g *Git) git(ctx context.Context, in []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	options := []string{
		"-C", g.dir, "-c", "user.name=Katafygio",
		"-c", "user.email=katafygio@localhost", "-c", "commit.gpgSign=false",
	}
	cmd := exec.CommandContext(ctx, "git", append(options, args...)...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_LITERAL_PATHSPECS=1")
	cmd.Stdin = bytes.NewReader(in)

	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Git diagnostics may include credentials from a helper.
		return nil, fmt.Errorf("git %s: %w", args[0], err)
	}
	return out, nil
}

// OpenGit opens or initializes a repository and recovers pending local changes.
func OpenGit(ctx context.Context, o Options, remote string, timeout time.Duration) (*Git, error) {
	if err := ValidateRemote(remote); err != nil {
		return nil, err
	}
	g := &Git{dir: o.Directory, remote: remote, timeout: timeout}
	if err := os.MkdirAll(o.Directory, 0700); err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(o.Directory, ".git")); errors.Is(err, fs.ErrNotExist) {
		if remote == "" {
			_, err = g.git(ctx, nil, "init", "-q", ".")
		} else {
			_, err = g.git(ctx, nil, "clone", "--depth=1", "--", remote, ".")
		}
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	_, statErr := os.Stat(filepath.Join(o.Directory, binding))
	if errors.Is(statErr, fs.ErrNotExist) {
		tracked, err := g.trackedAtHead(ctx, []string{binding})
		if err != nil {
			return nil, err
		}
		if len(tracked) > 0 {
			return nil, errors.New("restore the missing archive binding from HEAD")
		}
	} else if statErr != nil {
		return nil, statErr
	}
	addOrigin, err := g.checkOrigin(ctx)
	if err != nil {
		return nil, err
	}
	f, err := openFiles(o, true)
	if err != nil {
		return nil, err
	}
	g.Files = f
	if err = g.ignoreWriterLock(ctx); err != nil {
		f.Close()
		return nil, err
	}
	if addOrigin {
		if _, err = g.git(ctx, nil, "remote", "add", "origin", remote); err != nil {
			f.Close()
			return nil, err
		}
	}
	if err = g.recover(ctx); err != nil {
		f.Close()
		return nil, err
	}
	return g, nil
}

func (g *Git) ignoreWriterLock(ctx context.Context) error {
	excludeFile, err := g.git(ctx, nil, "rev-parse", "--git-path", "info/exclude")
	if err != nil {
		return err
	}
	name := strings.TrimSpace(string(excludeFile))
	if !filepath.IsAbs(name) {
		name = filepath.Join(g.dir, name)
	}
	exclude, err := os.ReadFile(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	rule := "/.katafygio/writer.lock"
	if !slices.Contains(strings.Split(string(exclude), "\n"), rule) {
		if err = os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return err
		}
		file, openErr := os.OpenFile(name, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if openErr != nil {
			return openErr
		}
		_, err = file.WriteString("\n" + rule + "\n")
		if err = errors.Join(err, file.Close()); err != nil {
			return err
		}
	}
	return nil
}

// Check every push URL before binding the worktree to a source. Git pushes to all of them.
func (g *Git) checkOrigin(ctx context.Context) (missing bool, err error) {
	if g.remote == "" {
		return false, nil
	}
	remotes, err := g.git(ctx, nil, "remote")
	if err != nil {
		return false, err
	}
	if !slices.Contains(strings.Fields(string(remotes)), "origin") {
		return true, nil
	}
	actual, err := g.git(ctx, nil, "remote", "get-url", "--push", "--all", "origin")
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(string(actual)) != g.remote {
		return false, errors.New("archive origin differs from the configured remote")
	}
	return false, nil
}

// Reconstruct unfinished batches once, including deletes whose old paths live only in HEAD.
func (g *Git) recover(ctx context.Context) error {
	f := g.Files
	out, err := g.git(ctx, nil, "status", "--porcelain=v1", "-z", "--untracked-files=all",
		"--ignored=traditional", "--no-renames")
	if err != nil {
		return err
	}
	for entry := range strings.SplitSeq(string(out), "\x00") {
		if len(entry) < 4 {
			continue
		}
		path := entry[3:]
		if _, ok := f.paths[path]; ok || path == binding {
			f.dirty[path] = true
			continue
		}
		if !strings.HasPrefix(path, stateDir+"/keys/") ||
			!strings.HasSuffix(path, ".json") {
			continue
		}
		_, statErr := f.root.Stat(filepath.FromSlash(path))
		switch {
		case statErr == nil:
			f.dirty[path] = true
		case !errors.Is(statErr, fs.ErrNotExist):
			return statErr
		}
		switch entry[0] {
		case '?', '!', 'A': // Untracked, ignored or staged for the first time.
			continue
		}
		old, err := g.git(ctx, nil, "show", "HEAD:"+path)
		if err != nil {
			return err
		}
		var c claim
		if err = json.Unmarshal(old, &c); err != nil {
			return fmt.Errorf("read previous ownership record %s: %w", path, err)
		}
		if validateKey(c.Key) != nil || !validClaim(c) || marker(c.Key) != path {
			return fmt.Errorf("invalid previous ownership record %s", path)
		}
		f.dirty[c.Path] = true
		f.dirty[path] = true
	}
	for path, k := range f.paths {
		if !f.dirty[path] && !f.dirty[marker(k)] {
			continue
		}
		_, err := f.root.Stat(filepath.FromSlash(path))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		f.publication(k, path, err == nil)
	}
	return nil
}

// Commit records changes to managed paths and preserves unrelated staged files.
func (g *Git) Commit(ctx context.Context) (bool, error) {
	f := g.Files
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.dirty) == 0 {
		return false, nil
	}
	paths := make([]string, 0, len(f.dirty))
	var missing []string
	for path, ready := range f.dirty {
		if !ready {
			continue
		}
		_, err := f.root.Stat(filepath.FromSlash(path))
		switch {
		case err == nil:
			if _, owned := f.paths[path]; !owned && path != binding &&
				!strings.HasPrefix(path, stateDir+"/keys/") {
				return false, fmt.Errorf(
					"deleted path recreated outside the archive: %s",
					path,
				)
			}
			paths = append(paths, path)
		case errors.Is(err, fs.ErrNotExist):
			missing = append(missing, path)
		default:
			return false, err
		}
	}
	// A key created and removed in one batch has no path at HEAD.
	if len(missing) > 0 {
		deleted, err := g.trackedAtHead(ctx, missing)
		if err != nil {
			return false, err
		}
		paths = append(paths, deleted...)
	}
	if len(paths) == 0 {
		maps.DeleteFunc(f.dirty, func(_ string, ready bool) bool { return ready })
		return false, nil
	}
	input := []byte(strings.Join(paths, "\x00") + "\x00")
	const fromStdin = "--pathspec-from-file=-"
	const nul = "--pathspec-file-nul"
	if _, err := g.git(ctx, input, "add", "-f", "-A", fromStdin, nul); err != nil {
		return false, err
	}
	out, err := g.git(ctx, nil, "diff", "--cached", "--name-only", "--no-renames", "-z")
	if err != nil {
		return false, err
	}
	changed := false
	for path := range strings.SplitSeq(string(out), "\x00") {
		if f.dirty[path] {
			changed = true
			break
		}
	}
	if changed {
		// Commit only owned paths, preserving the user's staging area.
		_, err = g.git(ctx, input, "commit", "--only", "-m", "Kubernetes cluster change",
			fromStdin, nul)
		if err != nil {
			return false, err
		}
		lastCommit.SetToCurrentTime()
	}
	maps.DeleteFunc(f.dirty, func(_ string, ready bool) bool { return ready })
	return changed, nil
}

// ls-tree takes paths as arguments. Chunk them to stay below process argument limits.
func (g *Git) trackedAtHead(ctx context.Context, missing []string) ([]string, error) {
	head, err := g.head(ctx)
	if err != nil || len(head) == 0 {
		return nil, err
	}
	var paths []string
	for chunk := range slices.Chunk(missing, 128) {
		args := []string{"ls-tree", "-z", "--name-only", "HEAD", "--"}
		out, err := g.git(ctx, nil, append(args, chunk...)...)
		if err != nil {
			return nil, err
		}
		paths = append(paths, strings.FieldsFunc(string(out), func(r rune) bool {
			return r == 0
		})...)
	}
	return paths, nil
}

func (g *Git) head(ctx context.Context) ([]byte, error) {
	head, err := g.git(ctx, nil, "rev-parse", "--verify", "--quiet", "HEAD")
	if e, ok := errors.AsType[*exec.ExitError](err); ok && e.ExitCode() == 1 {
		return nil, nil // Unborn branch.
	}
	return head, err
}

// Push delivers committed changes to the configured remote.
func (g *Git) Push(ctx context.Context) error {
	if g.remote == "" {
		return nil
	}
	head, err := g.head(ctx)
	if err != nil || len(head) == 0 {
		return err
	}
	ref, err := g.git(ctx, nil, "symbolic-ref", "HEAD")
	if err != nil {
		return err
	}
	branch := strings.TrimSpace(string(ref))
	tracking := "refs/remotes/origin/" + strings.TrimPrefix(branch, "refs/heads/")
	upstream, _ := g.git(ctx, nil, "rev-parse", "--verify", tracking)
	if bytes.Equal(head, upstream) {
		return nil
	}
	_, err = g.git(ctx, nil, "push", "origin", strings.TrimSpace(string(head))+":"+branch)
	if err == nil {
		lastPush.SetToCurrentTime()
	}
	return err
}

// Flush completes one-shot delivery, including commits left by an earlier process.
func (g *Git) Flush(ctx context.Context) error {
	if _, err := g.Commit(ctx); err != nil {
		return err
	}
	return g.Push(ctx)
}

// Migrate records layout changes in a separate commit.
func (g *Git) Migrate(ctx context.Context) error {
	if _, err := g.Commit(ctx); err != nil {
		return err
	}
	if err := g.Files.Migrate(ctx); err != nil {
		return err
	}
	return g.Flush(ctx)
}

// Run batches local commits and retries pending pushes until cancellation.
func (g *Git) Run(ctx context.Context, interval time.Duration) error {
	push := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var retry <-chan time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-push:
			case <-retry:
			}
			retry = nil
			if err := g.Push(ctx); err != nil && ctx.Err() == nil {
				publishErrors.WithLabelValues("push").Inc()
				slog.Error("push pending", "error", err)
				retry = time.After(10 * time.Second)
			}
		}
	}()
	defer func() { <-done }()
	push <- struct{}{}
	batchAt(ctx, interval, func() {
		changed, err := g.Commit(ctx)
		if err != nil && ctx.Err() == nil {
			publishErrors.WithLabelValues("commit").Inc()
			slog.Error("commit pending", "error", err)
		}
		if changed {
			select {
			case push <- struct{}{}:
			default:
			}
		}
	})
	return nil
}

// Schedule from the completion of a batch so slow commits cannot cause catch-up bursts.
func batchAt(ctx context.Context, interval time.Duration, commit func()) {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			commit()
			timer.Reset(interval)
		}
	}
}
