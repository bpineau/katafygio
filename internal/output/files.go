// Package output stores normalized documents and tracks exactly which paths it owns.
package output

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	"github.com/bpineau/katafygio/internal/archive"
)

const stateDir = ".katafygio"
const binding = stateDir + "/source.json"

// Options identifies an archive and the source and selection it belongs to.
type Options struct {
	Directory, Source, AlternateUID, Scope string
	DryRun, Adopt, AcceptScope             bool
}

type claim struct {
	Key  archive.Key
	Path string
}

type sourceBinding struct {
	Source, Scope string
	AlternateUID  string `json:",omitempty"`
}

func (b sourceBinding) matches(uid string) bool {
	return b.Source != "" && uid != "" && (uid == b.Source || uid == b.AlternateUID)
}

// Files stores YAML manifests with a durable claim for each managed path.
type Files struct {
	Options
	root    *os.Root
	lock    *flock.Flock
	mu      sync.Mutex
	claims  map[schema.GroupResource]map[archive.Key]string
	paths   map[string]archive.Key
	dirty   map[string]bool
	preview map[string]int
}

// Open verifies the archive binding and acquires its writer lock for mutable operations.
func Open(o Options) (*Files, error) {
	return openFiles(o, false)
}

func openFiles(o Options, track bool) (*Files, error) {
	f := &Files{
		Options: o,
		claims:  map[schema.GroupResource]map[archive.Key]string{},
		paths:   map[string]archive.Key{},
		preview: map[string]int{},
	}
	if track {
		f.dirty = map[string]bool{}
	}
	if !o.DryRun {
		if err := os.MkdirAll(o.Directory, 0700); err != nil {
			return nil, err
		}
	}
	var err error
	f.root, err = os.OpenRoot(o.Directory)
	if o.DryRun && errors.Is(err, fs.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return nil, err
	}
	if err = f.load(); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Close releases the writer lock and the directory handle.
func (f *Files) Close() {
	if f.lock != nil {
		_ = f.lock.Close()
	}
	if f.root != nil {
		_ = f.root.Close()
	}
}

func (f *Files) load() error {
	if err := f.checkPath(stateDir + "/writer.lock"); err != nil {
		return err
	}
	if !f.DryRun {
		if err := f.root.MkdirAll(stateDir, 0700); err != nil {
			return err
		}
		f.lock = flock.New(filepath.Join(f.Directory, stateDir, "writer.lock"))
		ok, err := f.lock.TryLock()
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("archive already has a writer")
		}
	}
	if err := f.checkPath(binding); err != nil {
		return err
	}
	data, err := f.root.ReadFile(binding)
	var prev sourceBinding
	next := sourceBinding{Source: f.Source, Scope: f.Scope, AlternateUID: f.AlternateUID}
	switch {
	case err == nil:
		if err = json.Unmarshal(data, &prev); err != nil {
			return err
		}
		if !prev.matches(next.Source) && !prev.matches(next.AlternateUID) {
			return fmt.Errorf("destination belongs to another cluster")
		}
		// Keep the verified pair when current permissions expose only one UID.
		if next.AlternateUID == "" {
			next.Source, next.AlternateUID = prev.Source, prev.AlternateUID
		}
		if prev.Scope != f.Scope && !f.DryRun && !f.AcceptScope {
			return fmt.Errorf(
				"selection changed: use --dry-run, then --accept-scope-change",
			)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	claimsDir := stateDir + "/keys"
	err = fs.WalkDir(f.root.FS(), claimsDir, func(path string, d fs.DirEntry, err error) error {
		if path == claimsDir && errors.Is(err, fs.ErrNotExist) {
			return fs.SkipDir
		}
		if err != nil {
			return err
		}
		if d.IsDir() || strings.HasPrefix(d.Name(), ".tmp-") {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("symlink in ownership inventory: %s", path)
		}
		record, err := f.root.ReadFile(path)
		if err != nil {
			return err
		}
		var c claim
		if err = json.Unmarshal(record, &c); err != nil {
			return err
		}
		if err = validateKey(c.Key); err != nil {
			return err
		}
		if path != marker(c.Key) || !validClaim(c) {
			return fmt.Errorf("invalid ownership record %s", path)
		}
		if _, ok := f.paths[c.Path]; ok {
			return fmt.Errorf("duplicate managed path %s", c.Path)
		}
		f.remember(c)
		return nil
	})
	if err != nil {
		return err
	}
	if prev.Source == "" {
		_, journalErr := f.root.Lstat(moveJournal)
		if len(f.paths) > 0 || !errors.Is(journalErr, fs.ErrNotExist) {
			return errors.New("missing archive binding: restore .katafygio/source.json")
		}
	}
	if err = f.resumeMove(); err != nil {
		return err
	}
	if !f.DryRun && prev != next {
		return f.writeJSON(binding, next)
	}
	return nil
}

// segment preserves common names and encodes bytes that are ambiguous across filesystems.
func segment(s string) string {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= '0' && c <= '9',
			c == '-',
			c == '.' && i > 0 && i < len(s)-1:
			out.WriteByte(c)
		default:
			fmt.Fprintf(&out, "%%%02X", c)
		}
	}
	part := out.String()
	if len(part) > 230 {
		return fmt.Sprintf("~%x", sha256.Sum256([]byte(s)))
	}
	base, _, _ := strings.Cut(part, ".")
	switch base {
	case "con", "prn", "aux", "nul",
		"com1", "com2", "com3", "com4", "com5", "com6", "com7", "com8", "com9",
		"lpt1", "lpt2", "lpt3", "lpt4", "lpt5", "lpt6", "lpt7", "lpt8", "lpt9":
		return "~" + part
	}
	return part
}

func canonical(k archive.Key) string {
	group := segment(k.Group)
	switch group {
	case "":
		group = "core"
	case "core":
		group = "~core"
	}
	parts := []string{"cluster"}
	if k.Namespace != "" {
		parts = []string{"namespaces", segment(k.Namespace)}
	}
	return strings.Join(append(parts, group, segment(k.Resource), segment(k.Name)+".yaml"), "/")
}

func marker(k archive.Key) string { return stateDir + "/keys/" + canonical(k) + ".json" }

func validateKey(k archive.Key) error {
	for _, s := range []string{k.Group, k.Namespace, k.Resource, k.Name} {
		if s == "." || s == ".." || strings.ContainsAny(s, "/\\") {
			return fmt.Errorf("invalid resource key %q", s)
		}
	}
	if k.Resource == "" || k.Name == "" {
		return fmt.Errorf("incomplete resource key")
	}
	return nil
}

func validClaim(c claim) bool {
	if c.Path == canonical(c.Key) {
		return true
	}
	dir, base := filepath.Split(filepath.FromSlash(c.Path))
	return filepath.IsLocal(filepath.FromSlash(c.Path)) && len(base) <= 255 &&
		filepath.ToSlash(dir) == strings.TrimPrefix(c.Key.Namespace+"/", "/") &&
		!strings.HasPrefix(base, ".") &&
		strings.HasSuffix(base, "-"+c.Key.Name+".yaml")
}

func (f *Files) remember(c claim) {
	if f.claims[c.Key.GroupResource] == nil {
		f.claims[c.Key.GroupResource] = map[archive.Key]string{}
	}
	f.claims[c.Key.GroupResource][c.Key] = c.Path
	f.paths[c.Path] = c.Key
}

// Owned returns the managed keys for one resource, including offline deletions.
func (f *Files) Owned(ctx context.Context, gr schema.GroupResource) ([]archive.Key, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Collect(maps.Keys(f.claims[gr])), nil
}

// Reject symlinks even within the archive: a cloned repository may point a namespace at .git.
func (f *Files) checkPath(path string) error {
	if !fs.ValidPath(path) {
		return fmt.Errorf("invalid archive path %q", path)
	}
	if f.root == nil {
		return nil
	}
	prefix := ""
	for part := range strings.SplitSeq(path, "/") {
		prefix = filepath.Join(prefix, part)
		st, err := f.root.Lstat(prefix)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if st.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("symlink in archive path %s", prefix)
		}
	}
	return nil
}

func (f *Files) read(path string) ([]byte, error) {
	if err := f.checkPath(path); err != nil {
		return nil, err
	}
	if f.root == nil {
		return nil, fs.ErrNotExist
	}
	return f.root.ReadFile(filepath.FromSlash(path))
}

func (f *Files) writeJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return f.write(path, append(data, '\n'))
}

// write replaces a single file by rename. Only the single archive writer creates temporaries.
func (f *Files) write(path string, data []byte) error {
	if err := f.checkPath(path); err != nil {
		return err
	}
	dir := filepath.Dir(filepath.FromSlash(path))
	if err := f.root.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".tmp-katafygio-"+rand.Text())
	if err := f.checkPath(filepath.ToSlash(tmp)); err != nil {
		return err
	}
	file, err := f.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = f.root.Remove(tmp) }()
	_, err = file.Write(data)
	err = errors.Join(err, file.Close())
	if err != nil {
		return err
	}
	if err = f.root.Rename(tmp, filepath.FromSlash(path)); err != nil {
		return err
	}
	fileWrites.Inc()
	if f.dirty != nil && path != moveJournal {
		f.dirty[path] = true
	}
	return nil
}

func (f *Files) newPath(k archive.Key, doc archive.Document) (string, bool, error) {
	path := canonical(k)
	if _, err := f.read(path); err == nil {
		return "", false, fmt.Errorf("unowned file at %s", path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", false, err
	}
	obj := &unstructured.Unstructured{Object: doc}
	legacy := filepath.ToSlash(
		filepath.Join(k.Namespace, strings.ToLower(obj.GetKind())+"-"+k.Name+".yaml"),
	)
	if !validClaim(claim{k, legacy}) {
		return path, false, nil
	}
	data, err := f.read(legacy)
	if errors.Is(err, fs.ErrNotExist) {
		return path, false, nil
	}
	if err != nil {
		return "", false, err
	}
	if _, ok := f.paths[legacy]; ok {
		return path, false, nil
	}
	var existing unstructured.Unstructured
	raw, err := yaml.YAMLToJSON(data)
	if err != nil || existing.UnmarshalJSON(raw) != nil ||
		existing.GroupVersionKind().GroupKind() != obj.GroupVersionKind().GroupKind() ||
		existing.GetName() != k.Name ||
		existing.GetNamespace() != k.Namespace {
		return path, false, nil
	}
	if !f.Adopt && !f.DryRun {
		return "", false, fmt.Errorf(
			"legacy file %s: preview with --dry-run, then use --adopt-existing",
			legacy,
		)
	}
	return legacy, true, nil
}

func (f *Files) report(action, path string) {
	f.preview[action]++
	if f.preview[action] <= 10 {
		slog.Info("archive preview", "action", action, "path", path)
	}
}

// Summary returns counts of changes observed during a preview.
func (f *Files) Summary() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.preview)
}

// Interrupted pairs stay out of Git until reconciliation completes both filesystem operations.
func (f *Files) publication(k archive.Key, path string, ok bool) {
	if f.dirty == nil {
		return
	}
	for _, name := range []string{marker(k), path} {
		f.dirty[name] = ok
	}
}

// Upsert atomically stores a document or records what a preview would change.
func (f *Files) Upsert(ctx context.Context, k archive.Key, doc archive.Document) (result error) {
	defer observeSave("upsert", time.Now())
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateKey(k); err != nil {
		return err
	}
	encodes.Inc()
	data, err := yaml.Marshal(doc)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	path, owned := f.claims[k.GroupResource][k]
	adopt := false
	if !owned {
		path, adopt, err = f.newPath(k, doc)
		if err != nil {
			return err
		}
	}
	current, err := f.read(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if f.DryRun {
		switch {
		case adopt:
			f.report("adopt", path)
		case !owned:
			f.report("create", path)
		case !bytes.Equal(current, data):
			f.report("update", path)
		}
		return nil
	}
	ready, pending := f.dirty[path]
	if owned && bytes.Equal(current, data) && (!pending || ready) {
		return nil
	}
	defer func() { f.publication(k, path, result == nil) }()
	if !owned {
		// Initial replay repairs a claim written before its manifest.
		c := claim{k, path}
		if err = f.writeJSON(marker(k), c); err != nil {
			return err
		}
		f.remember(c)
	}
	if bytes.Equal(current, data) {
		return nil
	}
	return f.write(path, data)
}

// Delete removes a managed document and its ownership record.
func (f *Files) Delete(ctx context.Context, k archive.Key) (result error) {
	defer observeSave("delete", time.Now())
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	path, ok := f.claims[k.GroupResource][k]
	if !ok {
		return nil
	}
	if f.DryRun {
		f.report("delete", path)
		return nil
	}
	defer func() { f.publication(k, path, result == nil) }()
	// Release ownership last. A retry after either remove is safe.
	for _, name := range []string{path, marker(k)} {
		if err := f.checkPath(name); err != nil {
			return err
		}
		if err := f.root.Remove(filepath.FromSlash(name)); err != nil &&
			!errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	delete(f.claims[k.GroupResource], k)
	delete(f.paths, path)
	return nil
}
