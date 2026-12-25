package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/crowquillx/silo-theme-songs/pkg/destinations"
)

// discover publishes stage and marks it as listed by Silo.
func discover(t *testing.T, e *Engine, d destinations.Destination, stage string) Record {
	t.Helper()
	r := publish(t, e, d, stage)
	title := r.Filename[:len(r.Filename)-len(filepath.Ext(r.Filename))]
	r, err := e.MarkDiscovered(d, r.Filename, d.OwnerID, title)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCopyThemeCopiesOnlyWhatWasPublished(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, e *Engine, theme string)
		ok     bool
	}{
		{"unchanged", func(*testing.T, *Engine, string) {}, true},
		{"edited, same size", func(t *testing.T, _ *Engine, theme string) {
			data, _ := os.ReadFile(theme)
			data[0] ^= 1
			if err := os.WriteFile(theme, data, 0644); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"another size", func(t *testing.T, _ *Engine, theme string) {
			if err := os.WriteFile(theme, []byte("x"), 0644); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"gone", func(t *testing.T, _ *Engine, theme string) { os.Remove(theme) }, false},
		{"replaced by a symlink", func(t *testing.T, _ *Engine, theme string) {
			if err := os.Rename(theme, theme+".real"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(theme+".real", theme); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"owner marker gone", func(t *testing.T, _ *Engine, theme string) {
			if err := os.Remove(filepath.Join(filepath.Dir(filepath.Dir(theme)), ownerMarker)); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"not listed by Silo", func(_ *testing.T, e *Engine, _ string) { e.state.Records[0].Status = Published }, false},
		{"protected", func(_ *testing.T, e *Engine, _ string) { e.state.Records[0].Status = Protected }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, stage, stateDir := fixture(t)
			e, err := Open(stateDir, "general")
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			r := discover(t, e, d, stage)
			tc.change(t, e, filepath.Join(d.LocalPath, "theme-music", r.Filename))
			before := e.Records()[0]
			var got bytes.Buffer
			err = e.CopyTheme(ctx, r, &got)
			if (err == nil) != tc.ok {
				t.Fatalf("got %v", err)
			}
			if want, _ := os.ReadFile(stage); tc.ok && !bytes.Equal(got.Bytes(), want) {
				t.Fatalf("copied %q, want %q", got.Bytes(), want)
			}
			if e.Records()[0] != before {
				t.Fatalf("record changed: %+v", e.Records()[0])
			}
		})
	}
}

// The mark outlives a restart and an interrupted publication, and a version
// that does not know it reads the rest of the record unchanged.
func TestReleveledMarkIsKept(t *testing.T) {
	ctx := context.Background()
	d, stage, stateDir := fixture(t)
	e, err := Open(stateDir, "general")
	if err != nil {
		t.Fatal(err)
	}
	want, err := e.PublishReleveled(ctx, d, "tmdb:123", "loudness:-20", "general-themerrdb-123-title-lufs20.mp3", stage, func(context.Context) error { return nil })
	if err != nil || !want.Releveled {
		t.Fatalf("%+v %v", want, err)
	}
	e.state.Records[0].Status = Pending
	if err := e.save(); err != nil {
		t.Fatal(err)
	}
	e.Close()
	if e, err = Open(stateDir, "general"); err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if n, err := e.Recover(ctx); n != 1 || err != nil {
		t.Fatalf("recovered %d %v", n, err)
	}
	got := e.Records()[0]
	if !got.Releveled || got.Audio != "loudness:-20" || got.Checksum != want.Checksum || got.Status != Published {
		t.Fatalf("record %+v", got)
	}

	data, err := os.ReadFile(filepath.Join(stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Records []map[string]any `json:"records"`
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Records[0]["releveled"] != true {
		t.Fatalf("not saved: %s", data)
	}
	// As a version without the field saves it.
	delete(saved.Records[0], "releveled")
	data, _ = json.Marshal(saved.Records[0])
	var older Record
	if err := json.Unmarshal(data, &older); err != nil {
		t.Fatal(err)
	}
	got.Releveled = false
	if older != got {
		t.Fatalf("read as %+v, want %+v", older, got)
	}
}
