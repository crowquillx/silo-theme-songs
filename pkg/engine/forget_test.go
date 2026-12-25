package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// A title deleted with its folder and added again at the same path has
// nothing of the old theme left, so its record must not block a new one.
func TestCheckForgetsReplacedFolder(t *testing.T) {
	for _, status := range []Status{Published, Discovered, Stale, Protected} {
		t.Run(string(status), func(t *testing.T) {
			d, stage, stateDir := fixture(t)
			e, err := Open(stateDir, "general")
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			publish(t, e, d, stage)
			e.state.Records[0].Status = status

			// A missing folder can also be an unmounted disk.
			if err := os.RemoveAll(d.LocalPath); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Check(context.Background(), d); err == nil {
				t.Fatal("missing folder accepted")
			}
			if got := e.Records(); len(got) != 1 || got[0].Status != status {
				t.Fatalf("missing folder changed its records: %+v", got)
			}

			if err := os.Mkdir(d.LocalPath, 0755); err != nil {
				t.Fatal(err)
			}
			if got, err := e.Check(context.Background(), d); err != nil || len(got) != 0 {
				t.Fatalf("check=%+v err=%v", got, err)
			}
			if got := e.Records(); len(got) != 0 {
				t.Fatalf("records kept: %+v", got)
			}
			// Silo can list the new copy under another ID.
			d.ItemID, d.OwnerID = "item-2", "item-2"
			publish(t, e, d, stage)
		})
	}
}

// Anything left of the old theme keeps the record.
func TestCheckKeepsRecordsWhileAnythingIsLeft(t *testing.T) {
	theme := filepath.Join("theme-music", "general-themerrdb-123-title.mp3")
	for name, change := range map[string]func(dir string) error{
		"only the theme deleted":  func(dir string) error { return os.Remove(filepath.Join(dir, theme)) },
		"only the marker deleted": func(dir string) error { return os.Remove(filepath.Join(dir, ownerMarker)) },
		"theme edited, marker deleted": func(dir string) error {
			if err := os.WriteFile(filepath.Join(dir, theme), []byte("user edit"), 0644); err != nil {
				return err
			}
			return os.Remove(filepath.Join(dir, ownerMarker))
		},
		"marker unreadable, theme deleted": func(dir string) error {
			if err := os.WriteFile(filepath.Join(dir, ownerMarker), []byte("{}"), 0600); err != nil {
				return err
			}
			return os.Remove(filepath.Join(dir, theme))
		},
		"theme folder not readable as a folder": func(dir string) error {
			if err := os.RemoveAll(filepath.Join(dir, "theme-music")); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, "theme-music"), nil, 0644); err != nil {
				return err
			}
			return os.Remove(filepath.Join(dir, ownerMarker))
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, stage, stateDir := fixture(t)
			e, err := Open(stateDir, "general")
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			publish(t, e, d, stage)
			if err := change(d.LocalPath); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Check(context.Background(), d); err == nil {
				t.Fatal("changed folder accepted")
			}
			if got := e.Records(); len(got) != 1 {
				t.Fatalf("record forgotten: %+v", got)
			}
		})
	}
}

func TestForgetDeletedNeedsAMissingFolder(t *testing.T) {
	d, stage, stateDir := fixture(t)
	e, err := Open(stateDir, "general")
	if err != nil {
		t.Fatal(err)
	}
	publish(t, e, d, stage)
	if err := e.ForgetDeleted(d); err == nil || len(e.Records()) != 1 {
		t.Fatalf("existing folder forgotten: err=%v records=%+v", err, e.Records())
	}
	if err := os.RemoveAll(d.LocalPath); err != nil {
		t.Fatal(err)
	}
	if err := e.ForgetDeleted(d); err != nil || len(e.Records()) != 0 || e.Manages(d.ItemID) {
		t.Fatalf("err=%v records=%+v", err, e.Records())
	}
	e.Close()
	if e, err = Open(stateDir, "general"); err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if got := e.Records(); len(got) != 0 {
		t.Fatalf("not saved: %+v", got)
	}
}
