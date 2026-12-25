package destinations

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/crowquillx/silo-theme-songs/pkg/siloapi"
)

var seeds = flag.Int("seeds", 160, "random trees TestScanMatchesOldRules compares")

// Whatever the folders hold, seasons that share a scan get the destinations
// and refusals that reading the folders for each season gave.
func TestScanMatchesOldRules(t *testing.T) {
	var mu sync.Mutex
	results, covered := map[string]int{}, map[string]int{}
	const shards = 8
	t.Run("trees", func(t *testing.T) {
		for shard := range shards {
			t.Run(fmt.Sprint(shard), func(t *testing.T) {
				t.Parallel()
				base := t.TempDir()
				for seed := shard; seed < *seeds; seed += shards {
					result, features := compareTree(t, seed, filepath.Join(base, fmt.Sprint(seed)))
					mu.Lock()
					for _, v := range result {
						results[v]++
					}
					for _, v := range features {
						covered[v]++
					}
					mu.Unlock()
				}
			})
		}
	})
	t.Logf("results %v, accepted with %v", results, covered)
	for _, result := range []string{"accepted", "unknown video beneath media owner", "symlink found beneath media owner", "missing or offline catalog file", "media owner is excluded by Silo's ignore files", "unreadable folder"} {
		if results[result] == 0 {
			t.Errorf("no tree gave %q", result)
		}
	}
	for _, feature := range []string{"override", "mapping", "copies", "several destinations"} {
		if covered[feature] == 0 {
			t.Errorf("no accepted tree had %s", feature)
		}
	}
}

// compareTree returns each target's result, and what the accepted ones had.
func compareTree(t *testing.T, seed int, dir string) (results, covered []string) {
	tree := randomTree(t, rand.New(rand.NewSource(int64(seed))), dir)
	defer func() {
		tree.unlock()
		if e := os.RemoveAll(dir); e != nil {
			t.Error(e)
		}
	}()
	scan := tree.policy.Scan(tree.inv, tree.item)
	for _, season := range tree.targets {
		want, wantErrs := oldResolve(tree.policy, tree.inv, tree.item, season)
		for way, resolve := range map[string]func() ([]Destination, error){
			"shared": func() ([]Destination, error) { return scan.Resolve(season) },
			"fresh":  func() ([]Destination, error) { return tree.policy.Resolve(tree.inv, tree.item, season) },
		} {
			got, err := resolve()
			same := err == nil && wantErrs == nil && reflect.DeepEqual(got, want)
			for _, w := range wantErrs {
				same = same || err != nil && err.Error() == w.Error() && reflect.TypeOf(err) == reflect.TypeOf(w)
			}
			if !same {
				t.Fatalf("seed %d, %s, season %+v: got %+v, %v; want %+v, %v", seed, way, season, got, err, want, wantErrs)
			}
		}
		for _, d := range want {
			for _, dir := range []string{d.LocalPath, filepath.Join(d.LocalPath, "theme-music")} {
				if got, want := listing(scan.ReadDir(dir)), listing(os.ReadDir(dir)); !slices.Equal(got, want) {
					t.Fatalf("seed %d: ReadDir(%s) = %v, want %v", seed, dir, got, want)
				}
			}
		}
		if wantErrs != nil {
			result, _, _ := strings.Cut(wantErrs[0].Error(), ":")
			if strings.HasPrefix(result, "open ") {
				result = "unreadable folder"
			}
			results = append(results, result)
			continue
		}
		results = append(results, "accepted")
		covered = append(covered, tree.features...)
		if len(want) > 1 {
			covered = append(covered, "several destinations")
		}
	}
	return results, covered
}

func listing(entries []fs.DirEntry, e error) []string {
	names := []string{fmt.Sprint(e == nil, errors.Is(e, fs.ErrNotExist))}
	for _, d := range entries {
		names = append(names, d.Name()+" "+d.Type().String())
	}
	return names
}

type tree struct {
	policy   Policy
	inv      siloapi.Inventory
	item     siloapi.Item
	targets  []*siloapi.Season
	features []string
	locked   []string // files and folders without read permission
}

func (tr *tree) unlock() {
	for _, path := range tr.locked {
		os.Chmod(path, 0755)
	}
}

// randomTree makes a series on disk below base, in one or more copies, with
// odd files, ignore files, path mappings and destination overrides.
func randomTree(t *testing.T, r *rand.Rand, base string) *tree {
	t.Helper()
	must := func(e error) {
		if e != nil {
			t.Fatal(e)
		}
	}
	chance := func(p float64) bool { return r.Float64() < p }
	pick := func(v ...string) string { return v[r.Intn(len(v))] }
	put := func(path, text string) {
		// The path, or one above it, can already be something else. The tree
		// is as good without the file.
		os.MkdirAll(filepath.Dir(path), 0755)
		os.WriteFile(path, []byte(text), 0644)
	}
	tr := &tree{item: siloapi.Item{ID: "show", Type: "series"}}
	store := filepath.Join(base, "store")
	must(os.MkdirAll(store, 0755))
	libs := []string{filepath.Join(base, "lib")}
	if chance(.3) {
		libs = append(libs, filepath.Join(base, "lib2"))
	}
	// server gives the path Silo knows a local path by.
	server := func(local string) string { return local }
	if chance(.4) {
		tr.features = append(tr.features, "mapping")
		server = func(local string) string {
			rel, e := filepath.Rel(base, local)
			must(e)
			return filepath.Join("/srv/media", rel)
		}
		for _, lib := range libs {
			tr.policy.Mounts = append(tr.policy.Mounts, Mount{Server: server(lib), Local: lib})
		}
		if chance(.3) { // a mapping inside another
			tr.policy.Mounts = append(tr.policy.Mounts, Mount{Server: server(filepath.Join(libs[0], "Show")), Local: filepath.Join(libs[0], "Show")})
		}
	}
	tr.policy.AllowedRoots = libs
	tr.policy.FlatFallback = chance(.5)
	tr.policy.Overrides = map[string]string{}
	tr.inv = siloapi.Inventory{Library: siloapi.Library{ID: "1", Type: "series"}, Refusals: map[string]string{}, Unmatched: map[string][]siloapi.File{}}
	for _, lib := range libs {
		must(os.MkdirAll(lib, 0755))
		tr.inv.Library.Paths = append(tr.inv.Library.Paths, server(lib))
	}

	seasons := 1 + r.Intn(3)
	var dirs []string
	addCopy := func(show string) {
		dirs = append(dirs, show)
		flat := seasons == 1 && chance(.3)
		for s := 1; s <= seasons; s++ {
			if s > 1 && chance(.15) {
				continue // this copy lacks the season
			}
			seasonDir := filepath.Join(show, fmt.Sprintf(pick("Season %02d", "season %d", "Season.%d"), s))
			if flat {
				seasonDir = show
			}
			nested := !flat && chance(.2)
			dirs = append(dirs, seasonDir)
			for ep := 1; ep <= 1+r.Intn(3); ep++ {
				dir := seasonDir
				if nested {
					dir = filepath.Join(seasonDir, fmt.Sprint("Episode ", ep))
					dirs = append(dirs, dir)
				}
				path := filepath.Join(dir, fmt.Sprintf("e%d.mkv", ep))
				must(os.MkdirAll(dir, 0755))
				switch {
				case chance(.1):
					target := filepath.Join(store, fmt.Sprint(len(tr.inv.Files)))
					if !chance(.1) { // else dangling
						put(target, "video")
					}
					must(os.Symlink(target, path))
				case chance(.01): // missing
				case chance(.01):
					must(os.MkdirAll(path, 0755))
				default:
					put(path, "video")
				}
				season := s
				if chance(.005) {
					season = 9
				}
				tr.inv.Files = append(tr.inv.Files, siloapi.Membership{File: siloapi.File{ID: fmt.Sprint(len(tr.inv.Files)), LibraryID: "1", Path: server(path), ObservedRoot: server(show)}, ItemID: "show", Kind: "series", Season: season, Episode: ep})
			}
		}
	}
	addCopy(filepath.Join(libs[0], "Show"))
	if len(libs) > 1 {
		tr.features = append(tr.features, "copies")
		addCopy(filepath.Join(libs[1], "Show"))
	}
	if chance(.2) {
		tr.features = append(tr.features, "copies")
		addCopy(filepath.Join(libs[0], "Show 1080p"))
	}
	if chance(.25) {
		// A show one folder deeper needs an override, which each target has
		// a key of its own for.
		tr.features = append(tr.features, "override")
		group := filepath.Join(libs[0], "Group")
		show := filepath.Join(group, "Show")
		addCopy(show)
		for s := -1; s <= seasons; s++ {
			if chance(.9) {
				tr.policy.Overrides[fmt.Sprintf("1/show/%d/%s", s, server(group))] = server(show)
			}
		}
		if chance(.2) {
			dirs = append(dirs, group)
		}
	}
	if seasons == 1 && chance(.3) {
		// The item's and the season's owners then lie inside each other.
		show := filepath.Join(libs[0], "Show")
		tr.policy.Overrides["1/show/1/"+server(show)] = filepath.Dir(tr.inv.Files[0].Path)
	}

	for range r.Intn(4) {
		dirs = append(dirs, filepath.Join(pick(dirs...), pick("Extras", "theme-music", "Theme-Music", ".hidden", "@eaDir", "deep", "BDMV/STREAM")))
	}
	for range r.Intn(4) {
		put(filepath.Join(pick(dirs...), pick("a.srt", "theme.mp3", "._x.mkv", "poster.jpg", "1.m2ts", "theme-music")), "x")
	}
	if chance(.25) {
		put(filepath.Join(pick(dirs...), pick("unknown.mkv", "b.ts", "c.sample.mkv", "keep.MP4")), "x")
	}
	if chance(.1) {
		dir := pick(dirs...)
		os.MkdirAll(dir, 0755)
		os.Symlink(store, filepath.Join(dir, pick("link", "link.mkv", ".link", "theme-music", ".nomedia", ".ignore")))
	}
	if chance(.4) {
		for range 1 + r.Intn(3) {
			dir := pick(dirs...)
			if chance(.1) {
				dir = libs[0]
			}
			name := filepath.Join(dir, pick(".nomedia", ".ignore", ".ignore", ".siloignore", ".siloignore", ".NOMEDIA", ".Ignore"))
			if chance(.05) {
				os.MkdirAll(name, 0755)
				continue
			}
			put(name, pick("", "# comment\n", "*.sample.mkv\n", "Extras/\n", "/Extras\n", "*.mkv\n!keep.mkv\n", "!unknown.mkv\n", "**/deep/*\n", "[\n", "deep\n", "Show/Extras\n", "unknown.mkv\n", "*/unknown.mkv\n"))
			if chance(.05) {
				// The name can be a symlink to a folder, which chmod follows.
				if os.Chmod(name, 0) == nil {
					tr.locked = append(tr.locked, name)
				}
			}
		}
	}
	if chance(.1) {
		path := filepath.Join(pick(dirs...), pick("old.mkv", ".old.mkv"))
		if chance(.3) {
			put(path, "x")
		}
		tr.inv.Unmatched["show"] = []siloapi.File{{ID: "u", LibraryID: "1", Path: server(path)}}
	}
	if chance(.1) {
		// A folder can refuse to be listed, or be listed but not entered.
		dir := pick(dirs...)
		if os.Chmod(dir, []os.FileMode{0311, 0644}[r.Intn(2)]) == nil {
			tr.locked = append(tr.locked, dir)
		}
	}

	tr.targets = []*siloapi.Season{nil}
	for s := 1; s <= seasons; s++ {
		tr.targets = append(tr.targets, &siloapi.Season{ID: fmt.Sprint("s", s), Number: s})
	}
	r.Shuffle(len(tr.targets), func(i, j int) { tr.targets[i], tr.targets[j] = tr.targets[j], tr.targets[i] })
	return tr
}

// A scan answers from what it read until Reset. Policy.Resolve, the proof
// before publishing, always sees the folders as they are.
func TestScanIsNoProofAfterAChange(t *testing.T) {
	season := func(n int) *siloapi.Season { return &siloapi.Season{ID: fmt.Sprint("s", n), Number: n} }
	for name, change := range map[string]func(show string) error{
		"unknown video":     func(show string) error { return os.WriteFile(filepath.Join(show, "Season 02", "new.mkv"), nil, 0644) },
		"catalog file gone": func(show string) error { return os.Remove(filepath.Join(show, "Season 02", "b.mkv")) },
		"symlink":           func(show string) error { return os.Symlink(show, filepath.Join(show, "link")) },
		"ignore file":       func(show string) error { return os.WriteFile(filepath.Join(show, ".nomedia"), nil, 0644) },
	} {
		t.Run(name, func(t *testing.T) {
			p, inv, item := fixture(t)
			scan := p.Scan(inv, item)
			if _, e := scan.Resolve(season(1)); e != nil {
				t.Fatal(e)
			}
			if e := change(filepath.Join(p.AllowedRoots[0], "Show")); e != nil {
				t.Fatal(e)
			}
			if _, e := scan.Resolve(season(2)); e != nil {
				t.Fatalf("read the folders again: %v", e)
			}
			if _, e := p.Resolve(inv, item, season(2)); e == nil {
				t.Fatal("the proof before publishing missed the change")
			}
			scan.Reset()
			if _, e := scan.Resolve(season(2)); e == nil {
				t.Fatal("Reset kept what was read")
			}
		})
	}
}

// A folder that lists but cannot be entered could hide an ignore file that
// was not there to list, so it is refused as when each file was looked for.
func TestFolderThatCannotBeEntered(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can enter every folder")
	}
	for _, name := range []string{"", "a.txt"} {
		p, inv, item := fixture(t)
		dir := filepath.Join(p.AllowedRoots[0], "Show", "Extras")
		if e := os.Mkdir(dir, 0755); e != nil {
			t.Fatal(e)
		}
		if name != "" {
			if e := os.WriteFile(filepath.Join(dir, name), nil, 0644); e != nil {
				t.Fatal(e)
			}
		}
		if e := os.Chmod(dir, 0644); e != nil {
			t.Fatal(e)
		}
		_, e := p.Resolve(inv, item, nil)
		os.Chmod(dir, 0755)
		if !errors.Is(e, fs.ErrPermission) || !strings.HasPrefix(e.Error(), "read .nomedia: ") {
			t.Errorf("folder holding %q: %v", name, e)
		}
	}
}

// Storage that fails for one season is asked again for the next.
func TestScanRetriesFailedReads(t *testing.T) {
	p, inv, item := fixture(t)
	season := siloapi.Season{ID: "s1", Number: 1}
	video := inv.Files[1].Path
	if e := os.Rename(video, video+".away"); e != nil {
		t.Fatal(e)
	}
	scan := p.Scan(inv, item)
	if _, e := scan.Resolve(&season); e == nil {
		t.Fatal("accepted a missing catalog file")
	}
	if e := os.Rename(video+".away", video); e != nil {
		t.Fatal(e)
	}
	if _, e := scan.Resolve(&season); e != nil {
		t.Fatalf("kept a failed read: %v", e)
	}
}

// Refusals are kept too, so an item stays refused until the next scan.
func TestScanKeepsRefusals(t *testing.T) {
	p, inv, item := fixture(t)
	video := filepath.Join(p.AllowedRoots[0], "Show", "new.mkv")
	if e := os.WriteFile(video, nil, 0644); e != nil {
		t.Fatal(e)
	}
	scan := p.Scan(inv, item)
	if _, e := scan.Resolve(nil); e != errUnknownVideo {
		t.Fatal(e)
	}
	if e := os.Remove(video); e != nil {
		t.Fatal(e)
	}
	if _, e := scan.Resolve(nil); e != errUnknownVideo {
		t.Fatalf("read the folders again: %v", e)
	}
	scan.Reset()
	if _, e := scan.Resolve(nil); e != nil {
		t.Fatal(e)
	}
}

// An override can name a file, which is no folder to list.
func TestOwnerThatIsAFile(t *testing.T) {
	p, inv, _ := fixture(t)
	show := filepath.Join(p.AllowedRoots[0], "Show")
	inv.Files = inv.Files[:1]
	inv.Files[0].ItemID, inv.Files[0].ObservedRoot = "movie", filepath.Dir(inv.Files[0].Path)
	item := siloapi.Item{ID: "movie", Type: "movie"}
	p.Overrides = map[string]string{"1/movie/-1/" + show: inv.Files[0].Path}
	_, want := oldResolve(p, inv, item, nil)
	if _, e := p.Resolve(inv, item, nil); e == nil || len(want) != 1 || e.Error() != want[0].Error() {
		t.Fatalf("got %v, want %v", e, want)
	}
}

// Some filesystems find .nomedia when the folder lists .NOMEDIA, so a listing
// rules a name out only when no entry matches it in any case.
func TestListedIgnoresCase(t *testing.T) {
	dir := t.TempDir()
	if e := os.WriteFile(filepath.Join(dir, ".NoMedia"), nil, 0644); e != nil {
		t.Fatal(e)
	}
	entries, e := os.ReadDir(dir)
	if e != nil {
		t.Fatal(e)
	}
	if !listed(entries, noMediaFile) || listed(entries, ignoreFile) {
		t.Fatal("wrong names found in the listing")
	}
}
