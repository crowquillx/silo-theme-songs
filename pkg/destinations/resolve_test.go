package destinations

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crowquillx/silo-theme-songs/pkg/siloapi"
)

func fixture(t *testing.T) (Policy, siloapi.Inventory, siloapi.Item) {
	t.Helper()
	root := t.TempDir()
	show := filepath.Join(root, "Show")
	var files []siloapi.Membership
	for i, name := range []string{"Season 01/a.mkv", "Season 02/b.mkv"} {
		path := filepath.Join(show, name)
		put(t, path, "video")
		files = append(files, siloapi.Membership{File: siloapi.File{ID: name, LibraryID: "1", Path: path, ObservedRoot: show}, ItemID: "show", Kind: "series", Season: i + 1, SeasonID: name})
	}
	return Policy{AllowedRoots: []string{root}}, siloapi.Inventory{Library: siloapi.Library{ID: "1", Type: "series", Paths: []string{root}}, Files: files, Refusals: map[string]string{}}, siloapi.Item{ID: "show", Type: "series"}
}

// put writes a file and creates its folder.
func put(t *testing.T, path, content string) {
	t.Helper()
	if e := os.MkdirAll(filepath.Dir(path), 0755); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(path, []byte(content), 0644); e != nil {
		t.Fatal(e)
	}
}
func TestSeparateSeasonsAndUnknownVideo(t *testing.T) {
	p, inv, item := fixture(t)
	s := siloapi.Season{ID: "s2", Number: 2}
	d, e := p.Resolve(inv, item, &s)
	if e != nil || len(d) != 1 || d[0].OwnerID != "s2" || filepath.Base(d[0].LocalPath) != "Season 02" {
		t.Fatalf("%+v %v", d, e)
	}
	os.WriteFile(filepath.Join(filepath.Dir(d[0].LocalPath), "unknown.mkv"), nil, 0644)
	if _, e = p.Resolve(inv, item, &s); e == nil {
		t.Fatal("accepted unknown video")
	}
}
func TestForeignItemAndWrongSeason(t *testing.T) {
	for _, foreign := range []bool{true, false} {
		p, inv, item := fixture(t)
		if foreign {
			inv.Files[1].ItemID = "other"
		} else {
			inv.Files[1].Season = 8
		}
		if _, e := p.Resolve(inv, item, nil); e == nil {
			t.Fatal("accepted conflicting ownership")
		}
	}
}
func TestMountBoundariesAndSymlinks(t *testing.T) {
	root := t.TempDir()
	p := Policy{AllowedRoots: []string{root}, Mounts: []Mount{{"/media", root}}}
	if _, e := p.Local("/media-other/show"); e == nil {
		t.Fatal("prefix escaped")
	}
	if e := os.Symlink(t.TempDir(), filepath.Join(root, "show")); e != nil {
		t.Fatal(e)
	}
	if e := CheckLocal(filepath.Join(root, "show")); e == nil {
		t.Fatal("accepted symlink")
	}
	p.Mounts = append(p.Mounts, Mount{"/media/anime", filepath.Join(root, "elsewhere")})
	if e := p.Validate(); e == nil {
		t.Fatal("accepted inconsistent reverse mapping")
	}
}
func TestExplicitMappingsRequireCoverageIncludingLocalPaths(t *testing.T) {
	root := t.TempDir()
	p := Policy{AllowedRoots: []string{root}, Mounts: []Mount{{Server: "/server", Local: filepath.Join(root, "mapped")}}}
	if _, e := p.Local(filepath.Join(root, "mapped", "Show")); e == nil {
		t.Fatal("accepted implicit identity alias of a mapped destination")
	}
	if got, e := p.Local("/server/Show"); e != nil || got != filepath.Join(root, "mapped", "Show") {
		t.Fatalf("explicit translation = %q, %v", got, e)
	}
	p.Mounts = append(p.Mounts, Mount{Server: filepath.Join(root, "direct"), Local: filepath.Join(root, "direct")})
	if e := p.Validate(); e != nil {
		t.Fatal(e)
	}
	if got, e := p.Local(filepath.Join(root, "direct", "Show")); e != nil || got != filepath.Join(root, "direct", "Show") {
		t.Fatalf("explicit identity translation = %q, %v", got, e)
	}
	if _, e := p.Local(filepath.Join(root, "mapped", "Show")); e == nil {
		t.Fatal("identity mapping outside its declared prefix was accepted")
	}
}
func TestFlatFallbackRequiresOneRegularSeason(t *testing.T) {
	p, inv, item := fixture(t)
	show := filepath.Dir(filepath.Dir(inv.Files[0].Path))
	for i := range inv.Files {
		old := inv.Files[i].Path
		path := filepath.Join(show, filepath.Base(old))
		if e := os.Rename(old, path); e != nil {
			t.Fatal(e)
		}
		inv.Files[i].Path = path
	}
	s := siloapi.Season{ID: "s1", Number: 1}
	p.FlatFallback = true
	if _, e := p.Resolve(inv, item, &s); e == nil {
		t.Fatal("mixed-season fallback accepted")
	}
	inv.Files[1].Season = 1
	d, e := p.Resolve(inv, item, &s)
	if e != nil || len(d) != 1 || !d[0].Fallback || d[0].OwnerID != item.ID {
		t.Fatalf("%+v %v", d, e)
	}
	inv.Files[0].Season = 0
	inv.Files[1].Season = 0
	s.Number = 0
	if _, e := p.Resolve(inv, item, &s); e == nil {
		t.Fatal("specials fallback accepted")
	}
}
func TestFlatFallbackChecksAllSeriesCopies(t *testing.T) {
	root := t.TempDir()
	inv := siloapi.Inventory{Library: siloapi.Library{ID: "lib", Type: "series", Paths: []string{root}}, Refusals: map[string]string{}}
	item := siloapi.Item{ID: "show", Type: "series"}
	for i, copy := range []string{"Copy A", "Copy B"} {
		owner := filepath.Join(root, copy)
		path := filepath.Join(owner, "episode.mkv")
		put(t, path, "video")
		inv.Files = append(inv.Files, siloapi.Membership{File: siloapi.File{ID: copy, LibraryID: "lib", Path: path, ObservedRoot: owner}, ItemID: item.ID, Kind: "series", Season: i + 1, Episode: 1})
	}
	p := Policy{AllowedRoots: []string{root}, FlatFallback: true}
	s := siloapi.Season{ID: "season-1", Number: 1}
	if _, e := p.Resolve(inv, item, &s); e == nil {
		t.Fatal("accepted flat season 1 although copy B has season 2")
	}
	inv.Files[1].Season = 1
	if got, e := p.Resolve(inv, item, &s); e != nil || len(got) != 2 || !got[0].Fallback || !got[1].Fallback {
		t.Fatalf("same-season copies should each use flat fallback: %+v %v", got, e)
	}
	inv.Files[1].Season = 0
	if _, e := p.Resolve(inv, item, &s); e == nil {
		t.Fatal("accepted flat season with specials in another copy")
	}
}

func TestNestedEpisodeDirectoryHasOneEpisodeIdentity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		dirs      []string
		episodes  []int
		wantError bool
	}{
		{"separate episode directories", []string{"Episode 1", "Episode 2"}, []int{1, 2}, false},
		{"multiple files for one episode", []string{"Episode 1", "Episode 1"}, []int{1, 1}, false},
		{"release pack mixes episodes", []string{"Release Pack", "Release Pack"}, []int{1, 2}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			owner := filepath.Join(root, "Show")
			seasonPath := filepath.Join(owner, "Season 01")
			inv := siloapi.Inventory{Library: siloapi.Library{ID: "lib", Type: "series", Paths: []string{root}}, Refusals: map[string]string{}}
			for i, dir := range tc.dirs {
				path := filepath.Join(seasonPath, dir, string(rune('a'+i))+".mkv")
				put(t, path, "video")
				inv.Files = append(inv.Files, siloapi.Membership{File: siloapi.File{ID: path, LibraryID: "lib", Path: path, ObservedRoot: seasonPath}, ItemID: "show", Kind: "series", Season: 1, Episode: tc.episodes[i]})
			}
			p := Policy{AllowedRoots: []string{root}}
			dest, e := p.Resolve(inv, siloapi.Item{ID: "show", Type: "series"}, &siloapi.Season{ID: "season-1", Number: 1})
			if (e != nil) != tc.wantError {
				t.Fatalf("destinations=%+v error=%v, want error=%v", dest, e, tc.wantError)
			}
			if !tc.wantError && (len(dest) != 1 || dest[0].LocalPath != seasonPath) {
				t.Fatalf("wrong season destination: %+v", dest)
			}
		})
	}
}
func TestSymlinkedCatalogMediaIsAllowed(t *testing.T) {
	p, inv, item := fixture(t)
	store := t.TempDir()
	for i := range inv.Files {
		path := inv.Files[i].Path
		target := filepath.Join(store, filepath.Base(path))
		if e := os.Rename(path, target); e != nil {
			t.Fatal(e)
		}
		if e := os.Symlink(target, path); e != nil {
			t.Fatal(e)
		}
	}
	s := siloapi.Season{ID: "s2", Number: 2}
	d, e := p.Resolve(inv, item, &s)
	if e != nil || len(d) != 1 {
		t.Fatalf("refused symlinked catalog media: %+v %v", d, e)
	}
	season := d[0].LocalPath
	extra := filepath.Join(season, "notes.txt")
	if e := os.Symlink(filepath.Join(store, "a.mkv"), extra); e != nil {
		t.Fatal(e)
	}
	var link *UnknownSymlinkError
	if _, e := p.Resolve(inv, item, &s); !errors.As(e, &link) || link.Rel != filepath.Join("Season 02", "notes.txt") || e.Error() != "symlink found beneath media owner: Season 02/notes.txt" {
		t.Fatalf("unknown symlink: %v", e)
	}
	os.Remove(extra)
	if e := os.Symlink(store, filepath.Join(season, "theme-music")); e != nil {
		t.Fatal(e)
	}
	if _, e := p.Resolve(inv, item, &s); e == nil {
		t.Fatal("accepted a symlinked theme-music directory")
	}
	os.Remove(filepath.Join(season, "theme-music"))
	os.Remove(filepath.Join(store, "b.mkv"))
	if _, e := p.Resolve(inv, item, &s); e == nil {
		t.Fatal("accepted a dangling catalog symlink")
	}
}
func TestSpecialsFolderIsSeasonZero(t *testing.T) {
	p, inv, item := fixture(t)
	show := filepath.Dir(filepath.Dir(inv.Files[0].Path))
	path := filepath.Join(show, "Specials", "s0.mkv")
	put(t, path, "video")
	inv.Files = append(inv.Files, siloapi.Membership{File: siloapi.File{ID: "s0", LibraryID: "1", Path: path, ObservedRoot: show}, ItemID: "show", Kind: "series", Season: 0, SeasonID: "s0"})
	d, e := p.Resolve(inv, item, &siloapi.Season{ID: "s0", Number: 0})
	if e != nil || len(d) != 1 || filepath.Base(d[0].LocalPath) != "Specials" {
		t.Fatalf("specials: %+v %v", d, e)
	}
	if d, e := p.Resolve(inv, item, &siloapi.Season{ID: "s2", Number: 2}); e != nil || len(d) != 1 {
		t.Fatalf("specials blocked other seasons: %v", e)
	}
	inv.Files[len(inv.Files)-1].Season = 3
	if _, e := p.Resolve(inv, item, nil); e == nil {
		t.Fatal("accepted a Specials folder assigned to season 3")
	}
}
func TestDeletedUnmatchedFilesAreIgnored(t *testing.T) {
	p, inv, item := fixture(t)
	show := filepath.Dir(filepath.Dir(inv.Files[0].Path))
	gone := filepath.Join(show, "Season 01", "a.old-release.mkv")
	inv.Unmatched = map[string][]siloapi.File{"show": {{ID: "old", LibraryID: "1", Path: gone}}}
	if d, e := p.Resolve(inv, item, &siloapi.Season{ID: "s1", Number: 1}); e != nil || len(d) != 1 {
		t.Fatalf("deleted upgrade blocked the item: %v", e)
	}
	os.WriteFile(gone, []byte("video"), 0644)
	if _, e := p.Resolve(inv, item, &siloapi.Season{ID: "s1", Number: 1}); e == nil || !strings.Contains(e.Error(), "a.old-release.mkv") {
		t.Fatalf("present unmatched file accepted: %v", e)
	}
}

// Silo does not catalog hidden files or housekeeping folders, so videos there
// must not refuse the show. Anything else unknown still does.
func TestFilesSiloSkipsAreNotUnknownVideos(t *testing.T) {
	for name, accepted := range map[string]bool{
		"._Show.mkv":                 true,
		"Season 02/._b.mkv":          true,
		"Season 02/.hidden.mkv":      true,
		"__MACOSX/b.mkv":             true,
		"Season 02/@eaDir/b.mkv":     true,
		"#recycle/b.mkv":             true,
		"@Recycle/deep/b.mkv":        true,
		"$RECYCLE.BIN/b.mkv":         true,
		".recycle/b.mkv":             true,
		"Season 02/unknown.mkv":      false,
		"recycle/b.mkv":              false,
		"Season 02/__macosx.mkv":     false,
		"Season 02/extras/@b/._.mkv": true,
	} {
		t.Run(name, func(t *testing.T) {
			p, inv, item := fixture(t)
			path := filepath.Join(inv.Library.Paths[0], "Show", name)
			put(t, path, "")
			if _, e := p.Resolve(inv, item, nil); (e == nil) != accepted {
				t.Fatalf("on disk: error = %v, want accepted = %v", e, accepted)
			}
			// Silo may list the file for the item without cataloging it.
			inv.Unmatched = map[string][]siloapi.File{item.ID: {{ID: "x", LibraryID: "1", Path: path}}}
			if _, e := p.Resolve(inv, item, nil); (e == nil) != accepted {
				t.Fatalf("listed: error = %v, want accepted = %v", e, accepted)
			}
		})
	}
}

// The folder Silo scans as a library root is read whatever its name.
func TestHiddenLibraryRootIsNotSkipped(t *testing.T) {
	roots := []string{"/mnt/.media"}
	if skippedBelow(roots, "/mnt/.media/Show/a.mkv") {
		t.Fatal("skipped a file because of its library root's name")
	}
	if !skippedBelow(roots, "/mnt/.media/Show/._a.mkv") {
		t.Fatal("kept a hidden file")
	}
}

// Videos count as unknown only in the containers Silo catalogs. DVD VOBs,
// disc images, RealMedia, .strm files and Blu-ray stream clips never become
// catalog items.
func TestOnlyVideosSiloCatalogsAreUnknown(t *testing.T) {
	for name, accepted := range map[string]bool{
		"Season 02/b.flv":                  false,
		"Season 02/b.mts":                  false,
		"Season 02/b.3gp":                  false,
		"Season 02/b.OGM":                  false,
		"Season 02/b.asf":                  false,
		"Season 02/b.divx":                 false,
		"Season 02/b.vob":                  true,
		"Season 02/b.iso":                  true,
		"Season 02/b.rmvb":                 true,
		"Season 02/b.strm":                 true,
		"Disc/BDMV/STREAM/00001.m2ts":      true,
		"Disc/bdmv/stream/00001.m2ts":      true,
		"Disc/BDMV/00001.m2ts":             false,
		"Disc/STREAM/00001.m2ts":           false,
		"Disc/BDMV/STREAM/clip/00001.m2ts": false,
	} {
		t.Run(name, func(t *testing.T) {
			p, inv, item := fixture(t)
			path := filepath.Join(inv.Library.Paths[0], "Show", name)
			put(t, path, "")
			if _, e := p.Resolve(inv, item, nil); (e == nil) != accepted {
				t.Fatalf("error = %v, want accepted = %v", e, accepted)
			}
		})
	}
}

// Silo's .nomedia, .ignore and .siloignore files keep what they exclude out
// of the catalog, so a video they exclude is not an unknown video.
func TestFilesSiloIgnoresAreNotUnknownVideos(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ignores  map[string]string // ignore file path below the library root -> content
		video    string            // below the show folder
		accepted bool
	}{
		{"nomedia in folder", map[string]string{"Show/Extras/.nomedia": ""}, "Extras/b.mkv", true},
		{"nomedia deeper", map[string]string{"Show/Extras/.nomedia": ""}, "Extras/deep/b.mkv", true},
		{"nomedia in sibling", map[string]string{"Show/Other/.nomedia": ""}, "Extras/b.mkv", false},
		{"empty ignore", map[string]string{"Show/Extras/.ignore": ""}, "Extras/b.mkv", true},
		{"ignore with only comments", map[string]string{"Show/Extras/.ignore": "# nothing\n\n"}, "Extras/b.mkv", true},
		{"ignore with invalid pattern", map[string]string{"Show/Extras/.ignore": "[\n"}, "Extras/b.mkv", true},
		{"ignore name pattern", map[string]string{"Show/.ignore": "*.sample.mkv\n"}, "Season 02/b.sample.mkv", true},
		{"ignore pattern misses", map[string]string{"Show/.ignore": "*.sample.mkv\n"}, "Season 02/unknown.mkv", false},
		{"ignore folder pattern", map[string]string{"Show/.ignore": "Extras/\n"}, "Extras/deep/b.mkv", true},
		{"ignore folder pattern on file", map[string]string{"Show/.ignore": "c.mkv/\n"}, "Season 02/c.mkv", false},
		{"ignore anchored", map[string]string{"Show/.ignore": "/Extras\n"}, "Extras/b.mkv", true},
		{"ignore anchored deeper misses", map[string]string{"Show/.ignore": "/Extras\n"}, "Season 02/Extras/b.mkv", false},
		{"ignore double star", map[string]string{"Show/.ignore": "**/trailers/*.mkv\n"}, "Season 02/trailers/b.mkv", true},
		{"ignore negated", map[string]string{"Show/.ignore": "*.mkv\n!keep.mkv\n"}, "Season 02/keep.mkv", false},
		{"ignore deeper negation", map[string]string{"Show/.ignore": "*.mkv\n", "Show/Season 02/.ignore": "!keep.mkv\n"}, "Season 02/keep.mkv", false},
		{"ignore bracket negation", map[string]string{"Show/.ignore": "b[!0-9].mkv\n"}, "Season 02/bx.mkv", true},
		{"ignore posix class", map[string]string{"Show/.ignore": "b[[:digit:]].mkv\n"}, "Season 02/b7.mkv", true},
		{"ignore at library root", map[string]string{".ignore": "Show/Extras\n"}, "Extras/b.mkv", true},
		{"siloignore glob", map[string]string{"Show/.siloignore": "Extras/*\n"}, "Extras/b.mkv", true},
		{"siloignore glob is one level", map[string]string{"Show/.siloignore": "Extras/*.mkv\n"}, "Extras/deep/b.mkv", false},
		{"siloignore folder", map[string]string{"Show/.siloignore": "Extras\n"}, "Extras/deep/b.mkv", true},
		{"siloignore in parent", map[string]string{".siloignore": "Show/Extras\n"}, "Extras/b.mkv", true},
		{"siloignore wins over negation", map[string]string{"Show/.siloignore": "*/c.mkv\n", "Show/.ignore": "!c.mkv\n"}, "Season 02/c.mkv", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, inv, item := fixture(t)
			lib := inv.Library.Paths[0]
			path := filepath.Join(lib, "Show", tc.video)
			put(t, path, "")
			for name, content := range tc.ignores {
				name = filepath.Join(lib, name)
				put(t, name, content)
			}
			if _, e := p.Resolve(inv, item, nil); (e == nil) != tc.accepted {
				t.Fatalf("error = %v, want accepted = %v", e, tc.accepted)
			}
		})
	}
}

// Themes in a folder Silo's ignore files exclude would never be found, so the
// item is refused. Only regular files count as ignore files.
func TestIgnoredOwnerIsRefused(t *testing.T) {
	for _, name := range []string{".nomedia", "Show/.nomedia", ".ignore"} {
		t.Run(name, func(t *testing.T) {
			p, inv, item := fixture(t)
			if e := os.WriteFile(filepath.Join(inv.Library.Paths[0], name), nil, 0644); e != nil {
				t.Fatal(e)
			}
			if _, e := p.Resolve(inv, item, nil); e == nil {
				t.Fatal("accepted an ignored owner")
			}
		})
	}
	p, inv, item := fixture(t)
	if e := os.Mkdir(filepath.Join(inv.Library.Paths[0], "Show", ".nomedia"), 0755); e != nil {
		t.Fatal(e)
	}
	if _, e := p.Resolve(inv, item, nil); e != nil {
		t.Fatalf("a .nomedia folder excluded the show: %v", e)
	}
}

// An outer library root's ignore files apply below a root nested in it, and
// mapped paths are read on the local side.
func TestIgnoreFilesAcrossNestedRootsAndMappings(t *testing.T) {
	p, inv, item := fixture(t)
	local := inv.Library.Paths[0]
	if e := os.Mkdir(filepath.Join(local, "Shows"), 0755); e != nil {
		t.Fatal(e)
	}
	if e := os.Rename(filepath.Join(local, "Show"), filepath.Join(local, "Shows", "Show")); e != nil {
		t.Fatal(e)
	}
	p.Mounts = []Mount{{Server: "/media", Local: local}}
	for i := range inv.Files {
		rel, _ := filepath.Rel(filepath.Join(local, "Show"), inv.Files[i].Path)
		inv.Files[i].Path = filepath.Join("/media/Shows/Show", rel)
		inv.Files[i].ObservedRoot = "/media/Shows/Show"
	}
	inv.Library.Paths = []string{"/media/Shows", "/media"}
	if e := os.WriteFile(filepath.Join(local, ".siloignore"), []byte("Shows/Show/Extras\n"), 0644); e != nil {
		t.Fatal(e)
	}
	video := filepath.Join(local, "Shows", "Show", "Extras", "b.mkv")
	put(t, video, "")
	if _, e := p.Resolve(inv, item, nil); e != nil {
		t.Fatalf("outer root's ignore file not applied: %v", e)
	}
	if e := os.Remove(filepath.Join(local, ".siloignore")); e != nil {
		t.Fatal(e)
	}
	if _, e := p.Resolve(inv, item, nil); e == nil {
		t.Fatal("accepted an unknown video")
	}
}

// An ignore file that cannot be read refuses the item instead of guessing.
func TestUnreadableIgnoreFileRefuses(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	p, inv, item := fixture(t)
	name := filepath.Join(inv.Library.Paths[0], "Show", "Season 02", ".ignore")
	if e := os.WriteFile(name, []byte("*.mkv\n"), 0); e != nil {
		t.Fatal(e)
	}
	if _, e := p.Resolve(inv, item, nil); e == nil {
		t.Fatal("accepted an unreadable ignore file")
	}
}
