package provider

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestNormalizationGain(t *testing.T) {
	for _, tc := range []struct {
		name, i, tp string
		want        float64
	}{
		{"quiet theme is raised", "-30", "-20", 14},
		{"loud theme is lowered", "-8", "-0.2", -8},
		{"peaks limit the boost", "-26", "-4", 3},
		{"silence keeps its level", "-inf", "-inf", 0},
		{"ebur128 silence keeps its level", "-70.0", "-inf", 0},
		{"boost is bounded", "-69", "-60", 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizationGain(-16, tc.i, tc.tp)
			if err != nil || math.Abs(got-tc.want) > 1e-9 {
				t.Fatalf("gain=%v err=%v, want %v", got, err, tc.want)
			}
		})
	}
	if _, err := normalizationGain(-16, "loud", "-1"); !IsCode(err, InvalidAudio) {
		t.Fatalf("unreadable measurement: %v", err)
	}
}

func TestExtractedAudioKeepsTheSourceCodec(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"theme.webm.part", "deno", "theme.opus"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	path, format, err := extractedAudio(dir)
	if err != nil || filepath.Base(path) != "theme.opus" || format != "opus" {
		t.Fatalf("path=%s format=%s err=%v", path, format, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "theme.m4a"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := extractedAudio(dir); !IsCode(err, InvalidAudio) {
		t.Fatalf("several files accepted: %v", err)
	}
	if _, _, err := extractedAudio(t.TempDir()); !IsCode(err, UnavailableMedia) {
		t.Fatalf("no file: %v", err)
	}
}

var integratedLoudness = regexp.MustCompile(`"input_i" : "(-?[0-9.]+)"`)

func measure(t *testing.T, ffmpeg, path string) float64 {
	t.Helper()
	out := ffmpegCommand(t, ffmpeg, "-v", "info", "-i", path, "-af", "loudnorm=print_format=json", "-f", "null", "-")
	m := integratedLoudness.FindSubmatch(out)
	if m == nil {
		t.Fatalf("no measurement: %s", out)
	}
	v, _ := strconv.ParseFloat(string(m[1]), 64)
	return v
}

// Themes as quiet as an old film score and as loud as an anime opening come
// out at the same level.
func TestRealLoudnessNormalization(t *testing.T) {
	paths := requireFFmpeg(t)
	for _, tc := range []struct {
		name, ext, codec string
		volume           float64
	}{
		{"quiet-ogg", "ogg", "libvorbis", 0.03},
		{"loud-ogg", "ogg", "libvorbis", 3},
		{"quiet-mp3", "mp3", "libmp3lame", 0.03},
		{"loud-mp3", "mp3", "libmp3lame", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := filepath.Join(t.TempDir(), "source."+tc.ext)
			// Pink noise has music's spread of frequencies; a sine wave
			// would measure differently through the K-weighting.
			ffmpegCommand(t, paths.FFmpeg, "-f", "lavfi", "-i", "anoisesrc=color=pink:duration=4:sample_rate=48000:seed=1", "-af", "volume="+strconv.FormatFloat(tc.volume, 'f', 2, 64), "-ac", "2", "-c:a", tc.codec, input)
			body, err := os.ReadFile(input)
			if err != nil {
				t.Fatal(err)
			}
			d, source := fixtureDownload(t, paths, tc.ext, body)
			d.Loudness = -16
			staged, err := d.Fetch(context.Background(), source)
			if err != nil {
				t.Fatal(err)
			}
			defer staged.Close()
			before, after := measure(t, paths.FFmpeg, input), measure(t, paths.FFmpeg, staged.Path)
			if math.Abs(before+16) < 2 {
				t.Fatalf("fixture already at the target: %.1f LUFS", before)
			}
			t.Logf("%.1f LUFS → %.1f LUFS", before, after)
			if math.Abs(after+16) > 1 {
				t.Fatalf("%.1f LUFS became %.1f, want -16", before, after)
			}
			if staged.Close() != nil {
				t.Fatal("close")
			}
			assertNoStaging(t, d.StageParent)
		})
	}
}

// ebur128 and loudnorm give the same gain for every shape of source.
func TestRealLoudnessMeasurementsAgree(t *testing.T) {
	paths := requireFFmpeg(t)
	d := &Downloader{Tools: paths, Loudness: -16}
	const pink = "anoisesrc=color=pink:duration=2:sample_rate=48000:seed=1"
	for _, tc := range []struct {
		name, source, filter, rate, channels, ext string
		silent                                    bool
	}{
		{"stereo", pink, "volume=0.5", "48000", "2", "ogg", false},
		{"mono", pink, "volume=0.5", "44100", "1", "flac", false},
		{"surround", pink, "volume=0.5", "48000", "6", "flac", false},
		{"clipped", pink, "volume=6", "44100", "2", "mp3", false},
		{"peaks limit the boost", "sine=frequency=3000:duration=2", "volume='if(lt(mod(t,1),0.05),6,0.05)':eval=frame", "48000", "2", "flac", false},
		{"8 kHz", pink, "volume=0.5", "8000", "1", "mp3", false},
		{"half a second", "sine=frequency=440:duration=0.5", "volume=0.5", "44100", "2", "mp3", false},
		{"too short to measure", "sine=frequency=440:duration=0.2", "volume=0.5", "44100", "2", "flac", true},
		{"silence", "anullsrc=duration=1", "anull", "44100", "2", "mp3", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			input := filepath.Join(t.TempDir(), "source."+tc.ext)
			ffmpegCommand(t, paths.FFmpeg, "-f", "lavfi", "-i", tc.source, "-af", tc.filter, "-ar", tc.rate, "-ac", tc.channels, input)
			got, err := d.ebur128Gain(context.Background(), input)
			if err != nil {
				t.Fatal(err)
			}
			want, err := d.loudnormGain(context.Background(), input)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("ebur128 %.2f dB, loudnorm %.2f dB", got, want)
			if math.Abs(got-want) >= loudnormMargin || tc.silent != (got == 0) || tc.silent != (want == 0) {
				t.Fatalf("ebur128 gives %.2f dB, loudnorm %.2f", got, want)
			}
		})
	}
}

func TestLoudnormMeasuresWhenEBUR128CannotDecide(t *testing.T) {
	summary := func(loudness, peak string) string {
		return "printf '[Parsed_ebur128_0 @ 0x1] Summary:\\n\\n  Integrated loudness:\\n    I:         " + loudness + " LUFS\\n    Threshold: -27.0 LUFS\\n\\n  True peak:\\n    Peak:       " + peak + " dBFS\\n' >&2"
	}
	for _, tc := range []struct {
		name, ebur128, loudnorm, format string
		want                            float64
		filters                         string
		code                            Code
	}{
		{"ebur128 is enough", summary("-20.0", "-9.0"), "-20.04", "mp3", 4, "ebur128", ""},
		{"ebur128 is missing", "echo \"No such filter: 'ebur128'\" >&2; exit 8", "-20.04", "ogg", 4.04, "ebur128 loudnorm", ""},
		{"no summary", "echo done >&2", "-20.04", "ogg", 4.04, "ebur128 loudnorm", ""},
		{"unreadable summary", summary("loud", "-9.0"), "-20.04", "ogg", 4.04, "ebur128 loudnorm", ""},
		{"louder than ebur128 can show", summary("10.0", "14.0"), "12.04", "ogg", -28.04, "ebur128 loudnorm", ""},
		{"MP3 near the re-encode threshold", summary("-16.5", "-9.0"), "-16.46", "mp3", 0.46, "ebur128 loudnorm", ""},
		{"MP3 near the threshold for a cut", summary("-15.5", "-9.0"), "-15.54", "mp3", -0.46, "ebur128 loudnorm", ""},
		{"MP3 near the threshold at a low sample rate", summary("-15.0", "-9.0"), "-15.52", "mp3", -0.48, "ebur128 loudnorm", ""},
		{"other formats are encoded anyway", summary("-16.5", "-9.0"), "-16.46", "ogg", 0.5, "ebur128", ""},
		{"neither can be read", "exit 1", "loud", "ogg", 0, "ebur128 loudnorm", InvalidAudio},
		{"FFmpeg cannot run", "exit 127", "-20.04", "ogg", 0, "ebur128", MissingTool},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "filters")
			ffmpeg := script(t, t.TempDir(), "ffmpeg", "case \"$*\" in\n*ebur128=*) echo ebur128 >> '"+log+"'; "+tc.ebur128+";;\n"+
				"*loudnorm=*) echo loudnorm >> '"+log+"'; echo '{\"input_i\" : \""+tc.loudnorm+"\", \"input_tp\" : \"-9.00\"}' >&2;;\nesac")
			d := &Downloader{Tools: ToolPaths{FFmpeg: ffmpeg}, Loudness: -16}
			gain, err := d.loudnessGain(context.Background(), "theme."+tc.format, tc.format)
			if tc.code != "" && !IsCode(err, tc.code) || tc.code == "" && (err != nil || math.Abs(gain-tc.want) > 1e-9) {
				t.Fatalf("gain=%v err=%v, want %v %s", gain, err, tc.want, tc.code)
			}
			ran, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(strings.Fields(string(ran)), " "); got != tc.filters {
				t.Fatalf("measured with %q, want %q", got, tc.filters)
			}
		})
	}
}

// Off keeps an MP3 byte for byte; TestRealMP3Downloads covers that.
func TestLoudnessNeedsFFmpegEvenForMP3(t *testing.T) {
	paths := tools(t, "exit 1", "exit 1")
	paths.FFmpeg = "/nonexistent/ffmpeg"
	d, source := fixtureDownload(t, paths, "mp3", nil)
	if _, err := d.Preflight(context.Background(), source); err != nil {
		t.Fatalf("MP3 without loudness needs no FFmpeg: %v", err)
	}
	d.Loudness = -16
	if _, err := d.Preflight(context.Background(), source); !IsCode(err, MissingTool) {
		t.Fatalf("loudness preflight: %v", err)
	}
}
