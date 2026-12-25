package destinations

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/crowquillx/silo-theme-songs/pkg/siloapi"
)

var (
	errOwnerExcluded = errors.New("media owner is excluded by Silo's ignore files")
	errUnknownVideo  = errors.New("unknown video beneath media owner")
)

// Scan resolves one item's destinations and reads its folders only once, for
// all its seasons. What it read goes out of date, so it only decides what to
// try: Policy.Resolve must prove a destination again before anything is
// written or removed there. A Scan is not safe for concurrent use.
type Scan struct {
	policy Policy
	inv    siloapi.Inventory
	item   siloapi.Item

	real   map[string]bool          // paths that exist and are no symlink
	dirs   map[string][]fs.DirEntry // listings by local folder
	owners map[string]error         // what checkOwner found, by owner folder
	gone   bool                     // no unmatched file is left on disk
}

func (p Policy) Scan(inv siloapi.Inventory, item siloapi.Item) *Scan {
	s := &Scan{policy: p, inv: inv, item: item}
	s.Reset()
	return s
}

// Reset forgets everything read, for use once the folders may have changed.
func (s *Scan) Reset() {
	s.real, s.dirs, s.owners, s.gone = map[string]bool{}, map[string][]fs.DirEntry{}, map[string]error{}, false
}

// ReadDir lists a folder like os.ReadDir, without asking the disk for what
// this scan already read.
func (s *Scan) ReadDir(dir string) ([]fs.DirEntry, error) {
	if entries, ok := s.dirs[dir]; ok {
		return entries, nil
	}
	if parent, ok := s.dirs[filepath.Dir(dir)]; ok && !listed(parent, filepath.Base(dir)) {
		return nil, &fs.PathError{Op: "open", Path: dir, Err: fs.ErrNotExist}
	}
	entries, e := os.ReadDir(dir)
	if e == nil {
		s.dirs[dir] = entries
	}
	return entries, e
}

// listed reports whether a folder with these entries can hold name. Case is
// ignored because some filesystems do; looking the file up settles it.
func listed(entries []fs.DirEntry, name string) bool {
	for _, d := range entries {
		if strings.EqualFold(d.Name(), name) {
			return true
		}
	}
	return false
}

// checkLocal is CheckLocal without the folders this scan already checked.
func (s *Scan) checkLocal(path string) error {
	return checkLocal(path, s.real)
}

// readRules lists dir and reads the ignore files it holds. A folder that
// cannot be listed can still be one that its ignore files exclude, and one
// that can be listed but not entered refuses every lookup, which looking up
// "." shows. In both cases each ignore file is looked for. "." comes first
// because listing a folder makes network mounts ask for its attributes again.
func (s *Scan) readRules(inherited []ignoreRules, dir string) (rules []ignoreRules, skip bool, err error) {
	_, enterErr := os.Lstat(dir + "/.")
	entries, listErr := s.ReadDir(dir)
	if listErr != nil {
		if rules, skip, err = folderRules(inherited, dir, nil); err == nil && !skip {
			err = listErr
		}
		return rules, skip, err
	}
	if enterErr != nil {
		entries = nil
	}
	return folderRules(inherited, dir, entries)
}

// checkOwner checks that the media owner root, at local, holds no unknown
// video or symlink and that its catalog files are there. Every season gets
// the same answer, so it is kept, but a failed read is tried again.
func (s *Scan) checkOwner(root, local string, known map[string]siloapi.Membership) error {
	if e, ok := s.owners[root]; ok {
		return e
	}
	e := s.readOwner(root, local, known)
	if e == nil || e == errOwnerExcluded || e == errUnknownVideo {
		s.owners[root] = e
	}
	return e
}

func (s *Scan) readOwner(root, local string, known map[string]siloapi.Membership) error {
	rules, excluded, e := s.ownerRules(localLibraryRoot(s.inv.Library.Paths, root, local), local)
	if e != nil {
		return e
	}
	if excluded {
		return errOwnerExcluded
	}
	present := map[string]bool{}
	if e := s.checkFolder(local, local, rules, known, present); e != nil {
		return e
	}
	for path := range known {
		if !present[path] && !regularFile(path) {
			return errors.New("missing or offline catalog file")
		}
	}
	return nil
}

func regularFile(path string) bool {
	st, e := os.Stat(path)
	return e == nil && st.Mode().IsRegular()
}

// checkFolder checks the entries of dir, a folder at or below owner, and of
// the folders below it. rules are the ignore rules for what dir holds.
// It adds the catalog files it finds to present. Network mounts answer for a
// file just listed from a cache that lasts about a second, so each is looked
// at here rather than after the whole walk.
func (s *Scan) checkFolder(owner, dir string, rules []ignoreRules, known map[string]siloapi.Membership, present map[string]bool) error {
	entries, e := s.ReadDir(dir)
	if e != nil {
		return e
	}
	for _, d := range entries {
		path := filepath.Join(dir, d.Name())
		if skipped(d.Name(), d.IsDir()) || ignored(rules, path, d.IsDir()) {
			continue
		}
		if d.IsDir() {
			own, skip, e := s.readRules(rules, path)
			if e != nil {
				return e
			}
			if skip {
				continue
			}
			s.real[path] = true
			if e := s.checkFolder(owner, path, own, known, present); e != nil {
				return e
			}
			continue
		}
		if _, ok := known[path]; ok {
			// Symlinked catalog media is common with debrid and rclone
			// libraries. Themes are written only beneath theme-music
			// through a rooted descriptor, so these links are never followed.
			if regularFile(path) {
				present[path] = true
			}
			continue
		}
		if d.Type()&os.ModeSymlink != 0 {
			rel, _ := filepath.Rel(owner, path)
			return &UnknownSymlinkError{Rel: rel}
		}
		if video(path) {
			return errUnknownVideo
		}
	}
	return nil
}
