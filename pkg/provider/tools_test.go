package provider

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultToolPrefersSiloBundle(t *testing.T) {
	old := bundledFFmpegDirs
	t.Cleanup(func() { bundledFFmpegDirs = old })
	silo, jellyfin := t.TempDir(), t.TempDir()
	bundledFFmpegDirs = []string{silo, jellyfin}
	t.Setenv("PATH", t.TempDir())
	siloTool, jellyfinTool := filepath.Join(silo, "ffmpeg"), filepath.Join(jellyfin, "ffmpeg")
	if got := BundledTool("ffmpeg"); got != siloTool {
		t.Fatalf("default path %q, want Silo FFmpeg", got)
	}
	for _, setting := range []string{"", siloTool, jellyfinTool} {
		if got := DefaultTool(setting, "ffmpeg"); got != "ffmpeg" {
			t.Fatalf("%q without a bundle resolved to %q", setting, got)
		}
	}
	install := func(path string) {
		if e := os.WriteFile(path, []byte("#!/bin/sh\n"), 0755); e != nil {
			t.Fatal(e)
		}
	}
	// Older Silo images ship only jellyfin-ffmpeg.
	install(jellyfinTool)
	for _, setting := range []string{"", "ffmpeg", siloTool, jellyfinTool} {
		if got := DefaultTool(setting, "ffmpeg"); got != jellyfinTool {
			t.Fatalf("%q resolved to %q, want jellyfin-ffmpeg", setting, got)
		}
	}
	// Current images ship Silo FFmpeg; a saved jellyfin-ffmpeg path that is
	// gone after the upgrade follows it.
	install(siloTool)
	for _, setting := range []string{"", "ffmpeg", siloTool} {
		if got := DefaultTool(setting, "ffmpeg"); got != siloTool {
			t.Fatalf("%q resolved to %q, want Silo FFmpeg", setting, got)
		}
	}
	if got := DefaultTool(jellyfinTool, "ffmpeg"); got != jellyfinTool {
		t.Fatalf("installed jellyfin-ffmpeg setting replaced with %q", got)
	}
	if e := os.Remove(jellyfinTool); e != nil {
		t.Fatal(e)
	}
	if got := DefaultTool(jellyfinTool, "ffmpeg"); got != siloTool {
		t.Fatalf("removed jellyfin-ffmpeg setting resolved to %q, want Silo FFmpeg", got)
	}
	if got := DefaultTool("/opt/ffmpeg/bin/ffmpeg", "ffmpeg"); got != "/opt/ffmpeg/bin/ffmpeg" {
		t.Fatalf("explicit path replaced with %q", got)
	}
	onPath := t.TempDir()
	if e := os.WriteFile(filepath.Join(onPath, "ffmpeg"), []byte("#!/bin/sh\n"), 0755); e != nil {
		t.Fatal(e)
	}
	t.Setenv("PATH", onPath)
	if got := DefaultTool("ffmpeg", "ffmpeg"); got != "ffmpeg" {
		t.Fatalf("PATH copy replaced with %q", got)
	}
}

type fakeInstaller struct {
	ytdlp, deno string
	calls       int
	stale       bool
}

func (f *fakeInstaller) YTDLP(context.Context) (string, error) { f.calls++; return f.ytdlp, nil }
func (f *fakeInstaller) Deno(context.Context) (string, error)  { f.calls++; return f.deno, nil }
func (f *fakeInstaller) MarkStale()                            { f.stale = true }

func TestInstallerFillsMissingYouTubeTools(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	paths := tools(t, "", "")
	managed := &fakeInstaller{
		ytdlp: script(t, t.TempDir(), "yt-dlp_linux", "echo 2026.10.21"),
		deno:  script(t, t.TempDir(), "deno", "echo 'deno 2.9.8 (stable, release, x86_64-unknown-linux-gnu)'"),
	}
	d := &Downloader{Tools: ToolPaths{YTDLP: "yt-dlp", FFmpeg: paths.FFmpeg, FFprobe: paths.FFprobe}, Installer: managed}
	v, err := d.Preflight(context.Background(), Source{Format: "mp3", Extract: true})
	if err != nil || v.ytdlpPath != managed.ytdlp || v.YTDLP != "2026.10.21" || v.jsRuntimeArg != "deno:"+managed.deno {
		t.Fatalf("managed tools unused: %+v %v", v, err)
	}
	// Explicit settings are never replaced.
	managed.calls = 0
	d.Tools.YTDLP, d.Tools.JSRuntime = paths.YTDLP, paths.JSRuntime
	if v, err := d.Preflight(context.Background(), Source{Format: "mp3", Extract: true}); err != nil || v.ytdlpPath != paths.YTDLP || managed.calls != 0 {
		t.Fatalf("explicit tools replaced: %+v %v", v, err)
	}
	d.Tools.YTDLP = "/nonexistent/yt-dlp"
	if _, err := d.Preflight(context.Background(), Source{Format: "mp3", Extract: true}); !IsCode(err, MissingTool) || managed.calls != 0 {
		t.Fatalf("missing explicit yt-dlp fell back to managed copy: %v", err)
	}
}
