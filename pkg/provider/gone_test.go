package provider

import (
	"context"
	"errors"
	"testing"
)

// Only YouTube's own statement that a video was removed or is private may be
// remembered. Everything else can pass, or is the fault of yt-dlp, of this
// server's country or of its missing sign-in.
func TestOnlyConfirmedRemovalsAreGone(t *testing.T) {
	const id = "ERROR: [youtube] abcdefghijk: "
	for message, want := range map[string]bool{
		id + "Video unavailable. This video has been removed by the uploader":                                                                   true,
		id + "This video has been removed for violating YouTube's Terms of Service":                                                             true,
		id + "Video unavailable. This video is no longer available because the YouTube account associated with this video has been terminated.": true,
		id + "Video unavailable. This video is no longer available due to a copyright claim by Example":                                         true,
		id + "Private video. Sign in if you've been granted access to this video. Use --cookies for the authentication":                         true,
		"WARNING: [youtube] abcdefghijk: nsig extraction failed\n" + id + "This video is private":                                               true,
		id + "Video unavailable":                                                                                                                         false,
		id + "This video is not available":                                                                                                               false,
		id + "Requested format is not available":                                                                                                         false,
		id + "Video unavailable. This content isn't available, try again later":                                                                          false,
		id + "Sign in to confirm you're not a bot":                                                                                                       false,
		id + "Sign in to confirm your age. This video may be inappropriate for some users.":                                                              false,
		id + "Unable to download API page: HTTP Error 503: Service Unavailable":                                                                          false,
		id + "Unable to download webpage: The read operation timed out":                                                                                  false,
		"ERROR: unable to download video data: HTTP Error 403: Forbidden":                                                                                false,
		"WARNING: HTTP Error 429: Too Many Requests\n" + id + "This video has been removed by the uploader":                                              false,
		"WARNING: [youtube] challenge solving failed\n" + id + "This video is private":                                                                   false,
		id + "Video unavailable. The uploader has not made this video available in your country":                                                         false,
		id + "Video unavailable. This video contains content from Example, who has blocked it in your country on copyright grounds":                      false,
		id + "This video is available to this channel's members on level: Fan. Join this channel to get access to members-only content and other perks.": false,
		id + "Private video. The uploader has not made this video available in your country":                                                             false,
		"WARNING: Support for an old option has been removed\n" + id + "Requested format is not available":                                               false,
		"ERROR: Support for an old option has been removed":                                                                                              false,
		"": false,
	} {
		var gone *GoneError
		if err := extractorError([]byte(message)); errors.As(err, &gone) != want {
			t.Errorf("gone=%v, want %v for %q", !want, want, message)
		}
	}
}

// A gone video reaches the caller of Fetch as such, and is still an
// unavailable one for everything else.
func TestFetchReportsGoneVideo(t *testing.T) {
	d := &Downloader{youtube: newYouTubeLimiter(0), StageParent: t.TempDir(), Tools: tools(t, "echo 'ERROR: [youtube] abcdefghijk: Private video' >&2; exit 1", "exit 1")}
	_, err := d.Fetch(context.Background(), Source{URL: "https://youtu.be/abcdefghijk", Format: "mp3", Extract: true})
	var gone *GoneError
	if !errors.As(err, &gone) || !IsCode(err, UnavailableMedia) || err.Error() != "provider YouTube video is unavailable: unavailable_media" {
		t.Fatalf("gone video: %v", err)
	}
	if len(d.failedVideos) != 0 {
		t.Fatal("a gone video counts toward the circuit breaker")
	}
}
