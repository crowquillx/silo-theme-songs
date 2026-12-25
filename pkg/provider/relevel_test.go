package provider

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// savedTheme gives Relevel the file at path.
func savedTheme(path string) func(context.Context, io.Writer) error {
	return func(_ context.Context, w io.Writer) error {
		data, err := os.ReadFile(path)
		if err == nil {
			_, err = w.Write(data)
		}
		return err
	}
}

// measuredLevel returns a file's loudness and true peak.
func measuredLevel(t *testing.T, d *Downloader, path string) (level, peak float64) {
	t.Helper()
	i, tp, err := d.ebur128Totals(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	level, _ = strconv.ParseFloat(i, 64)
	peak, _ = strconv.ParseFloat(tp, 64)
	return level, peak
}

// A theme made from the saved one is as loud as a new download, whatever its
// channels and sample rate, and is an ordinary MP3.
func TestRealRelevelMatchesADownload(t *testing.T) {
	paths := requireFFmpeg(t)
	for _, tc := range []struct {
		name, ext, rate, channels string
		from, to                  float64
	}{
		{"stereo, quieter", "ogg", "48000", "2", -16, -20},
		{"stereo, louder", "ogg", "48000", "2", -23, -16},
		{"mono", "ogg", "44100", "1", -16, -23},
		{"22 kHz", "ogg", "22050", "2", -16, -20},
		{"8 kHz mono", "flac", "8000", "1", -20, -16},
		{"MP3 source", "mp3", "44100", "2", -16, -20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			input := filepath.Join(t.TempDir(), "source."+tc.ext)
			ffmpegCommand(t, paths.FFmpeg, "-f", "lavfi", "-i", "anoisesrc=color=pink:duration=2:sample_rate=48000:seed=1", "-af", "volume=0.4", "-ar", tc.rate, "-ac", tc.channels, input)
			body, err := os.ReadFile(input)
			if err != nil {
				t.Fatal(err)
			}
			d, source := fixtureDownload(t, paths, tc.ext, body)
			fetch := func(level float64) *StagedAudio {
				d.Loudness = level
				staged, err := d.Fetch(context.Background(), source)
				if err != nil {
					t.Fatal(err)
				}
				return staged
			}
			old, direct := fetch(tc.from), fetch(tc.to)
			local, err := d.Relevel(context.Background(), tc.from, savedTheme(old.Path))
			if err != nil {
				t.Fatal(err)
			}
			got, _ := measuredLevel(t, d, local.Path)
			want, _ := measuredLevel(t, d, direct.Path)
			t.Logf("made from the saved theme %.1f LUFS, downloaded %.1f", got, want)
			if math.Abs(got-tc.to) > 0.5 || math.Abs(got-want) > 0.5 {
				t.Errorf("%.1f LUFS, a download gives %.1f, want %.0f", got, want, tc.to)
			}
			audio, err := d.probe(context.Background(), local.Path, "mp3")
			if err != nil || strconv.Itoa(audio.Channels) != tc.channels || local.Format != "mp3" {
				t.Errorf("result %+v %+v %v", local, audio, err)
			}
			for _, s := range []*StagedAudio{old, direct, local} {
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
			assertNoStaging(t, d.StageParent)
		})
	}
}

// Themes for which a download could give something else are refused.
func TestRealRelevelRefusesDoubtfulThemes(t *testing.T) {
	paths := requireFFmpeg(t)
	const pink = "anoisesrc=color=pink:duration=2:sample_rate=44100:seed=1"
	const peaky = "volume='if(lt(mod(t,1),0.05),6,0.05)':eval=frame"
	for _, tc := range []struct {
		name, source, filter string
		from, to             float64
		op                   string
	}{
		{"peaks kept it below its level", "sine=frequency=3000:duration=2", peaky, -11, -30, "saved theme's level"},
		{"peaks do not allow the new level", "sine=frequency=3000:duration=2", peaky, 0, -10, "saved theme's peaks"},
		{"silent, from its own level", "anullsrc=duration=1", "anull", 0, -20, "saved theme's peaks"},
		{"silent", "anullsrc=duration=1", "anull", -16, -20, "saved theme's level"},
		{"not at the recorded level", pink, "volume=0.02", -16, -20, "saved theme's level"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			input := filepath.Join(t.TempDir(), "saved.mp3")
			ffmpegCommand(t, paths.FFmpeg, "-f", "lavfi", "-i", tc.source, "-af", tc.filter, input)
			d := &Downloader{Tools: paths, StageParent: t.TempDir(), Loudness: tc.to}
			_, err := d.Relevel(context.Background(), tc.from, savedTheme(input))
			var e *Error
			if !errors.As(err, &e) || e.Op != tc.op {
				t.Fatalf("got %v, want %s", err, tc.op)
			}
			assertNoStaging(t, d.StageParent)
		})
	}
}

const mp3Probe = `echo '{"format":{"format_name":"mp3"},"streams":[{"codec_type":"audio","codec_name":"mp3","channels":2}]}'`

// relevelTools has an FFmpeg that measures -16 LUFS with ebur128 and runs
// encode for a conversion. yt-dlp and the JavaScript runtime are missing.
func relevelTools(t *testing.T, ebur128, encode string) ToolPaths {
	t.Helper()
	paths := tools(t, "exit 1", mp3Probe)
	paths.YTDLP, paths.JSRuntime = "/nonexistent/yt-dlp", "node:/nonexistent/node"
	paths.FFmpeg = script(t, t.TempDir(), "ffmpeg", "if [ \"$1\" = '-version' ]; then echo 'ffmpeg version 7.1'; exit 0; fi\nfor last do :; done\ncase \"$*\" in\n"+
		"*ebur128=*) "+ebur128+";;\n*loudnorm=*) echo '{\"input_i\" : \"-16.0\", \"input_tp\" : \"-9.0\"}' >&2;;\n*) "+encode+";;\nesac")
	return paths
}

const measuresMinus16 = "printf 'Summary:\\n  Integrated loudness:\\n    I:  -16.0 LUFS\\n  True peak:\\n    Peak:  -9.0 dBFS\\n' >&2"

func TestRelevelFailuresCleanStaging(t *testing.T) {
	const encodes = "printf new > \"$last\""
	changed := errors.New("managed theme checksum changed")
	saved := func(_ context.Context, w io.Writer) error { _, err := io.WriteString(w, "saved"); return err }
	for _, tc := range []struct {
		name, ebur128, encode string
		saved                 func(context.Context, io.Writer) error
		maxBytes              int64
		want                  func(error) bool
	}{
		{"works", measuresMinus16, encodes, saved, 100, func(err error) bool { return err == nil }},
		{"copied only in part", measuresMinus16, encodes, func(_ context.Context, w io.Writer) error { io.WriteString(w, "sav"); return changed }, 100, func(err error) bool { return errors.Is(err, changed) }},
		{"larger than allowed", measuresMinus16, encodes, saved, 4, func(err error) bool { return IsCode(err, LimitExceeded) }},
		{"no measurement", "echo \"No such filter: 'ebur128'\" >&2; exit 8", encodes, saved, 100, func(err error) bool { return IsCode(err, InvalidAudio) }},
		{"failed encoder", measuresMinus16, "exit 1", saved, 100, func(err error) bool { return IsCode(err, InvalidAudio) }},
		{"empty output", measuresMinus16, "touch \"$last\"", saved, 100, func(err error) bool { return IsCode(err, InvalidAudio) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &Downloader{Tools: relevelTools(t, tc.ebur128, tc.encode), StageParent: t.TempDir(), Loudness: -20, MaxBytes: tc.maxBytes}
			staged, err := d.Relevel(context.Background(), -16, tc.saved)
			if !tc.want(err) {
				t.Fatalf("got %v", err)
			}
			if err == nil {
				if data, _ := os.ReadFile(staged.Path); string(data) != "new" || staged.Size != 3 {
					t.Fatalf("staged %+v %q", staged, data)
				}
				staged.Close()
			}
			assertNoStaging(t, d.StageParent)
		})
	}
	d := &Downloader{Tools: relevelTools(t, measuresMinus16, encodes), StageParent: t.TempDir()}
	if _, err := d.Relevel(context.Background(), -16, saved); err == nil {
		t.Fatal("changed the volume with leveling off")
	}
}

// Neither a paused YouTube, a broken or missing yt-dlp nor the installer has a
// part in it, and it tells the breaker nothing.
func TestRelevelLeavesYouTubeAlone(t *testing.T) {
	installer := &fakeInstaller{}
	limiter := newYouTubeLimiter(0)
	release, err := limiter.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release(nil)
	until := time.Now().Add(time.Hour)
	d := &Downloader{Tools: relevelTools(t, measuresMinus16, "printf new > \"$last\""), Installer: installer, StageParent: t.TempDir(), Loudness: -20, brokenUntil: until, youtube: limiter}
	d.failedVideos = map[[32]byte]struct{}{{1}: {}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	staged, err := d.Relevel(ctx, -16, func(_ context.Context, w io.Writer) error { _, err := w.Write([]byte("saved")); return err })
	if err != nil {
		t.Fatal(err)
	}
	staged.Close()
	if installer.calls != 0 || installer.stale || !d.brokenUntil.Equal(until) || len(d.failedVideos) != 1 {
		t.Fatalf("installer %+v, paused until %v, failed videos %d", installer, d.brokenUntil, len(d.failedVideos))
	}
}

// An MP3 that already has the new level is copied, not encoded again.
func TestRelevelKeepsAnMP3AtTheLevel(t *testing.T) {
	d := &Downloader{Tools: relevelTools(t, measuresMinus16, "exit 1"), StageParent: t.TempDir(), Loudness: -16}
	staged, err := d.Relevel(context.Background(), 0, func(_ context.Context, w io.Writer) error { _, err := w.Write([]byte("saved")); return err })
	if err != nil {
		t.Fatal(err)
	}
	defer staged.Close()
	if data, _ := os.ReadFile(staged.Path); !bytes.Equal(data, []byte("saved")) {
		t.Fatalf("staged %q", data)
	}
}
