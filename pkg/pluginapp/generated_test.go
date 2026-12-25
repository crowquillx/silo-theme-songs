package pluginapp

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/crowquillx/silo-theme-songs/pkg/provider"
)

// TestGeneratedLibraries runs random libraries through days of random changes
// and compares runs that skip unchanged items with runs that read every item.
func TestGeneratedLibraries(t *testing.T) {
	for seed := range uint64(6) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			listed, full := generate(t, true, seed, 8), generate(t, false, seed, 8)
			for day := range listed {
				sameRuns(t, fmt.Sprint("day ", day), listed[day], full[day])
			}
		})
	}
}

// generate returns what each day of a random library's life leaves behind.
func generate(t *testing.T, listing bool, seed uint64, days int) []string {
	rng := rand.New(rand.NewPCG(seed, 1))
	chance := func(percent int) bool { return rng.IntN(100) < percent }
	event := &eventProvider{}
	w := newWorld(t, listing, func(c *Config) {
		c.MaxDownloads = []int{0, 0, 3, 8}[rng.IntN(4)]
		c.Redownload = ptr(chance(30))
	})
	event.Provider = w.general
	w.general.gone, w.anime.gone = map[string]bool{}, map[string]bool{}
	if err := w.server.Close(); err != nil {
		t.Fatal(err)
	}
	w.server, _ = newTestServer(t, w.silo, event, animeTitled{w.anime})
	configure := func() {
		if err := w.server.ConfigureLocal(context.Background(), w.cfg); err != nil {
			t.Fatal(err)
		}
	}
	configure()
	f := w.silo
	f.broken = map[string]int{}
	next := 0
	name := func(kind string) (string, string) {
		next++
		return fmt.Sprintf("%s%03d", kind, rng.IntN(1000)*1000+next), fmt.Sprintf("%c %s %d", 'A'+rune(rng.IntN(26)), kind, next)
	}
	add := func() *fakeItem {
		if chance(60) {
			id, title := name("x")
			videos := []fakeVideo{{id: id + "f", path: title + "/a.mkv", season: -1}}
			if chance(20) {
				videos = append(videos, fakeVideo{id: id + "g", path: title + "/b.mkv", season: -1, missing: chance(50)})
			}
			return f.add(id, "movie", title, videos...)
		}
		id, title := name("y")
		var videos []fakeVideo
		for season := range 1 + rng.IntN(3) {
			for episode := 1; episode <= 1+rng.IntN(3); episode++ {
				videos = append(videos, fakeVideo{id: fmt.Sprintf("%sf%d%d", id, season, episode), path: fmt.Sprintf("%s/Season %02d/e%d.mkv", title, season, episode), season: season, episode: episode})
			}
		}
		if w.anime.claims[id] = chance(40); chance(10) {
			w.anime.answers[title] = &provider.Error{Code: provider.Transient, Op: "animethemes"}
		}
		return f.add(id, "series", title, videos...)
	}
	for range 10 {
		add()
	}
	// video returns a random file of an item, and nil if it has none.
	video := func(item *fakeItem) *fakeVideo {
		if len(item.videos) == 0 {
			return nil
		}
		return &item.videos[rng.IntN(len(item.videos))]
	}
	// themes returns the themes in an item's folder.
	themes := func(item *fakeItem) (found []string) {
		for _, pattern := range []string{"theme-music/*.mp3", "*/theme-music/*.mp3", "theme.mp3"} {
			v, _ := filepath.Glob(filepath.Join(item.dir, pattern))
			found = append(found, v...)
		}
		return found
	}
	changes := []func(item *fakeItem){
		func(*fakeItem) { add() },
		func(*fakeItem) { f.broken[add().id] = 500 + 3*rng.IntN(2) },
		func(item *fakeItem) { f.remove(item.id) },
		func(item *fakeItem) { item.hidden = !item.hidden },
		func(item *fakeItem) { item.unlisted = !item.unlisted },
		func(item *fakeItem) { item.title += "!" },
		func(item *fakeItem) { item.tvdb = fmt.Sprint(rng.IntN(9)) },
		func(item *fakeItem) { // another file at the same path
			if v := video(item); v != nil {
				v.id += "n"
			}
		},
		func(item *fakeItem) { // renamed, or replaced where Silo knows only the old one
			if v := video(item); v != nil && !v.missing {
				path := strings.TrimSuffix(v.path, ".mkv") + "r.mkv"
				if os.Rename(v.path, path) == nil && chance(70) {
					v.path = path
				}
			}
		},
		func(item *fakeItem) { // lost, on disk or not
			if v := video(item); v != nil {
				if v.missing = !v.missing; chance(50) {
					os.Remove(v.path)
				}
			}
		},
		func(item *fakeItem) { // back on disk
			for _, v := range item.videos {
				if v.missing {
					os.WriteFile(v.path, []byte("video"), 0644)
				}
			}
		},
		func(item *fakeItem) { // moved to another item
			to := f.items[rng.IntN(len(f.items))]
			if len(item.videos) == 0 || item.kind != "movie" || to.kind != "movie" || to == item {
				return
			}
			v := item.videos[0]
			if v.root == "" {
				v.root = item.dir
			}
			to.videos = append(to.videos, v)
			item.videos = item.videos[1:]
		},
		func(item *fakeItem) { // a new item in another's folder
			id, title := name("z")
			f.add(id, "movie", title, fakeVideo{id: id + "f", path: strings.TrimPrefix(item.dir, f.root+"/") + "/" + title + ".mkv", season: -1, root: item.dir}).dir = item.dir
		},
		func(item *fakeItem) { // a file Silo has not scanned
			os.WriteFile(filepath.Join(item.dir, "extra.mkv"), []byte("video"), 0644)
		},
		func(item *fakeItem) { os.Remove(filepath.Join(item.dir, "extra.mkv")) },
		func(item *fakeItem) { os.WriteFile(filepath.Join(item.dir, "theme.mp3"), []byte("mine"), 0644) },
		func(item *fakeItem) { // a theme deleted or edited by someone
			for _, path := range themes(item) {
				if chance(50) {
					os.Remove(path)
				} else {
					os.WriteFile(path, []byte("edited"), 0644)
				}
			}
		},
		func(item *fakeItem) { delete(w.general.answers, item.title) },
		func(item *fakeItem) {
			w.general.answers[item.title] = &provider.Error{Code: []provider.Code{provider.Absent, provider.Transient, provider.MissingID}[rng.IntN(3)], Op: "themerrdb"}
		},
		func(item *fakeItem) { // the video is gone, or back
			w.general.gone[item.id] = !w.general.gone[item.id]
			w.anime.gone[item.id] = w.general.gone[item.id]
		},
		func(*fakeItem) { // a new item whose video is gone
			item := add()
			w.general.gone[item.id], w.anime.gone[item.id] = true, true
		},
		func(*fakeItem) { w.cfg.Redownload = ptr(!w.cfg.redownload()); configure() },
		func(*fakeItem) { w.cfg.ThemeLoudness = Loudness(fmt.Sprint(-14 - rng.IntN(3))); configure() },
		func(*fakeItem) { w.cfg.MaxDownloads = rng.IntN(6); configure() },
		func(item *fakeItem) { w.cfg.ExcludeItems = append(w.cfg.ExcludeItems, item.id); configure() },
	}
	change := func() {
		items := slices.DeleteFunc(slices.Clone(f.items), func(i *fakeItem) bool { return f.broken[i.id] != 0 })
		changes[rng.IntN(len(changes))](items[rng.IntN(len(items))])
	}
	var out []string
	for range days {
		for range rng.IntN(6) {
			change()
		}
		f.failed, f.failStatus = "", 0
		if chance(10) {
			f.failed, f.failStatus = []string{"/*", "/catalog", "/admin/catalog/*"}[rng.IntN(3)], []int{500, http.StatusForbidden}[rng.IntN(2)]
		}
		if event.event = nil; chance(25) {
			// Only the catalog changes: the settings cannot during a run.
			which, item := []int{0, 2, 3, 5, 7, 11, 12, 13, 15}[rng.IntN(9)], f.items[rng.IntN(len(f.items))]
			event.event = func() {
				f.mu.Lock()
				defer f.mu.Unlock()
				if f.broken[item.id] == 0 {
					changes[which](item)
				}
			}
		}
		f.lastPage = 0
		if chance(30) {
			f.lastPage = 1 + rng.IntN(12)
		}
		mode := "sync"
		if chance(10) {
			mode = "preview"
		}
		if days := 1 + rng.IntN(30); chance(15) {
			w.age(t, days)
		}
		got, _ := w.run(t, mode)
		out = append(out, got)
	}
	return out
}
