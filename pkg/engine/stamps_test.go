package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/destinations"
)

// edited has the size of the fixture's audio.
const edited = "FIXTURE AUDIO"

// stampedTheme publishes a theme and checks it once its timestamps settled.
// The engine's clock runs a minute ahead, so the test need not wait.
func stampedTheme(t *testing.T) (*Engine, destinations.Destination, Record, string, string) {
	t.Helper()
	d, stage, stateDir := fixture(t)
	e, err := Open(stateDir, "general")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	r := publish(t, e, d, stage)
	e.now = func() time.Time { return time.Now().Add(time.Minute) }
	check(t, e, d)
	if len(e.stamps) != 1 {
		t.Fatalf("stamps=%v", e.stamps)
	}
	// Let the clock behind file timestamps tick before the test edits.
	time.Sleep(20 * time.Millisecond)
	return e, d, r, filepath.Join(d.LocalPath, "theme-music", r.Filename), stateDir
}

func check(t *testing.T, e *Engine, d destinations.Destination) {
	t.Helper()
	if _, err := e.Check(context.Background(), d); err != nil {
		t.Fatal(err)
	}
}

// forge stamps the file as it is now, as if its content had been read.
func forge(t *testing.T, e *Engine, r Record, path string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	s, _, err := statStamp(f)
	if err != nil {
		t.Fatal(err)
	}
	s.Read = e.now().Unix()
	e.stamps[stampKey(r)] = s
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

// The first check after an edit notices it, whatever the edit hides.
func TestStampedThemeEditsAreNoticed(t *testing.T) {
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for name, edit := range map[string]func(t *testing.T, path string, was time.Time){
		"same size": func(t *testing.T, path string, _ time.Time) { write(t, path, edited) },
		"same size, mtime restored": func(t *testing.T, path string, was time.Time) {
			write(t, path, edited)
			must(t, os.Chtimes(path, was, was))
		},
		"renamed over, mtime restored": func(t *testing.T, path string, was time.Time) {
			write(t, path+".new", edited)
			must(t, os.Chtimes(path+".new", was, was))
			must(t, os.Rename(path+".new", path))
		},
		"truncated": func(t *testing.T, path string, was time.Time) {
			must(t, os.Truncate(path, 5))
			must(t, os.Chtimes(path, was, was))
		},
		"replaced by a symlink to the same file": func(t *testing.T, path string, _ time.Time) {
			must(t, os.Rename(path, path+".moved"))
			must(t, os.Symlink(filepath.Base(path)+".moved", path))
		},
		"deleted": func(t *testing.T, path string, _ time.Time) { must(t, os.Remove(path)) },
	} {
		t.Run(name, func(t *testing.T) {
			e, d, _, path, stateDir := stampedTheme(t)
			if err := e.SaveStamps(); err != nil {
				t.Fatal(err)
			}
			e.Close()
			info, err := os.Stat(path)
			must(t, err)
			edit(t, path, info.ModTime())
			e, err = Open(stateDir, "general")
			must(t, err)
			defer e.Close()
			e.now = func() time.Time { return time.Now().Add(time.Minute) }
			if len(e.stamps) != 1 {
				t.Fatal("stamp not loaded")
			}
			if _, err := e.Check(context.Background(), d); err == nil || e.Records()[0].Status != Protected {
				t.Fatalf("edit missed: err=%v records=%+v", err, e.Records())
			}
		})
	}
}

// A file that changed moments ago is neither stamped nor trusted.
func TestRecentlyChangedThemeIsRead(t *testing.T) {
	d, stage, stateDir := fixture(t)
	e, err := Open(stateDir, "general")
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	r := publish(t, e, d, stage)
	check(t, e, d)
	if len(e.stamps) != 0 {
		t.Fatal("a theme published just now was stamped")
	}
	path := filepath.Join(d.LocalPath, "theme-music", r.Filename)
	write(t, path, edited)
	forge(t, e, r, path)
	if _, err := e.Check(context.Background(), d); err == nil {
		t.Fatal("a stamp of a file changed just now was trusted")
	}
}

func TestStampedThemeIsReadAgainMonthly(t *testing.T) {
	e, d, r, path, _ := stampedTheme(t)
	write(t, path, edited)
	forge(t, e, r, path)
	start := e.now()
	for _, offset := range []time.Duration{0, 22 * 24 * time.Hour} {
		e.now = func() time.Time { return start.Add(offset) }
		check(t, e, d)
	}
	for _, offset := range []time.Duration{-24 * time.Hour, 30 * 24 * time.Hour} {
		s := e.stamps[stampKey(r)]
		if !s.due(stampKey(r), start.Add(offset)) {
			t.Fatalf("not read again after %v", offset)
		}
	}
	e.now = func() time.Time { return start.Add(30 * 24 * time.Hour) }
	if _, err := e.Check(context.Background(), d); err == nil {
		t.Fatal("old stamp trusted")
	}
	// The themes of one library do not all come due on the same day.
	days := map[int]int{}
	for i := range 700 {
		key := stampKey(Record{LocalPath: fmt.Sprint("/media/", i)})
		day := 0
		for ; !(stamp{}).due(key, time.Unix(0, 0).Add(time.Duration(day)*24*time.Hour)); day++ {
		}
		days[day]++
	}
	for day, n := range days {
		if day < 23 || day > 30 || n > 200 {
			t.Fatalf("themes due per day: %v", days)
		}
	}
}

// A stamp that wrongly vouches for an edited file must not get it deleted,
// replaced or published: everything except Check reads the file.
func TestForgedStampNeverDeletesOrReplaces(t *testing.T) {
	ctx := context.Background()
	for name, act := range map[string]func(e *Engine, d destinations.Destination, r Record, stage string) error{
		"remove": func(e *Engine, _ destinations.Destination, r Record, _ string) error { return e.Remove(ctx, r) },
		"recover a removal": func(e *Engine, _ destinations.Destination, _ Record, _ string) error {
			e.state.Records[0].Status = Removing
			_, err := e.Recover(ctx)
			return err
		},
		"recover a publication": func(e *Engine, _ destinations.Destination, _ Record, _ string) error {
			e.state.Records[0].Status = Pending
			_, err := e.Recover(ctx)
			return err
		},
		"restore": func(e *Engine, d destinations.Destination, _ Record, _ string) error {
			e.state.Records[0].Status = Stale
			_, err := e.Restore(ctx, d)
			return err
		},
		"discover": func(e *Engine, d destinations.Destination, r Record, _ string) error {
			_, err := e.MarkDiscovered(d, r.Filename, d.OwnerID, strings.TrimSuffix(r.Filename, ".mp3"))
			return err
		},
		"publish again": func(e *Engine, d destinations.Destination, r Record, stage string) error {
			_, err := e.Publish(ctx, d, r.SourceID, r.Filename, stage, func(context.Context) error { return nil })
			return err
		},
		"publish a replacement": func(e *Engine, d destinations.Destination, _ Record, stage string) error {
			e.state.Records[0].Status = Discovered
			_, err := e.Publish(ctx, d, "tmdb:456", "general-themerrdb-456-title.mp3", stage, func(context.Context) error { return nil })
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, d, r, path, stateDir := stampedTheme(t)
			write(t, path, edited)
			forge(t, e, r, path)
			check(t, e, d) // the forged stamp convinces Check
			err := act(e, d, r, filepath.Join(filepath.Dir(stateDir), "staged.audio"))
			if records := e.Records(); len(records) != 1 || records[0].Status != Protected {
				t.Fatalf("err=%v records=%+v", err, records)
			}
			if data, _ := os.ReadFile(path); string(data) != edited {
				t.Fatalf("edited file is now %q", data)
			}
			// A protected theme is read on every run, whatever its stamp says.
			if _, err := e.Check(ctx, d); err == nil {
				t.Fatal("stamp hides a protected theme's edit")
			}
		})
	}
}

// A stamp speaks only for the content its record expects.
func TestStampEndsWithItsRecord(t *testing.T) {
	e, d, _, _, _ := stampedTheme(t)
	e.state.Records[0].Checksum = strings.Repeat("0", 64)
	if _, err := e.Check(context.Background(), d); err == nil {
		t.Fatal("stamp trusted for other content")
	}
}

func TestStampsAreSavedApartAndOptional(t *testing.T) {
	e, d, _, _, stateDir := stampedTheme(t)
	statePath, path := filepath.Join(stateDir, "state.json"), filepath.Join(stateDir, stampsFile)
	before, _ := os.ReadFile(statePath)
	if _, err := os.Stat(path); err == nil {
		t.Fatal("Check saved stamps by itself")
	}
	if err := e.SaveStamps(); err != nil {
		t.Fatal(err)
	}
	first, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	check(t, e, d)
	if err := e.SaveStamps(); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.Stat(path); !os.SameFile(first, again) {
		t.Fatal("unchanged stamps saved again")
	}
	if after, _ := os.ReadFile(statePath); !bytes.Equal(before, after) || bytes.Contains(after, []byte("inode")) {
		t.Fatal("stamps changed state.json")
	}
	e.Close()
	for name, content := range map[string]string{"empty": "", "torn": `{"version":1,"stamps":{"ab`, "other version": `{"version":2,"stamps":{"ab":{}}}`, "null": "null"} {
		write(t, path, content)
		e, err := Open(stateDir, "general")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		e.now = func() time.Time { return time.Now().Add(time.Minute) }
		if len(e.stamps) != 0 {
			t.Errorf("%s: stamps=%v", name, e.stamps)
		}
		check(t, e, d)
		if len(e.stamps) != 1 {
			t.Errorf("%s: not stamped again", name)
		}
		e.Close()
	}
}

// Stamps of the most records an engine holds fit their file, and those of
// removed records go.
func TestStampsStayBounded(t *testing.T) {
	e, err := Open(filepath.Join(t.TempDir(), "state"), "general")
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	big := stamp{Inode: 1<<64 - 1, Mtime: 1<<63 - 1, Ctime: 1<<63 - 1, Read: 1 << 40}
	for i := range maxRecords {
		h := sha256.Sum256(fmt.Append(nil, i))
		r := Record{LibraryID: "lib", LocalPath: "/media/" + strings.Repeat("long ", 200) + fmt.Sprint(i), Filename: "a.mp3", Checksum: hex.EncodeToString(h[:]), Size: 1}
		e.state.Records = append(e.state.Records, r)
		e.stamps[stampKey(r)] = big
	}
	e.stamps["removed"] = big
	e.stampsChanged = true
	if err := e.SaveStamps(); err != nil {
		t.Fatal(err)
	}
	data, err := e.root.ReadFile(stampsFile)
	if err != nil || len(data) > 2<<20 {
		t.Fatalf("%d bytes, %v", len(data), err)
	}
	var saved stamps
	if err := json.Unmarshal(data, &saved); err != nil || len(saved.Stamps) != maxRecords {
		t.Fatalf("%d stamps, %v", len(saved.Stamps), err)
	}
}
