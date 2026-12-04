package output

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
)

const moveJournal = stateDir + "/move.json"

type move struct {
	From   claim
	Digest [sha256.Size]byte
}

// Migrate moves only adopted files. A write-ahead record ties each rename to its ownership update.
func (f *Files) Migrate(ctx context.Context) error {
	for _, entries := range f.claims {
		for k, old := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			dest := canonical(k)
			if old == dest {
				continue
			}
			if _, err := f.read(dest); !errors.Is(err, fs.ErrNotExist) {
				if err != nil {
					return err
				}
				return fmt.Errorf("layout destination already exists: %s", dest)
			}
			if f.DryRun {
				f.report("rename", old+" -> "+dest)
				continue
			}
			data, err := f.read(old)
			if err != nil {
				return err
			}
			m := move{claim{k, old}, sha256.Sum256(data)}
			if err = f.writeJSON(moveJournal, m); err != nil {
				return err
			}
			if err = f.finishMove(m); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f *Files) resumeMove() error {
	data, err := f.read(moveJournal)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var m move
	if err = json.Unmarshal(data, &m); err != nil {
		return err
	}
	if f.DryRun {
		f.report("pending rename", m.From.Path)
		return nil
	}
	return f.finishMove(m)
}

func (f *Files) finishMove(m move) error {
	k, old := m.From.Key, m.From.Path
	dest := canonical(k)
	owned := f.claims[k.GroupResource][k]
	if !validClaim(m.From) || old == dest || (owned != old && owned != dest) {
		return errors.New("invalid layout migration journal")
	}
	source, sourceErr := f.read(old)
	target, targetErr := f.read(dest)
	switch {
	case sourceErr == nil && errors.Is(targetErr, fs.ErrNotExist) &&
		sha256.Sum256(source) == m.Digest:
		if err := f.root.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return err
		}
		if err := f.root.Rename(
			filepath.FromSlash(old),
			filepath.FromSlash(dest),
		); err != nil {
			return err
		}
	case errors.Is(sourceErr, fs.ErrNotExist) && targetErr == nil &&
		sha256.Sum256(target) == m.Digest:
	default:
		return fmt.Errorf("layout migration conflict between %s and %s", old, dest)
	}
	c := claim{k, dest}
	if err := f.writeJSON(marker(k), c); err != nil {
		return err
	}
	delete(f.paths, old)
	f.remember(c)
	if f.dirty != nil {
		f.dirty[old] = true
		f.dirty[dest] = true
	}
	return f.root.Remove(moveJournal)
}
