package provider

import (
	"context"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
)

// savedLevelMargin is how far a saved theme may measure from the level it was
// saved for, in dB: minGain for an MP3 kept as it was, plus what an encoder and
// two ways of measuring add. A theme further off never reached its level,
// because of its peaks or its silence.
const savedLevelMargin = 0.8

// CanRelevel reports why Relevel cannot run here. Unlike a download it never
// needs yt-dlp.
func (d *Downloader) CanRelevel(ctx context.Context) error {
	if d.Loudness == 0 {
		return &Error{InvalidAudio, "no loudness to level to"}
	}
	_, err := d.Preflight(ctx, Source{Format: "mp3"})
	return err
}

// Relevel makes a theme at d.Loudness from a saved MP3 instead of its source,
// re-encoding it once. saved writes the theme, and fails unless it is the one
// that was published. from is the level it was saved for, or 0 when it has its
// source's own level.
//
// It refuses whatever could end up unlike a new download: a theme that is not
// at the level it was saved for, and one whose peaks do not allow the new level.
// It asks no outside service and leaves the YouTube limits alone.
func (d *Downloader) Relevel(ctx context.Context, from float64, saved func(context.Context, io.Writer) error) (_ *StagedAudio, err error) {
	if err := d.CanRelevel(ctx); err != nil {
		return nil, err
	}
	max, duration := d.limits()
	ctx, cancel := context.WithTimeout(ctx, duration)
	defer cancel()
	if d.StageParent == "" {
		return nil, &Error{Malformed, "stage parent"}
	}
	dir, err := os.MkdirTemp(d.StageParent, ".silo-theme-provider-")
	if err != nil {
		return nil, &Error{Transient, "staging"}
	}
	defer func() {
		if err != nil {
			os.RemoveAll(dir)
		}
	}()
	path := filepath.Join(dir, "theme.mp3")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, &Error{Transient, "staging"}
	}
	err = saved(ctx, f)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, &Error{Transient, "staging"}
	}
	if info.Size() > max {
		return nil, &Error{LimitExceeded, "staged size"}
	}
	audio, err := d.probe(ctx, path, "mp3")
	if err != nil {
		return nil, err
	}
	integrated, truePeak, err := d.ebur128Totals(ctx, path)
	if err != nil {
		return nil, err
	}
	level, err := strconv.ParseFloat(integrated, 64)
	if err != nil || from != 0 && !(math.Abs(level-from) <= savedLevelMargin) {
		return nil, &Error{InvalidAudio, "saved theme's level"}
	}
	gain, err := normalizationGain(d.Loudness, integrated, truePeak)
	if err != nil {
		return nil, err
	}
	if gain != d.Loudness-level {
		return nil, &Error{InvalidAudio, "saved theme's peaks"}
	}
	if math.Abs(gain) >= minGain {
		if path, info, err = d.encode(ctx, dir, path, audio, gain, max); err != nil {
			return nil, err
		}
	}
	return &StagedAudio{Path: path, Format: "mp3", Size: info.Size(), dir: dir}, nil
}
