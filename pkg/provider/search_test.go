package provider

import (
	"context"
	"strings"
	"testing"
)

func TestSearchReturnsReviewCandidatesAndRejectsCoversAndWrongTitles(t *testing.T) {
	dir := t.TempDir()
	yt := script(t, dir, "yt-dlp", `if [ "$1" = '--version' ]; then echo '2026.09.01'; exit 0; fi
printf '%s' '{"entries":[{"id":"abcdefghijk","title":"Example Show 2024 Opening Theme","duration":90,"channel":"Official-looking"},{"id":"bcdefghijkl","title":"Example Show Cover Theme","duration":100},{"id":"cdefghijklm","title":"Unrelated Show Opening Theme","duration":80},{"id":"defghijklmn","title":"Example Show Full Album","duration":400},{"id":"efghijklmno","title":"Example Show Piano Instrumental","duration":80}]}'`)
	d := &Downloader{youtube: newYouTubeLimiter(0), Tools: ToolPaths{YTDLP: yt}}
	got, e := d.Search(context.Background(), SearchOptions{Title: "Example Show", Year: 2024})
	if e != nil {
		t.Fatal(e)
	}
	if len(got) != 1 || got[0].ID != "abcdefghijk" || len(got[0].Reasons) == 0 {
		t.Fatalf("candidates %+v", got)
	}
	got, e = d.Search(context.Background(), SearchOptions{Title: "Example Show", AllowCovers: true, AllowInstrumental: true})
	if e != nil || len(got) != 3 {
		t.Fatalf("opt-in candidates %+v %v", got, e)
	}
}

func TestSearchMatchesTitlesInOtherScripts(t *testing.T) {
	yt := script(t, t.TempDir(), "yt-dlp", `if [ "$1" = '--version' ]; then echo '2026.09.01'; exit 0; fi
printf '%s' '{"entries":[{"id":"aaaaaaaaaaa","title":"進撃の巨人 OP","duration":90},{"id":"bbbbbbbbbbb","title":"紅蓮の弓矢","duration":90},{"id":"ccccccccccc","title":"TVアニメ「進撃の巨人」主題歌","duration":90},{"id":"ddddddddddd","title":"アニメNaruto主題歌","duration":90},{"id":"eeeeeeeeeee","title":"Тема из Бригада","duration":90},{"id":"fffffffffff","title":"進撃の巨人cover","duration":90},{"id":"ggggggggggg","title":"เพลงประกอบละครบุพเพสันนิวาส","duration":90}]}'`)
	d := &Downloader{youtube: newYouTubeLimiter(0), Tools: ToolPaths{YTDLP: yt}}
	for title, want := range map[string]string{
		"進撃の巨人":   "aaaaaaaaaaa ccccccccccc",
		"Naruto":  "ddddddddddd",
		"Бригада": "eeeeeeeeeee",
		"บุพเพสันนิวาส": "ggggggggggg",
		"!!!": "",
	} {
		got, err := d.Search(context.Background(), SearchOptions{Title: title})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, c := range got {
			ids = append(ids, c.ID)
		}
		if strings.Join(ids, " ") != want {
			t.Errorf("%s: candidates %v, want %s", title, ids, want)
		}
	}
}

func TestSearchReportsToolThatCannotRun(t *testing.T) {
	yt := script(t, t.TempDir(), "yt-dlp", `if [ "$1" = '--version' ]; then echo '2026.09.01'; exit 0; fi
exit 127`)
	d := &Downloader{youtube: newYouTubeLimiter(0), Tools: ToolPaths{YTDLP: yt}}
	if _, err := d.Search(context.Background(), SearchOptions{Title: "Example Show"}); !IsCode(err, MissingTool) {
		t.Fatalf("search with a broken yt-dlp: %v", err)
	}
}
