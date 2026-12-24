package pluginapp

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/crowquillx/silo-theme-songs/pkg/destinations"
	"github.com/crowquillx/silo-theme-songs/pkg/engine"
)

func audioName(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp3", ".m4a", ".m4b", ".flac", ".ogg", ".opus", ".wav", ".aac":
		return true
	}
	return false
}
func existingAudio(d destinations.Destination, records []engine.Record, readDir func(string) ([]os.DirEntry, error)) string {
	entries, e := readDir(d.LocalPath)
	if e != nil {
		return "cannot inspect existing audio"
	}
	for _, f := range entries {
		if strings.EqualFold(strings.TrimSuffix(f.Name(), filepath.Ext(f.Name())), "theme") && audioName(f.Name()) {
			return "existing root theme is preserved"
		}
	}
	entries, e = readDir(filepath.Join(d.LocalPath, "theme-music"))
	if errors.Is(e, os.ErrNotExist) {
		return ""
	}
	if e != nil {
		return "cannot inspect theme-music"
	}
	known := map[string]bool{}
	for _, r := range records {
		if r.LocalPath == d.LocalPath && r.Status != engine.Failed {
			known[r.Filename] = true
		}
	}
	for _, f := range entries {
		if audioName(f.Name()) && !known[f.Name()] {
			return "unowned theme audio is preserved"
		}
	}
	return ""
}

// userAudio returns why each folder keeps the audio it has, or nil unless
// every folder holds audio and none holds a managed theme. A managed theme
// still needs its source looked up, to report one that changed.
func userAudio(store *engine.Engine, dests []destinations.Destination, readDir func(string) ([]os.DirEntry, error)) []string {
	var reasons []string
	for _, d := range dests {
		reason := existingAudio(d, nil, readDir)
		if reason == "" {
			return nil
		}
		reasons = append(reasons, reason)
	}
	if len(reasons) == 0 {
		return nil
	}
	for _, d := range dests {
		if slices.ContainsFunc(store.RecordsAt(d.LocalPath), func(r engine.Record) bool { return r.Status != engine.Failed }) {
			return nil
		}
	}
	return reasons
}
