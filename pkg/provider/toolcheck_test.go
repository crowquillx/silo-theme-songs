package provider

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// countedTool writes a tool that logs each start, and returns its path and a
// function that counts the starts so far.
func countedTool(t *testing.T, name, body string) (string, func() int) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "starts")
	path := script(t, t.TempDir(), name, "echo x >> '"+log+"'\n"+body)
	return path, func() int {
		data, err := os.ReadFile(log)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return strings.Count(string(data), "x")
	}
}

func TestToolCheckRunsOnceUntilTheToolChanges(t *testing.T) {
	ctx := context.Background()
	path, starts := countedTool(t, "ffmpeg", "echo 'ffmpeg version 7.1'")
	check := func(wantVersion string, wantStarts int) {
		t.Helper()
		version, err := checkTool(ctx, path, "ffmpeg", "-version")
		if err != nil || version != wantVersion || starts() != wantStarts {
			t.Fatalf("version=%q starts=%d err=%v, want %q after %d starts", version, starts(), err, wantVersion, wantStarts)
		}
	}
	check("7.1", 1)
	check("7.1", 1)

	// Updated in place: only the modification time differs.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	updated := []byte(strings.Replace(string(body), "7.1", "7.2", 1))
	later := info.ModTime().Add(time.Second)
	if err := errors.Join(os.WriteFile(path, updated, 0700), os.Chtimes(path, later, later)); err != nil {
		t.Fatal(err)
	}
	check("7.2", 2)
	check("7.2", 2)

	// Replaced by a file of the same size and time: only the inode differs.
	next := path + ".new"
	replacement := []byte(strings.Replace(string(body), "7.1", "7.3", 1))
	if err := errors.Join(os.WriteFile(next, replacement, 0700), os.Chtimes(next, later, later), os.Rename(next, path)); err != nil {
		t.Fatal(err)
	}
	check("7.3", 3)

	// A remembered tool that is gone or no longer executable is missing.
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := checkTool(ctx, path, "ffmpeg", "-version"); !IsCode(err, MissingTool) {
		t.Fatalf("tool that is not executable: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := checkTool(ctx, path, "ffmpeg", "-version"); !IsCode(err, MissingTool) {
		t.Fatalf("removed tool: %v", err)
	}
}

func TestToolCheckFollowsSymlinks(t *testing.T) {
	old, _ := countedTool(t, "ffmpeg", "echo 'ffmpeg version 7.1'")
	updated, _ := countedTool(t, "ffmpeg", "echo 'ffmpeg version 8.0'")
	link := filepath.Join(t.TempDir(), "ffmpeg")
	for _, tc := range []struct{ target, want string }{{old, "7.1"}, {updated, "8.0"}} {
		os.Remove(link)
		if err := os.Symlink(tc.target, link); err != nil {
			t.Fatal(err)
		}
		if version, err := checkTool(context.Background(), link, "ffmpeg", "-version"); err != nil || version != tc.want {
			t.Fatalf("version=%q err=%v, want %q", version, err, tc.want)
		}
	}
}

func TestFailedToolCheckIsNotRemembered(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "ready")
	path, starts := countedTool(t, "ffmpeg", "[ -e '"+ready+"' ] || exit 1\necho 'ffmpeg version 7.1'")
	for want := 1; want <= 2; want++ {
		if _, err := checkTool(context.Background(), path, "ffmpeg", "-version"); !IsCode(err, MissingTool) || starts() != want {
			t.Fatalf("check %d: starts=%d err=%v", want, starts(), err)
		}
	}
	if err := os.WriteFile(ready, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := checkTool(context.Background(), path, "ffmpeg", "-version"); err != nil || starts() != 3 {
		t.Fatalf("tool that works now: starts=%d err=%v", starts(), err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := checkTool(canceled, path, "ffmpeg", "-version"); !errors.Is(err, context.Canceled) {
		t.Fatalf("remembered tool hid the cancellation: %v", err)
	}
}

// A shared library or interpreter can disappear without the tool's own file
// changing. The first theme reports it, and the next check sees it.
func TestToolThatCannotRunIsForgotten(t *testing.T) {
	broken := filepath.Join(t.TempDir(), "broken")
	path, starts := countedTool(t, "ffprobe", "[ -e '"+broken+"' ] && exit 127\necho 'ffprobe version 7.1'")
	d := &Downloader{Tools: ToolPaths{FFprobe: path}}
	if _, err := d.Preflight(context.Background(), Source{Format: "mp3"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(broken, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.probe(context.Background(), "/nonexistent/theme.mp3", "mp3"); !IsCode(err, MissingTool) {
		t.Fatalf("probe with a broken ffprobe: %v", err)
	}
	if _, err := d.Preflight(context.Background(), Source{Format: "mp3"}); !IsCode(err, MissingTool) || starts() != 3 {
		t.Fatalf("broken tool still remembered: starts=%d err=%v", starts(), err)
	}
}

func TestToolThatCrashesIsForgotten(t *testing.T) {
	path, starts := countedTool(t, "ffprobe", "[ \"$1\" = -version ] || kill -SEGV $$\necho 'ffprobe version 7.1'")
	d := &Downloader{Tools: ToolPaths{FFprobe: path}}
	for want := 1; want <= 3; want += 2 {
		if _, err := d.Preflight(context.Background(), Source{Format: "mp3"}); err != nil || starts() != want {
			t.Fatalf("starts=%d err=%v, want %d", starts(), err, want)
		}
		if _, err := d.probe(context.Background(), "/nonexistent/theme.mp3", "mp3"); !IsCode(err, InvalidAudio) {
			t.Fatalf("probe that crashes: %v", err)
		}
	}
}

// Nix's FFmpeg 9.0.2 prints 4098 bytes.
func TestToolCheckAcceptsLongBuildOptions(t *testing.T) {
	path := script(t, t.TempDir(), "ffmpeg", "echo 'ffmpeg version 9.0.2'\nprintf 'configuration: %08000d' 0")
	if version, err := checkTool(context.Background(), path, "ffmpeg", "-version"); err != nil || version != "9.0.2" {
		t.Fatalf("version=%q err=%v", version, err)
	}
}

func TestToolThatCannotStartIsForgotten(t *testing.T) {
	path, starts := countedTool(t, "ffprobe", "echo 'ffprobe version 7.1'")
	d := &Downloader{Tools: ToolPaths{FFprobe: path}}
	if _, err := d.Preflight(context.Background(), Source{Format: "mp3"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.probe(context.Background(), "/nonexistent/theme.mp3", "mp3"); !IsCode(err, MissingTool) {
		t.Fatalf("probe that cannot start: %v", err)
	}
	if err := os.Chmod(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Preflight(context.Background(), Source{Format: "mp3"}); err != nil || starts() != 2 {
		t.Fatalf("tool not checked again: starts=%d err=%v", starts(), err)
	}
}

func TestExtractionForgetsToolsThatMayBeBroken(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		code       Code
		starts     int
	}{
		{"no JavaScript runtime", "echo 'No supported JavaScript runtime' >&2; exit 1", MissingTool, 2},
		{"unexplained", "echo 'cannot load library' >&2; exit 255", UnavailableMedia, 2},
		{"video is gone", "echo 'This video has been removed' >&2; exit 1", UnavailableMedia, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := tools(t, "", "exit 1")
			ytdlp, ytdlpChecks := countedTool(t, "yt-dlp", "if [ \"$1\" = '--version' ]; then echo 2026.09.01; exit 0; fi\n"+tc.body)
			node, nodeChecks := countedTool(t, "node", "echo v22.0.0")
			paths.YTDLP, paths.JSRuntime = ytdlp, "node:"+node
			d := &Downloader{youtube: newYouTubeLimiter(0), Tools: paths, StageParent: t.TempDir()}
			for range 2 {
				if _, err := d.Fetch(context.Background(), Source{URL: "https://youtu.be/abcdefghijk", Origin: "themerrdb", Format: "mp3", Extract: true}); !IsCode(err, tc.code) {
					t.Fatalf("download: %v", err)
				}
			}
			// yt-dlp itself also starts once per download.
			if ytdlpChecks()-2 != tc.starts || nodeChecks() != tc.starts {
				t.Fatalf("yt-dlp checked %d times, node %d, want %d", ytdlpChecks()-2, nodeChecks(), tc.starts)
			}
		})
	}
}

func TestToolCheckAcceptsYTDLPRevision(t *testing.T) {
	path := script(t, t.TempDir(), "yt-dlp", "echo 2026.12.01.1")
	if version, err := checkTool(context.Background(), path, "yt-dlp", "--version"); err != nil || version != "2026.12.01.1" {
		t.Fatalf("version=%q err=%v", version, err)
	}
}
