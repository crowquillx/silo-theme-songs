package destinations

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/crowquillx/silo-theme-songs/pkg/siloapi"
)

// oldResolve is Resolve as it was when each season read the folders again,
// kept to compare Scan with. Resolve reports whichever copy's error it meets
// first, in map order, so this returns the error of every copy.
func oldResolve(p Policy, inv siloapi.Inventory, item siloapi.Item, season *siloapi.Season) ([]Destination, []error) {
	if e := p.Validate(); e != nil {
		return nil, []error{e}
	}
	if len(p.AllowedRoots) == 0 {
		return nil, []error{errors.New("allowed writable roots are required")}
	}
	if reason := inv.Refusals[item.ID]; reason != "" {
		return nil, []error{errors.New(reason)}
	}
	for _, f := range inv.Unmatched[item.ID] {
		// Silo versions that cataloged hidden files can still list them.
		if skippedBelow(inv.Library.Paths, f.Path) {
			continue
		}
		// Silo keeps rows for deleted files, such as a release replaced by an
		// upgrade. A file that is gone cannot be an extra in the folder.
		if local, e := p.Local(f.Path); e == nil {
			if _, e = os.Lstat(local); errors.Is(e, fs.ErrNotExist) {
				continue
			}
		}
		return nil, []error{fmt.Errorf("unclassified file or extra cannot be excluded reliably: %s", filepath.Base(f.Path))}
	}
	groups := map[string][]siloapi.Membership{}
	seriesSeasons := map[int]bool{}
	for _, f := range inv.Files {
		if f.ItemID != item.ID {
			continue
		}
		if item.Type == "series" {
			seriesSeasons[f.Season] = true
		}
		root := ""
		for _, r := range inv.Library.Paths {
			if Within(r, f.Path) && len(r) > len(root) {
				root = r
			}
		}
		if root == "" {
			return nil, []error{errors.New("file outside configured library roots")}
		}
		rel, _ := filepath.Rel(root, f.Path)
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) < 2 {
			return nil, []error{errors.New("flat library files have no dedicated owner directory")}
		}
		owner := filepath.Join(root, parts[0])
		// Keys are library/item/season/copy; -1 denotes a series/movie root.
		sn := -1
		if season != nil {
			sn = season.Number
		}
		key := fmt.Sprintf("%s/%s/%d/%s", inv.Library.ID, item.ID, sn, owner)
		if override := p.Overrides[key]; override != "" {
			if !cleanAbs(override) || override == root || !Within(root, override) || !Within(override, f.Path) {
				return nil, []error{errors.New("invalid destination override")}
			}
			owner = override
		}
		groups[owner] = append(groups[owner], f)
	}
	if len(groups) == 0 {
		return nil, []error{errors.New("no local primary media files")}
	}
	var result []Destination
	var errs []error
	for root, files := range groups {
		d, e := oldCopy(p, inv, item, season, root, files, seriesSeasons)
		if e != nil {
			errs = append(errs, e)
		} else if d != nil {
			result = append(result, *d)
		}
	}
	if errs != nil {
		return nil, errs
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ServerPath < result[j].ServerPath })
	return result, nil
}

// oldCopy checks one copy of the item.
func oldCopy(p Policy, inv siloapi.Inventory, item siloapi.Item, season *siloapi.Season, root string, files []siloapi.Membership, seriesSeasons map[int]bool) (*Destination, error) {
	local, e := p.Local(root)
	if e != nil {
		return nil, e
	}
	if e = CheckLocal(local); e != nil {
		return nil, e
	}
	known := map[string]siloapi.Membership{}
	for _, f := range inv.Files {
		if Within(root, f.Path) {
			if f.ItemID != item.ID {
				return nil, errors.New("owner directory contains another catalog item")
			}
			l, e := p.Local(f.Path)
			if e != nil {
				return nil, e
			}
			known[l] = f
		}
	}
	seasons := map[int]bool{}
	episodeDirs := map[string]int{}
	var target string
	ownerID := item.ID
	sn := -1
	fallback := false
	for _, f := range files {
		rel, _ := filepath.Rel(root, f.Path)
		parts := strings.Split(rel, string(filepath.Separator))
		parent := filepath.Dir(f.Path)
		if f.ObservedRoot == "" || !(f.ObservedRoot == root || f.ObservedRoot == parent || (len(parts) > 2 && f.ObservedRoot == filepath.Join(root, parts[0]))) {
			return nil, errors.New("missing or conflicting observed root evidence")
		}
		if item.Type == "movie" && len(parts) != 2 && len(parts) != 1 {
			return nil, errors.New("unsupported movie directory layout")
		}
		if item.Type == "movie" && len(parts) == 2 {
			return nil, errors.New("nested movie versions require a supported scanner contract")
		}
		if item.Type == "series" {
			seasons[f.Season] = true
			if len(parts) > 1 {
				n, ok := seasonNumber(parts[0])
				if !ok || len(parts) > 3 {
					return nil, errors.New("unsupported series layout")
				}
				if n != f.Season {
					return nil, errors.New("season folder disagrees with catalog membership")
				}
				if len(parts) == 3 {
					dir := filepath.Join(root, parts[0], parts[1])
					if episode, ok := episodeDirs[dir]; ok && episode != f.Episode {
						return nil, errors.New("episode directory contains multiple catalog episodes")
					}
					episodeDirs[dir] = f.Episode
				}
			}
		}
		if season != nil && f.Season == season.Number && len(parts) > 1 {
			dir := filepath.Join(root, parts[0])
			if target != "" && target != dir {
				return nil, errors.New("season has multiple competing directories in one copy")
			}
			target = dir
		}
	}
	rules, excluded, e := oldOwnerRules(localLibraryRoot(inv.Library.Paths, root, local), local)
	if e != nil {
		return nil, e
	}
	if excluded {
		return nil, errors.New("media owner is excluded by Silo's ignore files")
	}
	folders := map[string][]ignoreRules{local: rules}
	if e = filepath.WalkDir(local, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path != local {
			if skipped(d.Name(), d.IsDir()) || ignored(folders[filepath.Dir(path)], path, d.IsDir()) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				own, skip, err := oldFolderRules(folders[filepath.Dir(path)], path)
				if err != nil {
					return err
				}
				if skip {
					return filepath.SkipDir
				}
				folders[path] = own
			}
		}
		if d.Type()&os.ModeSymlink != 0 {
			// Symlinked catalog media is common with debrid and rclone
			// libraries. Themes are written only beneath theme-music
			// through a rooted descriptor, so these links are never followed.
			if _, ok := known[path]; ok {
				return nil
			}
			rel, _ := filepath.Rel(local, path)
			return &UnknownSymlinkError{Rel: rel}
		}
		if d.IsDir() {
			return nil
		}
		if video(path) {
			if _, ok := known[path]; !ok {
				return errors.New("unknown video beneath media owner")
			}
		}
		return nil
	}); e != nil {
		return nil, e
	}
	for path := range known {
		st, e := os.Stat(path)
		if e != nil || !st.Mode().IsRegular() {
			return nil, errors.New("missing or offline catalog file")
		}
	}
	if season != nil {
		sn = season.Number
		ownerID = season.ID
		if !seasons[sn] {
			return nil, nil
		}
		if target == "" {
			if !p.FlatFallback || sn == 0 || len(seriesSeasons) != 1 || !seriesSeasons[sn] || len(seasons) != 1 {
				return nil, errors.New("season has no exclusive directory")
			}
			target = root
			ownerID = item.ID
			fallback = true
		}
		for _, f := range files {
			if Within(target, f.Path) && f.Season != sn {
				return nil, errors.New("season destination contains another season")
			}
		}
	} else {
		target = root
	}
	loc, e := p.Local(target)
	if e != nil {
		return nil, e
	}
	if e = CheckLocal(loc); e != nil {
		return nil, e
	}
	if e = syscall.Access(loc, 2); e != nil {
		return nil, errors.New("theme destination is not writable")
	}
	sort.Slice(files, func(i, j int) bool { return files[i].ID < files[j].ID })
	b, _ := json.Marshal(files)
	hash := sha256.Sum256(b)
	return &Destination{inv.Library.ID, item.ID, ownerID, sn, target, loc, root, hex.EncodeToString(hash[:]), fallback}, nil
}

func oldFolderRules(inherited []ignoreRules, dir string) (rules []ignoreRules, skip bool, err error) {
	read := func(name string) (string, bool, error) {
		p := filepath.Join(dir, name)
		st, e := os.Lstat(p)
		if errors.Is(e, fs.ErrNotExist) {
			return "", false, nil
		}
		if e != nil {
			return "", false, fmt.Errorf("read %s: %w", name, e)
		}
		if !st.Mode().IsRegular() {
			return "", false, nil
		}
		b, e := os.ReadFile(p)
		if e != nil {
			return "", false, fmt.Errorf("read %s: %w", name, e)
		}
		return string(b), true, nil
	}
	if _, ok, e := read(noMediaFile); e != nil || ok {
		return inherited, ok, e
	}
	own := ignoreRules{dir: dir}
	text, ok, e := read(ignoreFile)
	if e != nil {
		return inherited, false, e
	}
	if ok {
		if own.git = parseGitPatterns(text); len(own.git) == 0 {
			return inherited, true, nil
		}
	}
	text, _, e = read(siloIgnoreFile)
	if e != nil {
		return inherited, false, e
	}
	own.globs = patternLines(text)
	if len(own.git) == 0 && len(own.globs) == 0 {
		return inherited, false, nil
	}
	// Copy so sibling folders never share an appended backing array.
	rules = append(append(make([]ignoreRules, 0, len(inherited)+1), inherited...), own)
	return rules, false, nil
}

func oldOwnerRules(libraryRoot, owner string) (rules []ignoreRules, skip bool, err error) {
	if !Within(libraryRoot, owner) {
		return nil, false, nil
	}
	rel, _ := filepath.Rel(libraryRoot, owner)
	dir := libraryRoot
	parts := []string{}
	if rel != "." {
		parts = strings.Split(rel, string(filepath.Separator))
	}
	for i := 0; ; i++ {
		if rules, skip, err = oldFolderRules(rules, dir); err != nil || skip {
			return rules, skip, err
		}
		if i == len(parts) {
			return rules, false, nil
		}
		dir = filepath.Join(dir, parts[i])
		if skipped(parts[i], true) || ignored(rules, dir, true) {
			return rules, true, nil
		}
	}
}
