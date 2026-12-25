package pluginapp

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/crowquillx/silo-theme-songs/pkg/destinations"
	"github.com/crowquillx/silo-theme-songs/pkg/engine"
	"github.com/crowquillx/silo-theme-songs/pkg/provider"
)

// relevelable finds a saved theme of the candidate that differs from what a new
// download would give only in its volume, and the level it was saved for.
//
// A theme is made from a saved one only once per download, so that encoding
// losses cannot add up; the next change downloads it again. That one time also
// counts for a saved theme that was never encoded, such as an MP3 kept as it
// was: records do not tell those apart.
func relevelable(records []engine.Record, d destinations.Destination, c Candidate) (old engine.Record, from float64, ok bool) {
	id := sourceID(c)
	for _, rec := range records {
		if rec.LibraryID != d.LibraryID || rec.LocalPath != d.LocalPath || rec.SourceID != id || rec.Status != engine.Discovered || rec.Releveled {
			continue
		}
		if rec.Audio == "" {
			// The source's own level, as in records from before the volume
			// setting. Only an MP3 source was then saved as it is; any other was
			// converted, and a download would encode it once less.
			if c.Extract || c.Extension != "mp3" {
				continue
			}
			return rec, 0, true
		}
		level, isLevel := strings.CutPrefix(rec.Audio, "loudness:")
		if from, err := strconv.ParseFloat(level, 64); isLevel && err == nil && from != 0 {
			return rec, from, true
		}
	}
	return engine.Record{}, 0, false
}

// relevel replaces a theme that differs from the settings only in its volume
// with one made from the saved file, instead of downloading it again. The old
// theme stays for removeMismatched. done is false when the theme has to be
// downloaded after all, which is the answer to every doubt. ok is false when
// the folder no longer resolves, which resolve has then reported.
//
// The checks and their order are those of a download. A removed video does not
// matter, and nothing is learned about it. Without redownload, a theme saved at
// another volume counts as existing and never gets here.
func (s *Server) relevel(r *run, src *source, target Target, dest destinations.Destination, records []engine.Record, c Candidate, out Row, resolve func() ([]destinations.Destination, bool), reset func()) (done, ok bool) {
	ctx, store, profile := r.ctx, src.engine, r.cfg.audioProfile()
	p, can := src.provider.(Releveler)
	if !can || profile == "" {
		return false, true
	}
	old, from, found := relevelable(records, dest, c)
	if !found || p.CanRelevel(ctx) != nil {
		return false, true
	}
	report := func(action, reason string) (done, ok bool) {
		out.Action, out.Reason = action, reason
		r.report.add(out)
		return true, true
	}
	if r.preview {
		return report("would_download", "replaces the current theme: the volume does not match Theme volume; made from the saved theme if possible")
	}
	if r.cfg.MaxDownloads > 0 && r.report.Downloaded >= r.cfg.MaxDownloads {
		return report("deferred", "per-run download limit; the next run continues")
	}
	if blocked(records, dest) {
		return report("destination_unconfirmed", "waiting for Silo to list the previous theme in this folder")
	}
	reset()
	fresh, ok := resolve()
	if !ok {
		return false, false
	}
	if !slices.Contains(fresh, dest) {
		return report("refused", errDestinationChanged.Error())
	}
	if reason := existingAudio(dest, records, os.ReadDir); reason != "" {
		return report("preserved", reason)
	}
	if confirmer, isConfirmer := src.provider.(Confirmer); isConfirmer {
		// A replaced link needs a download. When the service does not answer,
		// the saved audio is still that of the link last known, and a later run
		// notices a replaced one.
		current, err := confirmer.Confirm(ctx, target, c)
		unanswered := provider.IsCode(err, provider.Transient) || errors.Is(err, context.DeadlineExceeded)
		if ctx.Err() != nil || err != nil && !unanswered || err == nil && current.ID != c.ID {
			return false, true
		}
	}
	s.setProgress("%s: changing the volume of %s", taskName(r.mode), out.Item)
	staged, err := p.Relevel(ctx, from, func(ctx context.Context, w io.Writer) error { return store.CopyTheme(ctx, old, w) })
	reset()
	if err != nil {
		s.log.Info("cannot change the volume of the saved theme; downloading it again", "item", out.Item, "season", out.Season, "reason", err)
		return false, true
	}
	output := c
	output.Extension = staged.Format
	published, err := store.PublishReleveled(ctx, dest, old.SourceID, profile, filename(src.name, output, profileTag(profile)), staged.Path, func(ctx context.Context) error { return revalidate(ctx, r.api, r.cfg, dest) })
	reset()
	if closeErr := staged.Close(); closeErr != nil {
		r.report.Errors = append(r.report.Errors, closeErr.Error())
	}
	if err != nil {
		s.log.Warn("publication refused", "item", out.Item, "season", out.Season, "error", err)
		return report("refused", err.Error())
	}
	s.log.Info("theme volume changed", "item", out.Item, "season", out.Season, "destination", dest.ServerPath, "source", out.Source)
	r.report.Downloaded++
	s.confirm(r, src, published)
	return report("downloaded", "replaces the current theme: new volume, made from the saved theme")
}
