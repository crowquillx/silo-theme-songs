# Silo Theme Songs

Downloads theme songs for movies and series and saves them as MP3 in `theme-music` folders. Movies and most series get their theme from ThemerrDB. Anime series get their openings and endings from AnimeThemes, one set per season. Every theme is leveled to the same volume. Existing themes are never replaced unless you turn on **Re-download themes that don't match these settings**.

Part of [Crowquillx Silo Plugins](https://github.com/crowquillx/crowquillx-silo-plugins#install). Supports Linux amd64 and arm64. Requires a Silo server from October 21, 2026 or later.

## Install

1. In **Administration → Plugins → Catalog**, add the [Crowquillx catalog](https://github.com/crowquillx/crowquillx-silo-plugins#install) and install **Theme Songs**.
2. Create a key in **Administration → API Keys**, paste it into the plugin's **Silo API key** setting and save.
3. Open **Theme Songs** in the admin menu. The first run starts shortly after, and the page lets you choose libraries.

That's all. Theme Songs uses every movie and series library and runs on its own: every day at 04:37 in the Silo server's time zone, and after Silo scans a library with new items. After it saves a theme, it asks Silo to scan that folder, so the theme plays right away.

Silo writes themes into your media folders, so they must be writable. Silo's Docker Compose file mounts media read-only. Remove `:ro` from the media volume and recreate the container. The Theme Songs page and every run say which library is read-only. Like Jellyfin's theme plugins, Theme Songs leaves the permissions of new themes and `theme-music` folders to Silo's umask, so with the usual umask of `022` other programs that read your media can read them.

Anime lookups use the AnimeThemes GraphQL API at `graphql.animethemes.moe`, and anime audio comes from `a.animethemes.moe`. To find the anime in each season, the plugin downloads mapping data from GitHub once a day: [animap](https://github.com/cplieger/animap) first, with [AniBridge](https://github.com/anibridge/anibridge-mappings) and [Anime-Lists](https://github.com/Anime-Lists/anime-lists) as fallbacks. See [Anime mappings](#anime-mappings).

The first theme that comes from YouTube installs yt-dlp and Deno in the plugin's state directory. This uses about 190 MB and needs access to GitHub. The plugin checks the yt-dlp release signature and the Deno checksum, and it checks for a new yt-dlp release once a day.

### Upgrading from 0.1 or the AnimeThemes plugin

AnimeThemes was a separate plugin before 0.2.0. Install Theme Songs 0.2.0 or later, then uninstall the AnimeThemes plugin. Until you do, Theme Songs leaves anime libraries to it. The first run afterwards copies the AnimeThemes plugin's state from its default state directory, so its themes stay managed. Settings from the AnimeThemes plugin are not copied: re-enter any manual mappings or overrides under **AnimeThemes settings (JSON)**.

The Preview, Reconcile and Autoscan steps are gone. Every run now checks the themes it downloaded, and Silo scans each new theme when the plugin asks. You can delete the plugin's Autoscan source. Settings saved by 0.1 keep working: **Preview only** still applies until you save the settings form, which then shows **Dry run** instead, and **Anime-managed library IDs** became **AnimeThemes libraries**.

### Upgrading to 0.2.4

Versions before 0.2.4 use the AnimeThemes JSON:API at `api.animethemes.moe`. It has answered every request with HTTP 503 since 2026-11-10, so those versions download no anime themes. Each run reports every anime season as unavailable. The status page says "AnimeThemes rate limit exceeds request budget" or "AnimeThemes HTTP 503". 0.2.4 uses the GraphQL API instead. Nothing needs to be cleared: failed lookups are not saved, and the next full run looks those seasons up again. A full run happens once a day, or right away when you choose **Download now** on the Theme Songs page or run **Download Theme Songs** in **Scheduled Tasks**.

### Settings

Only the API key is required. The settings form groups the rest:

- **Libraries.** **Skip these libraries** leaves libraries out; every other movie and series library is used, including new ones. **Only these libraries** limits runs to a list instead. The Theme Songs page has checkboxes that fill in **Skip these libraries** for you. When Silo is slow to answer, the page shows the last list it read and says how old it is.
- **Downloads.** **Dry run** lists what would be downloaded without saving files. **Use AnimeThemes for anime** turns anime season themes on or off, with switches for openings, endings, spoiler themes and NSFW themes. **Suggest YouTube matches** searches YouTube when ThemerrDB has no theme and lists candidates on the Theme Songs page; nothing downloads until you save a URL for the item. **Theme volume** and **Re-download themes that don't match these settings** are described below.
- **Advanced.** Leave these empty unless your setup differs from Silo's Docker image.

| Advanced setting | Default |
| --- | --- |
| AnimeThemes libraries | Every series library is checked for anime |
| Skip these items | None |
| Downloads per run | No limit, replacements included |
| Install yt-dlp and Deno | On. Off uses `yt-dlp` and Deno or Node 22+ from PATH |
| Silo URL | Silo's internal API address |
| Profile ID | The API key owner's primary profile |
| Persistent state directory | `plugin-state/dev.crowquillx.theme-songs` in Silo's plugin cache directory, which is `/var/lib/silo/plugins` in Docker |
| ffprobe path | Silo's copy (`/opt/silo-ffmpeg/bin/ffprobe`, or `/usr/lib/jellyfin-ffmpeg/ffprobe` on older Silo images), then `ffprobe` on PATH |
| Writable roots and path mappings (JSON) | The selected libraries' folders |
| ThemerrDB and YouTube settings (JSON) | See below |
| AnimeThemes settings (JSON) | See below |

Theme Songs reads Silo's catalog as **Profile ID**, or the API key owner's primary profile. Silo hides titles from a profile that has a content rating limit, an advisory age limit or excluded tags, and those titles get no themes. Each run's report on the Theme Songs page names the limits when the profile has any.

### ThemerrDB lookups

Every run checks every item, but it asks ThemerrDB only about what may have changed. The links it finds are saved in the state directory.

- A saved link is looked up again about once a week, or on every daily run with **Re-download themes that don't match these settings** on. Before a theme is downloaded, a link saved more than six hours ago is always looked up again.
- When a run has about 40 or more movies, or series, without a saved link, it reads ThemerrDB's list of every movie or series it has. Items that are not on the list have no theme. The daily run reads the list again once it is six hours old, so with only the daily run that is once a day. **Download now** and **Preview** read it again once it is five minutes old, so they find a theme that was just added. If a run is already under way, they join it instead; press the button again when it has finished. A run for new items uses a list up to 22 hours old; a theme it misses because of that is found by the next daily run. Without a usable list, items are looked up one by one.
- An item whose folders already hold theme audio you added is not looked up. It is reported as `preserved`, also when ThemerrDB has no theme for it.
- When ThemerrDB does not answer, the run asks again after 15 seconds, then after pauses that double up to 15 minutes. It waits for these pauses for less than four minutes in all, then goes on with the saved links and asks again only when a pause has passed during other work, such as downloads. Nothing is downloaded from a link that could not be looked up again. The Theme Songs page says when lookups were missed. The next daily run or **Download now** tries those items again.

Links from `url_overrides` and `direct_template` always apply at once.

### Removed and private videos

When YouTube says that a theme's video was removed or is private, Theme Songs remembers the link. Scheduled runs and runs for new items then skip its download and try it again after 1 day, then 2, 4, 8, 16 and 30 days. Until then the item stays in the report as `download_failed`, with the date of the next try. **Download now** tries every such link at once. **Download Theme Songs** in **Scheduled Tasks** counts as a scheduled run, also when you start it yourself.

ThemerrDB is still asked for a new link on every run, and a replaced link or a new URL override is tried at once. To fix an item yourself, save another URL for it under `url_overrides`. Every other failure is tried again by the next full run, including videos blocked in your country or limited to channel members.

### Theme volume

Sources release themes at very different volumes: an anime opening can be 10 dB or more louder than an old film score. **Theme volume** measures each download's loudness (EBU R128, in LUFS) and applies one fixed gain, so every theme plays at about the same level. The music's own dynamics stay intact. A theme that can't reach the level without its peaks going above −1 dBTP is raised only as far as it can go, so it stays a little quieter instead of being compressed or clipped.

| Setting | Level | Sounds like |
| --- | --- | --- |
| Very quiet | −23 LUFS | European TV broadcasts; themes stay well in the background |
| Quiet | −20 LUFS | |
| Soft | −18 LUFS | The ReplayGain reference level used by many music players |
| Balanced (default) | −16 LUFS | Apple Music and most podcasts |
| Loud | −14 LUFS | Spotify, YouTube and Tidal |
| Very loud | −11 LUFS | Spotify's Loud setting |
| Original | | Each source as released, so volumes vary |

A step of 1 LUFS is about 1 dB, and 10 steps sound about twice as loud. Leveling re-encodes each theme to 192 kbps MP3 once, since YouTube audio now stays in its original codec until then. An MP3 already within 0.5 dB of the level is kept as it is. JSON settings also accept any whole number from −30 to −10, such as `"theme_loudness": -17`.

### Re-downloading themes that don't match the settings

Changing **Theme volume** or a theme's source affects new downloads only. Turn on **Re-download themes that don't match these settings** to bring existing themes in line, like the Jellyfin AnimeThemes plugin's **Enforce conformity** option. Each run then:

- downloads a theme again when its volume differs from **Theme volume**, including themes downloaded before this setting existed;
- replaces a ThemerrDB or YouTube theme whose source changed, such as after you save a URL override;
- removes AnimeThemes themes the settings no longer select, such as endings after you turn off **Anime endings**.

The old theme stays until its replacement is saved, so a failed download leaves it playing. A folder for which the settings select no theme at all keeps its themes, because that can also mean a source has no data for now. Only themes Theme Songs downloaded are replaced; themes you added or edited, and skipped items and libraries, are left alone. Try it with **Dry run** first: the Theme Songs page lists each theme as `would_download` and `would_remove`. **Downloads per run** limits replacements too.

### JSON settings

**ThemerrDB and YouTube settings** accept `url_overrides` (catalog item ID to a YouTube or direct audio URL), `direct_template`, `allowed_audio_hosts`, `yt_dlp`, `ffmpeg`, `js_runtime`, `max_bytes`, `timeout_seconds`, `types` (`movie`, `series`), `search_soundtrack`, `allow_covers` and `allow_instrumental`.

**AnimeThemes settings** accept `manual_mappings` (`"tvdb_show:<id>:s<season>"` to AniDB IDs; an empty list turns a season off), `series_fallback` (catalog series ID to AniDB IDs, for a theme in the series folder), `selection_overrides`, `all_distinct`, `allow_overlap`, `mapping_update_hours` (how often every mapping source is checked, default 24), `animap_url`, `anibridge_url`, `anime_lists_url`, `audio_hosts` and `ffmpeg`.

**Writable roots and path mappings** accept `allowed_roots`, `path_mappings` (`[{"server": "/media", "local": "/mnt/media"}]`), `single_season_flat_fallback` and `destination_overrides`.

Libraries built by the [ShokoAnime VFS](https://github.com/crowquillx/silo-shoko-plugin) plugin work without TVDB or TMDB IDs: each file name carries its AniDB anime as `[AniDB Anime=<id>]`, which identifies every season exactly. That plugin also copies the themes saved here back to your real media folders.

### Anime mappings

AnimeThemes looks up themes by AniDB anime, so each season is first mapped to the AniDB anime it holds. The first of these that answers is used:

1. Shoko VFS file names (`[AniDB Anime=<id>]`).
2. `manual_mappings`.
3. [animap](https://github.com/cplieger/animap), by the series' TVDB ID: every AniDB anime whose regular episodes land on that TVDB season, in the order they start on it. Season 0 also gets anime whose specials land there. When animap places anime on the season, its answer stands.
4. AniBridge, then Anime-Lists, by TVDB and TMDB ID. They answer as before whenever animap has no anime for the season.

animap has no TMDB TV or IMDb IDs, so a series with only a TMDB ID is mapped by AniBridge and Anime-Lists.

animap publishes a release about once a week. Every `mapping_update_hours` (24 by default) the plugin asks GitHub which release is the latest and downloads `animap.json` (about 11 MB) only when it changed. A download must match its published SHA-256 and pass the plugin's checks before it is used. The last good copy stays in the state directory, so a failed download or a restart keeps the copy in use and does not download it again early. A custom `animap_url` that is not a GitHub `releases/latest/download` link is checked with its `ETag` instead, and needs a `.sha256` file next to it. The Theme Songs page shows the animap release in use, how old it is and the last update error.

AniBridge (about 9 MB) and Anime-Lists (about 2 MB) are checked with their `ETag` on the same schedule, also across restarts, and downloaded only when they changed. Their last good copies stay in the state directory too; a damaged copy is downloaded again.

Use separate movie or series folders, with `Season NN` or `Specials` folders inside series. Anime season themes go into those season folders. Media files may be symlinks, but the plugin never writes to a media folder that holds any other symlink. When it finds one, it reads the item's files from Silo again, since tools such as Shoko's VFS add episode symlinks during a long run. If Silo still does not list the symlink, the item is deferred and the next run checks it again.

A folder that holds a video Silo does not list for the item is left alone, since the plugin cannot tell what the video is. Files and folders Silo never scans do not count: hidden ones, whose names start with a dot, such as the `._` files macOS writes to network shares, the `@eaDir`, `#recycle`, `@Recycle`, `$RECYCLE.BIN` and `__MACOSX` folders, and anything Silo's `.nomedia`, `.ignore` and `.siloignore` files exclude. Only the containers Silo catalogs count as video, so DVD VOBs, disc images, RealMedia, `.strm` files and the clips in a Blu-ray `BDMV/STREAM` folder are not unknown videos. An item whose own folder Silo's ignore files exclude gets no themes, since Silo would never find them.

### How themes are checked

Every run checks that the themes it downloaded are still there and unchanged. It reads a theme in full when its size, inode or timestamps changed since the last full read, and otherwise about once a month (every 23 to 30 days). An edited, replaced or deleted theme is therefore noticed by the next run, while damage that leaves no trace in the file's metadata, such as a failing disk, can take a month to show up. So can an edit on a file system that does not record when a file last changed, such as FAT, if it keeps the theme's size and modification time. A theme is always read in full before the plugin removes or replaces it.

When a title's folder is deleted, the plugin forgets its themes, and a title added again is handled as new. If the folder comes back with its themes, such as on a disk that was away, the next full run manages them again (`would_adopt` in a dry run). The folder must hold the plugin's marker for the same title and no other audio. A theme you edited stays protected. Only if the plugin's state directory was lost too are the files taken as they are, because nothing is left to compare them with: an edited theme then counts as the plugin's, and replacing themes that do not match the settings can remove it.

### How the plugin reads a library

Before a full run downloads anything, it reads each item of a library from Silo, which takes three or more requests per item. It remembers the items it found nothing wrong with. On Silo versions whose administrator catalog listing includes file paths (November 2026 and later), scheduled runs then compare those items with that listing, which has 200 movies, series and episodes per request. An item that is unchanged and needs nothing is not read again: its theme is in place, its folder has your own theme, or the source has none. Everything else is still read in full, and an item is always read once more right before a file is saved.

The listing leaves out the folder Silo recorded for each file and rows for files Silo lost. A change that shows only there, or an item Silo suddenly fails to return, goes unnoticed while the item needs nothing. To find those too, each item is read in full at least every 30 days, a few items each day. **Download now** and **Preview** on the Theme Songs page always read every item, as does the first run with changed settings.

Every item is read in every run when Silo has no such listing, refuses it to the API key or fails while listing, and when the profile or the API key's account has a playback quality limit.

### When Silo is slow to answer

Each request to Silo's API may take 30 seconds; **Silo API timeout** in the advanced settings changes that, from 10 to 300. A request that times out is sent once more, and one that fails with a broken connection or HTTP 502, 503 or 504 up to twice more.

An item that still cannot be read because of a timeout, a broken connection or an HTTP 5xx answer is skipped, and the rest of its library is processed. The Theme Songs page then calls the run a partial run and lists the item as `read_failed`, and the log names its content ID and the API endpoint. The next full run tries it again, as does the next run for new items in that library. A folder that also holds a skipped item's video still gets no theme, since that video counts as unknown. When ten items in a row fail, or Silo refuses a request or limits the request rate, the plugin gives up on the library until the next run.

### How Silo runs the plugin

- Silo adds **Download Theme Songs** to **Scheduled Tasks** when the plugin is installed, and runs it every day at 04:37 in the Silo server's time zone (its `TZ`, UTC in Silo's container) until you change its schedule with **Edit Schedule**. A schedule you set yourself is kept when the plugin is updated. Silo's task finishes after 10 seconds while the run continues, so the task's run time is wrong; the Theme Songs page shows progress and the result.
- Saving the plugin's settings stops it, along with a run in progress and its daily timer. Silo starts the plugin again for the next library scan, visit to the Theme Songs page or task run, and a run with the new settings starts shortly after. Until then, only the daily run starts it.
- **Check Connection** on the settings page tests the API key, the libraries and whether Silo can write to them, on Silo versions that support plugin settings checks. On other versions it says connection checks are not supported for this plugin. That is not an error.
- Silo writes plugin logs to its container output, such as `docker logs silo`, not to its Logs page. Each run logs its start, its result, each download and one line per kind of problem. Set `SILO_THEME_LOG_LEVEL=warn` on the Silo container to log only problems.

## Build

Requires Go 1.26 or newer. FFmpeg and ffprobe are needed for the audio conversion tests.

```sh
make test
make build
```

The binary is `bin/plugin`. `bin/plugin preview CONFIG.json` and `bin/plugin sync CONFIG.json` run once from the command line with settings like [config.example.json](config.example.json).

## Acknowledgments

- [ThemerrDB](https://github.com/LizardByte/ThemerrDB) for theme sources.
- [AnimeThemes](https://animethemes.moe/) for anime theme metadata and audio.
- [animap](https://github.com/cplieger/animap), [AniBridge](https://github.com/anibridge/anibridge-mappings) and [Anime-Lists](https://github.com/Anime-Lists/anime-lists) for anime mappings. animap's data is made available under the [Open Database License (ODbL) 1.0](https://opendatacommons.org/licenses/odbl/1-0/) and its contents under the [Database Contents License (DbCL) 1.0](https://opendatacommons.org/licenses/dbcl/1-0/); see [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md#animap-data) for its notice.
- [yt-dlp](https://github.com/yt-dlp/yt-dlp), [Deno](https://deno.com/) and [FFmpeg](https://ffmpeg.org/) for audio extraction and conversion.
- [Silo plugin SDK](https://github.com/Silo-Server/silo-plugin-sdk) for Silo integration.

[MIT license](LICENSE). Dependency licenses are in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
