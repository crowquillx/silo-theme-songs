package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/ratelimit"
)

type ToolPaths struct {
	YTDLP     string
	FFmpeg    string
	FFprobe   string
	JSRuntime string // deno[:path] or node[:path]; empty discovers a supported runtime
}

// bundledFFmpegDirs are where Silo installs ffmpeg and ffprobe, in Silo's own
// lookup order: Silo FFmpeg in current images, then jellyfin-ffmpeg in older
// ones.
var bundledFFmpegDirs = []string{"/opt/silo-ffmpeg/bin", "/usr/lib/jellyfin-ffmpeg"}

// BundledTool returns the path of ffmpeg or ffprobe in Silo's current Docker
// image. DefaultTool falls back to older installs when it is missing.
func BundledTool(name string) string { return filepath.Join(bundledFFmpegDirs[0], name) }

// installedBundle returns the first of Silo's installs that has name, or "".
func installedBundle(name string) string {
	for _, dir := range bundledFFmpegDirs {
		if path := filepath.Join(dir, name); isFile(path) {
			return path
		}
	}
	return ""
}

func isBundled(path, name string) bool {
	for _, dir := range bundledFFmpegDirs {
		if path == filepath.Join(dir, name) {
			return true
		}
	}
	return false
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// DefaultTool resolves an ffmpeg or ffprobe setting. An empty setting uses
// Silo's copy (Silo FFmpeg, then jellyfin-ffmpeg), or name on PATH when Silo
// has none. A bundled path is kept when present, so a setting saved before
// Silo switched builds keeps working. The bare name uses PATH, or Silo's copy
// when PATH has none. Other paths are kept.
func DefaultTool(configured, name string) string {
	switch {
	case configured == name:
		if _, err := exec.LookPath(name); err != nil {
			if bundled := installedBundle(name); bundled != "" {
				return bundled
			}
		}
	case configured == "" || isBundled(configured, name) && !isFile(configured):
		if bundled := installedBundle(name); bundled != "" {
			return bundled
		}
		return name
	}
	return configured
}

type ToolVersions struct {
	YTDLP        string
	FFmpeg       string
	FFprobe      string
	JSRuntime    string
	jsRuntimeArg string
	ytdlpPath    string
}

// ToolInstaller supplies yt-dlp and Deno when neither the settings nor PATH
// provide a usable copy.
type ToolInstaller interface {
	YTDLP(context.Context) (string, error)
	Deno(context.Context) (string, error)
	// MarkStale asks for an early update check after an extraction failure.
	MarkStale()
}

// StagedAudio exists only in a private job directory. The caller must call
// Close after its own validated no-clobber publication, including on errors.
// Fetch returns validated MP3 audio, regardless of the source container.
type StagedAudio struct {
	Path   string
	Format string
	Size   int64
	dir    string
}

func (s *StagedAudio) Close() error {
	if s == nil || s.dir == "" {
		return nil
	}
	if err := os.RemoveAll(s.dir); err != nil {
		return err
	}
	s.dir = ""
	return nil
}

type Downloader struct {
	Tools              ToolPaths
	Installer          ToolInstaller // optional; used when Tools has no yt-dlp or JS runtime
	StageParent        string
	Client             *http.Client
	AllowedDirectHosts []string
	MaxBytes           int64
	MaxDuration        time.Duration
	// Loudness is the target loudness in LUFS. Zero keeps each source's own
	// level; any other value re-encodes every theme to that level.
	Loudness float64

	mu           sync.Mutex
	failedVideos map[[32]byte]struct{}
	brokenUntil  time.Time
	youtube      *youtubeLimiter // nil uses the process-wide limiter
}

func (d *Downloader) limits() (int64, time.Duration) {
	max := d.MaxBytes
	if max <= 0 {
		max = 80 << 20
	}
	if max > 512<<20 {
		max = 512 << 20
	}
	duration := d.MaxDuration
	if duration <= 0 {
		duration = 5 * time.Minute
	}
	if duration > 20*time.Minute {
		duration = 20 * time.Minute
	}
	return max, duration
}

func (d *Downloader) Preflight(ctx context.Context, source Source) (ToolVersions, error) {
	var versions ToolVersions
	var err error
	versions.FFprobe, err = checkTool(ctx, d.Tools.FFprobe, "ffprobe", "-version")
	if err != nil {
		return versions, err
	}
	if source.Extract || source.Format != "mp3" || d.Loudness != 0 {
		versions.FFmpeg, err = checkTool(ctx, d.Tools.FFmpeg, "ffmpeg", "-version")
		if err != nil {
			return versions, err
		}
	}
	if !source.Extract {
		return versions, nil
	}
	versions.ytdlpPath, versions.YTDLP, err = d.ytdlp(ctx)
	if err != nil {
		return versions, err
	}
	versions.jsRuntimeArg, versions.JSRuntime, err = resolveJSRuntime(ctx, d.Tools.JSRuntime)
	if err != nil && d.Tools.JSRuntime == "" && d.Installer != nil {
		deno, installErr := d.Installer.Deno(ctx)
		if installErr != nil {
			return versions, &Error{MissingTool, installErr.Error()}
		}
		versions.jsRuntimeArg, versions.JSRuntime, err = resolveJSRuntime(ctx, "deno:"+deno)
	}
	return versions, err
}

// ytdlp uses the configured yt-dlp. An empty or bare "yt-dlp" setting falls
// back to the installer when PATH has no usable copy.
func (d *Downloader) ytdlp(ctx context.Context) (path, version string, err error) {
	path = d.Tools.YTDLP
	if path == "" {
		path = "yt-dlp"
	}
	version, err = checkTool(ctx, path, "yt-dlp", "--version")
	if err == nil || path != "yt-dlp" || d.Installer == nil || ctx.Err() != nil {
		return path, version, err
	}
	path, installErr := d.Installer.YTDLP(ctx)
	if installErr != nil {
		return "", "", &Error{MissingTool, installErr.Error()}
	}
	version, err = checkTool(ctx, path, "yt-dlp", "--version")
	return path, version, err
}

// toolFile identifies the file behind a tool's path, so a tool that is
// replaced or updated is checked again.
type toolFile struct {
	name     string
	size     int64
	modified time.Time
	inode    uint64
}

type checkedTool struct {
	file    toolFile
	version string
}

// checkedTools remembers tools that passed checkTool, by resolved path. Every
// theme needs up to four of them, twice, and starting yt-dlp alone can take
// half a second. Failed checks are never remembered.
var checkedTools = struct {
	sync.Mutex
	byPath map[string]checkedTool
}{byPath: map[string]checkedTool{}}

// forgetTool makes the next use of a tool check it again.
func forgetTool(path string) {
	checkedTools.Lock()
	defer checkedTools.Unlock()
	delete(checkedTools.byPath, path)
}

func checkTool(ctx context.Context, path, name, arg string) (string, error) {
	if path == "" {
		return "", &Error{MissingTool, name}
	}
	resolved, err := exec.LookPath(path)
	if err != nil {
		return "", &Error{MissingTool, name}
	}
	info, err := os.Stat(resolved)
	if err != nil || info.IsDir() || info.Mode()&0111 == 0 {
		return "", &Error{MissingTool, name}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	file := toolFile{name: name, size: info.Size(), modified: info.ModTime()}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		file.inode = uint64(stat.Ino)
	}
	checkedTools.Lock()
	known, ok := checkedTools.byPath[resolved]
	checkedTools.Unlock()
	if ok && known.file == file {
		return known.version, nil
	}
	version, err := toolVersion(ctx, resolved, name, arg)
	if err != nil {
		return "", err
	}
	checkedTools.Lock()
	checkedTools.byPath[resolved] = checkedTool{file, version}
	checkedTools.Unlock()
	return version, nil
}

// toolVersion runs a tool and returns its version if it is recent enough.
func toolVersion(ctx context.Context, resolved, name, arg string) (string, error) {
	timeout, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.Command(resolved, arg)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/nonexistent"}
	var output limitedBuffer
	// FFmpeg lists its build options, which take over 4 KiB in some builds.
	output.max = 16 << 10
	cmd.Stdout = &output
	cmd.Stderr = &limitedBuffer{max: 1024}
	err := runBounded(timeout, cmd, "", 0)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	out, overflow := output.snapshot()
	if err != nil || overflow {
		return "", &Error{MissingTool, name}
	}
	first := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	if name == "yt-dlp" {
		if !regexp.MustCompile(`^20[0-9]{2}\.[0-9]{2}\.[0-9]{2}$`).MatchString(first) || first < "2025.11.12" {
			return "", &Error{MissingTool, name + " version"}
		}
		return first, nil
	}
	fields := strings.Fields(first)
	if name == "node" || name == "deno" {
		version := strings.TrimPrefix(first, "v")
		// Deno 2 prints "deno 2.9.8 (stable, release, <target>)".
		if name == "deno" && len(fields) >= 2 && fields[0] == "deno" {
			version = fields[1]
		}
		m := regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.[0-9]+$`).FindStringSubmatch(version)
		if len(m) != 3 {
			return "", &Error{MissingTool, name + " version"}
		}
		major, _ := strconv.Atoi(m[1])
		minor, _ := strconv.Atoi(m[2])
		if name == "node" && major < 22 || name == "deno" && (major < 2 || major == 2 && minor < 3) {
			return "", &Error{MissingTool, name + " version"}
		}
		return version, nil
	}
	if len(fields) < 3 || fields[0] != name || fields[1] != "version" {
		return "", &Error{MissingTool, name + " version"}
	}
	m := regexp.MustCompile(`^([0-9]+)\.([0-9]+)`).FindStringSubmatch(fields[2])
	if len(m) != 3 {
		return "", &Error{MissingTool, name + " version"}
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major < 4 || major == 4 && minor < 4 {
		return "", &Error{MissingTool, name + " version"}
	}
	return fields[2], nil
}

func (d *Downloader) Fetch(ctx context.Context, source Source) (_ *StagedAudio, err error) {
	if source.URL == "" {
		return nil, &Error{UnsafeURL, "source"}
	}
	r := &Resolver{AllowedDirectHosts: d.AllowedDirectHosts}
	checked, err := r.source(source.URL, source.Origin, source.ProviderID)
	if err != nil || checked.Extract != source.Extract || checked.Format != source.Format {
		return nil, &Error{UnsafeURL, "source"}
	}
	max, duration := d.limits()
	jobCtx, cancel := context.WithTimeout(ctx, duration)
	defer cancel()
	if source.Extract {
		d.mu.Lock()
		blocked := time.Now().Before(d.brokenUntil)
		d.mu.Unlock()
		if blocked {
			return nil, &Error{ExtractorBroken, "YouTube downloads paused after repeated yt-dlp failures"}
		}
	}
	versions, err := d.Preflight(jobCtx, source)
	if err != nil {
		return nil, err
	}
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
	var path string
	format := source.Format
	if source.Extract {
		path, format, err = d.extract(jobCtx, dir, source.URL, max, versions)
		if err != nil {
			var e *Error
			unavailable := errors.As(err, &e) && e.Code == UnavailableMedia
			if unavailable && e.Op == unexplainedFailure {
				d.recordFailure(source.URL)
			}
			if (IsCode(err, MissingTool) || unavailable && e.Op == unconfirmedUnavailable) && d.Installer != nil {
				d.Installer.MarkStale()
			}
			return nil, err
		}
	} else {
		path, err = d.downloadDirect(jobCtx, dir, source, max)
		if err != nil {
			return nil, err
		}
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, &Error{InvalidAudio, "staged file"}
	}
	if info.Size() > max {
		return nil, &Error{LimitExceeded, "staged size"}
	}
	audio, err := d.probe(jobCtx, path, format)
	if err != nil {
		return nil, err
	}
	gain := 0.0
	if d.Loudness != 0 {
		if gain, err = d.loudnessGain(jobCtx, path, format); err != nil {
			return nil, err
		}
	}
	// An MP3 already close to the target keeps its original encoding.
	if format != "mp3" || math.Abs(gain) >= minGain {
		path, info, err = d.encode(jobCtx, dir, path, audio, gain, max)
		if err != nil {
			return nil, err
		}
	}
	if source.Extract {
		d.mu.Lock()
		d.failedVideos = nil
		d.brokenUntil = time.Time{}
		d.mu.Unlock()
	}
	return &StagedAudio{Path: path, Format: "mp3", Size: info.Size(), dir: dir}, nil
}

// encode converts a validated file with convertMP3 and validates the result.
func (d *Downloader) encode(ctx context.Context, dir, input string, audio audioStream, gain float64, max int64) (string, os.FileInfo, error) {
	path, err := d.convertMP3(ctx, dir, input, audio, gain, max)
	if err != nil {
		return "", nil, err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return "", nil, &Error{InvalidAudio, "converted file"}
	}
	if info.Size() > max {
		return "", nil, &Error{LimitExceeded, "converted size"}
	}
	if _, err := d.probe(ctx, path, "mp3"); err != nil {
		return "", nil, err
	}
	return path, info, nil
}

// recordFailure notes an unexplained yt-dlp failure. Three different videos
// failing this way since the last successful extraction suggest that yt-dlp no
// longer works with YouTube, so extraction pauses for ten minutes and the
// installer checks for an update.
func (d *Downloader) recordFailure(rawURL string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failedVideos == nil {
		d.failedVideos = make(map[[32]byte]struct{})
	}
	d.failedVideos[sha256.Sum256([]byte(rawURL))] = struct{}{}
	if len(d.failedVideos) >= 3 {
		d.brokenUntil = time.Now().Add(10 * time.Minute)
		if d.Installer != nil {
			d.Installer.MarkStale()
		}
	}
}

// extract saves a video's audio track in its original codec, so the theme is
// encoded to MP3 only once. It returns the file and its format.
func (d *Downloader) extract(ctx context.Context, dir, raw string, max int64, tools ToolVersions) (_, _ string, resultErr error) {
	release, err := d.youtubeLimit().acquire(ctx)
	if err != nil {
		return "", "", err
	}
	defer func() { release(resultErr) }()
	ffmpegPath, err := exec.LookPath(d.Tools.FFmpeg)
	if err != nil {
		return "", "", &Error{MissingTool, "ffmpeg"}
	}
	ffmpegPath, err = filepath.Abs(ffmpegPath)
	if err != nil {
		return "", "", &Error{MissingTool, "ffmpeg"}
	}
	args := []string{"--ignore-config", "--no-config-locations", "--no-plugin-dirs", "--no-playlist", "--use-extractors", "youtube,youtube:tab,end", "--default-search", "error", "--no-cache-dir", "--no-progress", "--no-write-info-json", "--no-write-thumbnail", "--no-write-subs", "--no-write-auto-subs", "--no-mtime", "--socket-timeout", "15", "--max-filesize", strconv.FormatInt(max, 10), "--max-downloads", "1", "--match-filters", "!is_live & duration <= 1200", "-f", "bestaudio/best", "-x", "--audio-format", "best", "--audio-quality", "0", "--ffmpeg-location", ffmpegPath, "-o", filepath.Join(dir, "theme.%(ext)s"), "--", raw}
	args = append(youtubeArgs(), args...)
	args = append([]string{"--no-js-runtimes", "--js-runtimes", tools.jsRuntimeArg}, args...)
	cmd := exec.Command(tools.ytdlpPath, args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + filepath.Dir(ffmpegPath) + ":/usr/bin:/bin", "HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "XDG_CACHE_HOME=" + dir, "TMPDIR=" + dir}
	// --max-downloads 1 returns 101 after a successful download. Accept that
	// stop only here; Fetch still requires a complete, probed audio-only file.
	if err := runBounded(ctx, cmd, dir, max*2+(1<<20), 101); err != nil {
		var e *Error
		if errors.As(err, &e) && (e.Code == MissingTool || e.Op == unexplainedFailure) {
			// yt-dlp or its JavaScript runtime may no longer work.
			_, runtime, _ := strings.Cut(tools.jsRuntimeArg, ":")
			forgetTool(runtime)
			forgetTool(cmd.Path)
		}
		return "", "", err
	}
	return extractedAudio(dir)
}

// extractedAudio finds the one theme file yt-dlp wrote. With --audio-format
// best it keeps AAC, Opus, Vorbis, FLAC, MP3 and WAV as they are.
func extractedAudio(dir string) (string, string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", "", &Error{Transient, "staging"}
	}
	var found []string
	for _, entry := range entries {
		name := entry.Name()
		ext := filepath.Ext(name)
		if strings.TrimSuffix(name, ext) == "theme" && directFormats[ext] {
			found = append(found, name)
		}
	}
	switch len(found) {
	case 0:
		return "", "", &Error{UnavailableMedia, "extractor produced no audio"}
	case 1:
		return filepath.Join(dir, found[0]), strings.TrimPrefix(filepath.Ext(found[0]), "."), nil
	}
	return "", "", &Error{InvalidAudio, "extractor produced several files"}
}

func (d *Downloader) downloadDirect(ctx context.Context, dir string, source Source, max int64) (string, error) {
	path := filepath.Join(dir, "theme."+source.Format)
	client := d.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	copyClient := *client
	copyClient.Transport = ratelimit.Wrap(client.Transport, ratelimit.ExternalInterval)
	if copyClient.Timeout == 0 || copyClient.Timeout > 30*time.Second {
		copyClient.Timeout = 30 * time.Second
	}
	copyClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 3 {
			return &Error{UnsafeURL, "redirect limit"}
		}
		u, e := safeURL(req.URL.String())
		if e != nil || !hostAllowed(u.Hostname(), d.AllowedDirectHosts) {
			return &Error{UnsafeURL, "redirect host"}
		}
		return nil
	}
	var resp *http.Response
	for attempt := 0; attempt < 3; attempt++ {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, source.URL, nil)
		req.Header.Set("User-Agent", ratelimit.UserAgent)
		req.Header.Set("Accept", "audio/*,application/ogg,application/octet-stream;q=0.8")
		var requestErr error
		resp, requestErr = copyClient.Do(req)
		if IsCode(requestErr, UnsafeURL) {
			return "", &Error{UnsafeURL, "redirect"}
		}
		if ctx.Err() != nil {
			if resp != nil {
				resp.Body.Close()
			}
			return "", ctx.Err()
		}
		if errors.Is(requestErr, ratelimit.ErrDeferred) {
			return "", &Error{Transient, "direct service cooldown; retry later"}
		}
		if requestErr == nil && resp.StatusCode == http.StatusOK {
			break
		}
		if requestErr == nil {
			resp.Body.Close()
		}
		if requestErr == nil && resp.StatusCode != 429 && resp.StatusCode < 500 {
			return "", &Error{UnavailableMedia, "direct HTTP"}
		}
		if attempt == 2 {
			return "", &Error{Transient, "direct HTTP"}
		}
		lastURL := req.URL
		if resp != nil && resp.Request != nil {
			lastURL = resp.Request.URL
		}
		if ratelimit.Waiting(ctx, lastURL) {
			return "", &Error{Transient, "direct service cooldown; retry later"}
		}
		wait := time.Duration(1<<attempt) * time.Second
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(wait):
		}
	}
	defer resp.Body.Close()
	if resp.ContentLength > max {
		return "", &Error{LimitExceeded, "direct size"}
	}
	if contentType := strings.ToLower(resp.Header.Get("Content-Type")); strings.HasPrefix(contentType, "text/") || strings.Contains(contentType, "html") || strings.Contains(contentType, "json") {
		return "", &Error{InvalidAudio, "direct content type"}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", &Error{Transient, "staging"}
	}
	n, copyErr := io.Copy(f, io.LimitReader(resp.Body, max+1))
	if copyErr == nil {
		copyErr = f.Sync()
	}
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		return "", &Error{Transient, "direct body"}
	}
	if n > max {
		return "", &Error{LimitExceeded, "direct size"}
	}
	if n == 0 || resp.ContentLength >= 0 && n != resp.ContentLength {
		return "", &Error{InvalidAudio, "direct body"}
	}
	return path, nil
}

type audioStream struct {
	CodecType string `json:"codec_type"`
	CodecName string `json:"codec_name"`
	Channels  int    `json:"channels"`
}

func (d *Downloader) probe(ctx context.Context, path, format string) (audioStream, error) {
	var first audioStream
	cmd := exec.Command(d.Tools.FFprobe, "-v", "error", "-protocol_whitelist", "file,pipe", "-max_alloc", "67108864", "-probesize", "10000000", "-analyzeduration", "10000000", "-show_entries", "stream=codec_type,codec_name,channels:format=format_name", "-of", "json", "--", path)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/nonexistent"}
	var output limitedBuffer
	output.max = 16 << 10
	cmd.Stdout = &output
	cmd.Stderr = &limitedBuffer{max: 1024}
	if err := runBounded(ctx, cmd, "", 0); err != nil {
		if ctx.Err() != nil {
			return first, ctx.Err()
		}
		if IsCode(err, MissingTool) {
			return first, err
		}
		return first, &Error{InvalidAudio, "ffprobe"}
	}
	var data struct {
		Format struct {
			Name string `json:"format_name"`
		} `json:"format"`
		Streams []audioStream `json:"streams"`
	}
	buf, overflow := output.snapshot()
	if overflow || json.Unmarshal(buf, &data) != nil {
		return first, &Error{InvalidAudio, "ffprobe output"}
	}
	audio := 0
	for _, s := range data.Streams {
		if s.CodecType == "video" {
			return first, &Error{InvalidAudio, "video stream"}
		}
		if s.CodecType == "audio" {
			if audio == 0 {
				first = s
			}
			audio++
		}
	}
	if audio == 0 || first.CodecName == "" || first.Channels < 1 {
		return first, &Error{InvalidAudio, "no valid audio stream"}
	}
	expected := map[string]string{"mp3": "mp3", "m4a": "mov,mp4,m4a,3gp,3g2,mj2", "m4b": "mov,mp4,m4a,3gp,3g2,mj2", "ogg": "ogg", "opus": "ogg", "flac": "flac", "wav": "wav", "aac": "aac"}[format]
	if expected == "" || data.Format.Name != expected {
		return first, &Error{InvalidAudio, "format does not match extension"}
	}
	if format == "mp3" && (audio != 1 || first.CodecName != "mp3") {
		return first, &Error{InvalidAudio, "not MP3 audio"}
	}
	return first, nil
}

// Loudness normalization applies one fixed gain to the whole theme, so the
// music keeps its dynamics. The gain never pushes the true peak above
// peakCeiling; a quiet theme with loud peaks stays below the target instead
// of being compressed or clipped.
const (
	peakCeiling = -1.0 // dBTP
	minGain     = 0.5  // dB; smaller changes leave an MP3 as it is
	maxBoost    = 30.0 // dB
	maxCut      = -40.0
)

// loudnormMargin is more than ebur128 and loudnorm differ by for an MP3, in dB.
// They stay within 0.2 at common sample rates, partly from ebur128's single
// decimal, but reach 0.52 at 8 kHz. Sources with 2.1, 6.1 or 7.1 channels differ
// by up to 1.9, but MP3 has at most two channels and only it needs the margin.
const loudnormMargin = 0.6

// loudnessGain measures a validated local file (EBU R128) and returns the gain
// that brings it to d.Loudness. FFmpeg's ebur128 filter does this several times
// faster than loudnorm, which also computes a 192 kHz output. loudnorm measures
// when ebur128 is missing or unreadable, and decides for an MP3 so close to
// minGain that rounding could cause a needless re-encode.
func (d *Downloader) loudnessGain(ctx context.Context, input, format string) (float64, error) {
	gain, err := d.ebur128Gain(ctx, input)
	if err == nil && (format != "mp3" || math.Abs(math.Abs(gain)-minGain) > loudnormMargin) {
		return gain, nil
	}
	if ctx.Err() != nil || IsCode(err, MissingTool) {
		return 0, err
	}
	return d.loudnormGain(ctx, input)
}

// ebur128Summary matches the totals ebur128 logs after the last frame.
var ebur128Summary = regexp.MustCompile(`(?s)Integrated loudness:\s+I:\s+(\S+) LUFS.*True peak:\s+Peak:\s+(\S+) dBFS`)

func (d *Downloader) ebur128Gain(ctx context.Context, input string) (float64, error) {
	integrated, truePeak, err := d.ebur128Totals(ctx, input)
	if err != nil {
		return 0, err
	}
	return normalizationGain(d.Loudness, integrated, truePeak)
}

// ebur128Totals returns the measured loudness, which is a number, and the true
// peak, both as FFmpeg prints them.
func (d *Downloader) ebur128Totals(ctx context.Context, input string) (integrated, truePeak string, err error) {
	// framelog=verbose keeps the line per 100 ms out of the log.
	log, err := d.measure(ctx, input, "ebur128=peak=true:framelog=verbose")
	if err != nil {
		return "", "", err
	}
	m := ebur128Summary.FindSubmatch(log[max(0, bytes.LastIndex(log, []byte("Summary:"))):])
	if m == nil {
		return "", "", &Error{InvalidAudio, "loudness analysis output"}
	}
	// ebur128's scale ends at 10 LUFS, which only broken audio reaches.
	if i, err := strconv.ParseFloat(string(m[1]), 64); err != nil || i >= 9.9 {
		return "", "", &Error{InvalidAudio, "loudness analysis output"}
	}
	return string(m[1]), string(m[2]), nil
}

func (d *Downloader) loudnormGain(ctx context.Context, input string) (float64, error) {
	log, err := d.measure(ctx, input, fmt.Sprintf("loudnorm=I=%.1f:TP=%.1f:print_format=json", d.Loudness, peakCeiling))
	if err != nil {
		return 0, err
	}
	start, end := bytes.LastIndexByte(log, '{'), bytes.LastIndexByte(log, '}')
	var stats struct {
		Integrated string `json:"input_i"`
		TruePeak   string `json:"input_tp"`
	}
	if start < 0 || end < start || json.Unmarshal(log[start:end+1], &stats) != nil {
		return 0, &Error{InvalidAudio, "loudness analysis output"}
	}
	return normalizationGain(d.Loudness, stats.Integrated, stats.TruePeak)
}

// measure decodes a validated local file through one audio filter and returns
// FFmpeg's log.
func (d *Downloader) measure(ctx context.Context, input, filter string) ([]byte, error) {
	cmd := exec.Command(d.Tools.FFmpeg, "-nostdin", "-hide_banner", "-nostats", "-loglevel", "info", "-xerror", "-protocol_whitelist", "file,pipe", "-max_alloc", "67108864", "-probesize", "10000000", "-analyzeduration", "10000000", "-i", input, "-map", "0:a:0", "-vn", "-sn", "-dn", "-af", filter, "-f", "null", "-")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/nonexistent"}
	var output limitedBuffer
	output.max = 256 << 10
	cmd.Stdout = &limitedBuffer{max: 1024}
	cmd.Stderr = &output
	if err := runBounded(ctx, cmd, "", 0); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if IsCode(err, MissingTool) {
			return nil, err
		}
		return nil, &Error{InvalidAudio, "loudness analysis"}
	}
	log, overflow := output.snapshot()
	if overflow {
		return nil, &Error{InvalidAudio, "loudness analysis output"}
	}
	return log, nil
}

// normalizationGain returns the gain for measured loudness and true peak.
// Silence measures as -inf, or as ebur128's floor of -70, and keeps its level.
func normalizationGain(target float64, integrated, truePeak string) (float64, error) {
	i, err := strconv.ParseFloat(integrated, 64)
	if err != nil {
		return 0, &Error{InvalidAudio, "loudness analysis output"}
	}
	tp, err := strconv.ParseFloat(truePeak, 64)
	if err != nil {
		return 0, &Error{InvalidAudio, "loudness analysis output"}
	}
	if math.IsInf(i, 0) || math.IsNaN(i) || i <= -70 {
		return 0, nil
	}
	gain := target - i
	if !math.IsInf(tp, 0) && !math.IsNaN(tp) && tp+gain > peakCeiling {
		gain = peakCeiling - tp
	}
	return math.Max(maxCut, math.Min(maxBoost, gain)), nil
}

// convertMP3 reads only the validated local file. Input and output each have
// their own size bound; the same job deadline covers download and conversion.
// A gain other than zero is applied while encoding.
func (d *Downloader) convertMP3(ctx context.Context, dir, input string, audio audioStream, gain float64, max int64) (string, error) {
	outDir := filepath.Join(dir, "converted")
	if err := os.Mkdir(outDir, 0700); err != nil {
		return "", &Error{Transient, "conversion staging"}
	}
	output := filepath.Join(outDir, "theme.mp3")
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-xerror", "-n", "-protocol_whitelist", "file,pipe", "-max_alloc", "67108864", "-probesize", "10000000", "-analyzeduration", "10000000", "-i", input, "-map", "0:a:0", "-vn", "-sn", "-dn", "-map_metadata", "-1", "-map_chapters", "-1"}
	if math.Abs(gain) >= minGain {
		args = append(args, "-af", fmt.Sprintf("volume=%.2fdB", gain))
	}
	if audio.CodecName == "mp3" && math.Abs(gain) < minGain {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, "-c:a", "libmp3lame", "-b:a", "192k", "-ar", "44100", "-ac", strconv.Itoa(min(audio.Channels, 2)), "-threads", "1")
	}
	args = append(args, "-f", "mp3", output)
	cmd := exec.Command(d.Tools.FFmpeg, args...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/nonexistent"}
	if err := runBounded(ctx, cmd, outDir, max); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if IsCode(err, LimitExceeded) || IsCode(err, MissingTool) {
			return "", err
		}
		return "", &Error{InvalidAudio, "MP3 conversion"}
	}
	return output, nil
}

type limitedBuffer struct {
	mu       sync.Mutex
	buf      []byte
	max      int
	overflow bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if len(b.buf)+n > b.max {
		b.overflow = true
		p = p[:maxInt(0, b.max-len(b.buf))]
	}
	b.buf = append(b.buf, p...)
	return n, nil
}
func (b *limitedBuffer) snapshot() ([]byte, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf...), b.overflow
}
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func runBounded(ctx context.Context, cmd *exec.Cmd, dir string, maxSize int64, acceptedExitCodes ...int) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var output limitedBuffer
	output.max = 8 << 10
	if cmd.Stdout == nil {
		cmd.Stdout = &output
	}
	if cmd.Stderr == nil {
		cmd.Stderr = &output
	}
	if err := cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		forgetTool(cmd.Path)
		return &Error{MissingTool, "process start"}
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if _, overflow := output.snapshot(); overflow {
				return &Error{LimitExceeded, "process output"}
			}
			if err != nil {
				var exitError *exec.ExitError
				accepted := false
				if errors.As(err, &exitError) {
					for _, code := range acceptedExitCodes {
						accepted = accepted || exitError.ExitCode() == code
					}
					// The dynamic loader and shell wrappers exit this way
					// when the program itself cannot run.
					if code := exitError.ExitCode(); !accepted && (code == 126 || code == 127) {
						forgetTool(cmd.Path)
						return &Error{MissingTool, "process start"}
					}
					// A crash can be the tool's fault or the file's, so only
					// check the tool again.
					if status, ok := exitError.Sys().(syscall.WaitStatus); ok && status.Signaled() {
						forgetTool(cmd.Path)
					}
				}
				if !accepted {
					output, _ := output.snapshot()
					return extractorError(output)
				}
			}
			if dir != "" && stagedSize(dir) > maxSize {
				return &Error{LimitExceeded, "staging"}
			}
			return nil
		case <-ctx.Done():
			killGroup(cmd.Process.Pid)
			<-done
			return ctx.Err()
		case <-tick.C:
			_, overflow := output.snapshot()
			if overflow || dir != "" && stagedSize(dir) > maxSize {
				killGroup(cmd.Process.Pid)
				<-done
				return &Error{LimitExceeded, "process bounds"}
			}
		}
	}
}

func stagedSize(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, err := entry.Info()
		if err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}

func killGroup(pid int) {
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}

// Diagnostic returns a bounded, redacted operational state. It never includes
// the source URL or tool output, which can contain URL tokens and local paths.
func Diagnostic(err error, versions ToolVersions) string {
	if err == nil {
		return "ok"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var e *Error
	if !errors.As(err, &e) {
		return "provider_error"
	}
	return fmt.Sprintf("%s (%s; yt-dlp=%s ffmpeg=%s ffprobe=%s js=%s)", e.Code, e.Op, versions.YTDLP, versions.FFmpeg, versions.FFprobe, versions.JSRuntime)
}
