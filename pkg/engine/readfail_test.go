package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/crowquillx/silo-theme-songs/pkg/destinations"
)

// failReads makes reads of files with this name fail, for root too, until the
// returned function is called: opening them runs out of memory or, with
// opens, works but gives a file that cannot be read.
func failReads(t *testing.T, name string, opens bool) func() {
	t.Helper()
	old := openFile
	openFile = func(root *os.Root, file string) (*os.File, error) {
		switch {
		case file != name:
			return old(root, file)
		case opens:
			return root.OpenFile(file, os.O_WRONLY, 0)
		}
		return nil, &os.PathError{Op: "openat", Path: file, Err: syscall.ENOMEM}
	}
	restore := func() { openFile = old }
	t.Cleanup(restore)
	return restore
}

// readingOps are the operations that read a theme before they act on it.
var readingOps = map[string]struct {
	from, to Status // to is empty when the record goes
	// marker is set when a wrong owner marker protects the theme.
	marker bool
	do     func(e *Engine, d destinations.Destination, r Record, stage string) error
}{
	"MarkDiscovered": {from: Published, to: Discovered, do: func(e *Engine, d destinations.Destination, r Record, _ string) error {
		_, err := e.MarkDiscovered(d, r.Filename, d.OwnerID, strings.TrimSuffix(r.Filename, ".mp3"))
		return err
	}},
	"Check": {from: Discovered, to: Discovered, do: func(e *Engine, d destinations.Destination, _ Record, _ string) error {
		_, err := e.Check(context.Background(), d)
		return err
	}},
	"Recover a publication": {from: Pending, to: Published, marker: true, do: func(e *Engine, _ destinations.Destination, _ Record, _ string) error {
		_, err := e.Recover(context.Background())
		return err
	}},
	"Recover a removal": {from: Removing, marker: true, do: func(e *Engine, _ destinations.Destination, _ Record, _ string) error {
		_, err := e.Recover(context.Background())
		return err
	}},
	"Restore": {from: Stale, to: Published, marker: true, do: func(e *Engine, d destinations.Destination, _ Record, _ string) error {
		_, err := e.Restore(context.Background(), d)
		return err
	}},
	"Remove": {from: Discovered, marker: true, do: func(e *Engine, _ destinations.Destination, r Record, _ string) error {
		return e.Remove(context.Background(), r)
	}},
	"Publish the same theme": {from: Discovered, to: Discovered, do: func(e *Engine, d destinations.Destination, r Record, stage string) error {
		_, err := e.Publish(context.Background(), d, r.SourceID, r.Filename, stage, func(context.Context) error { return nil })
		return err
	}},
	"Publish another theme": {from: Discovered, to: Discovered, do: func(e *Engine, d destinations.Destination, _ Record, stage string) error {
		_, err := e.Publish(context.Background(), d, "tmdb:456", "general-themerrdb-456-title.mp3", stage, func(context.Context) error { return nil })
		return err
	}},
}

// themeWith returns an engine with one theme whose record has this status.
func themeWith(t *testing.T, status Status) (*Engine, destinations.Destination, Record, string, string) {
	t.Helper()
	d, stage, stateDir := fixture(t)
	e := openEngine(t, stateDir, "general")
	r := publish(t, e, d, stage)
	r.Status = status
	e.state.Records[0] = r
	if err := e.save(); err != nil {
		t.Fatal(err)
	}
	return e, d, r, stage, filepath.Join(d.LocalPath, "theme-music", r.Filename)
}

// A failed read says nothing about the theme, so it is an error of that run
// only: the record and the file stay as they are, and the next run goes on.
func TestFailedReadChangesNothing(t *testing.T) {
	for name, op := range readingOps {
		for _, failing := range []string{"theme cannot be opened", "theme cannot be read", "marker cannot be opened", "marker cannot be read"} {
			t.Run(name+", "+failing, func(t *testing.T) {
				e, d, r, stage, path := themeWith(t, op.from)
				file, want := r.Filename, error(syscall.ENOMEM)
				if strings.HasPrefix(failing, "marker") {
					file = ownerMarker
				}
				opens := strings.HasSuffix(failing, "read")
				if opens {
					want = syscall.EBADF
				}
				restore := failReads(t, file, opens)
				if err := op.do(e, d, r, stage); !errors.Is(err, want) {
					t.Errorf("err=%v, want %v", err, want)
				}
				if got := e.Records(); len(got) != 1 || got[0] != r {
					t.Errorf("records=%+v, want %+v", got, r)
				}
				if data, err := os.ReadFile(path); err != nil || string(data) != "fixture audio" {
					t.Errorf("file=%q err=%v", data, err)
				}
				restore()
				if err := op.do(e, d, r, stage); err != nil {
					t.Fatalf("next run: %v", err)
				}
				got := e.Records()
				if op.to == "" {
					if _, err := os.Stat(path); len(got) != 0 || !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("theme kept: records=%+v err=%v", got, err)
					}
				} else if len(got) == 0 || got[0].Status != op.to {
					t.Fatalf("records=%+v, want %s", got, op.to)
				}
			})
		}
	}
}

// A theme that did change is still protected, also right after a failed read.
func TestChangedThemeIsProtectedAfterFailedRead(t *testing.T) {
	for name, op := range readingOps {
		for change, edit := range map[string]func(t *testing.T, d destinations.Destination, path string){
			"content": func(t *testing.T, _ destinations.Destination, path string) { write(t, path, edited) },
			"size":    func(t *testing.T, _ destinations.Destination, path string) { write(t, path, "edited by someone") },
			"symlink": func(t *testing.T, _ destinations.Destination, path string) {
				if err := errors.Join(os.Rename(path, path+".moved"), os.Symlink(filepath.Base(path)+".moved", path)); err != nil {
					t.Fatal(err)
				}
			},
			"marker": func(t *testing.T, d destinations.Destination, _ string) {
				write(t, filepath.Join(d.LocalPath, ownerMarker), `{"protocol":1,"provider":"general","owner_id":"other"}`)
			},
		} {
			if change == "marker" && !op.marker {
				continue
			}
			t.Run(name+", "+change, func(t *testing.T) {
				e, d, r, stage, path := themeWith(t, op.from)
				restore := failReads(t, r.Filename, true)
				_ = op.do(e, d, r, stage)
				restore()
				if got := e.Records()[0].Status; got != op.from {
					t.Fatalf("status after the failed read: %s", got)
				}
				edit(t, d, path)
				_ = op.do(e, d, r, stage)
				if got := e.Records(); len(got) != 1 || got[0].Status != Protected {
					t.Fatalf("records=%+v", got)
				}
				if _, err := os.Lstat(path); err != nil {
					t.Fatalf("changed theme deleted: %v", err)
				}
			})
		}
	}
}

// One theme that cannot be read does not hold up the recovery of others.
func TestRecoverGoesOnAfterFailedRead(t *testing.T) {
	for _, status := range []Status{Pending, Removing} {
		t.Run(string(status), func(t *testing.T) {
			e, d, r, stage, _ := themeWith(t, status)
			other := d
			other.LocalPath, other.ItemID, other.OwnerID = d.LocalPath+" 2", "item2", "item2"
			if err := os.Mkdir(other.LocalPath, 0755); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Publish(context.Background(), other, "tmdb:456", "general-themerrdb-456-title.mp3", stage, func(context.Context) error { return nil }); err != nil {
				t.Fatal(err)
			}
			e.state.Records[1].Status = Pending
			failReads(t, r.Filename, true)
			n, err := e.Recover(context.Background())
			if got := e.Records(); n != 1 || !errors.Is(err, syscall.EBADF) || got[0] != r || got[1].Status != Published {
				t.Fatalf("n=%d err=%v records=%+v", n, err, got)
			}
		})
	}
}

// Neither does a folder that cannot be opened or locked.
func TestRecoverGoesOnAfterUnreadableFolder(t *testing.T) {
	e, d, r, stage, _ := themeWith(t, Pending)
	other := d
	other.LocalPath, other.ItemID, other.OwnerID = d.LocalPath+" 2", "item2", "item2"
	if err := os.Mkdir(other.LocalPath, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Publish(context.Background(), other, "tmdb:456", "general-themerrdb-456-title.mp3", stage, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	e.state.Records[1].Status = Pending
	// A name this long cannot be looked up, for root too.
	e.state.Records[0].LocalPath = filepath.Join(filepath.Dir(d.LocalPath), strings.Repeat("x", 300))
	e.reindex()
	r.LocalPath = e.state.Records[0].LocalPath
	n, err := e.Recover(context.Background())
	if got := e.Records(); n != 1 || !errors.Is(err, syscall.ENAMETOOLONG) || got[0] != r || got[1].Status != Published {
		t.Fatalf("n=%d err=%v records=%+v", n, err, got)
	}
}
