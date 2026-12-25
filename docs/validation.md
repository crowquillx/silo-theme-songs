# Compatibility checks

Validated on 2026-09-24 against the server and SDK commits recorded for v0.1.4, using a disposable PostgreSQL database and generated video fixtures. The initial installation and ownership checks were followed by a full YouTube download and synthetic-item playback check for v0.1.4.

- Both raw plugin binaries installed through the native upload API. Configuration, admin status routes, RuntimeHost access and scheduled tasks worked.
- An unscoped administrator API key with explicit primary-profile context read catalog membership and file paths. A scoped library-read key received authorization denials on required routes.
- A direct HTTPS audio fixture passed the downloader and ffprobe checks. The shared writer published it without replacement, and the real scanner assigned it to the expected dedicated movie owner with two versions.
- Separate season 2 and season 3 directories received distinct theme files. Their series root retained a separate fallback. Native and Jellyfin theme sets returned the exact expected owner and title.
- Native playback grants returned audio. Jellyfin GET and POST `PlaybackInfo` returned one authorized audio source for the synthetic theme ID. Following each advertised URL returned HTTP 206 and the requested 100-byte range. The server fix also covers client format constraints, conversion and access denials. A mono-only profile refused incompatible stereo audio. An AAC-only conversion profile received a progressive MP4 stream that ffprobe confirmed contains AAC audio. A full FFmpeg decode passed after bounding audio-only MP4 fragments; a 107-second generated-audio regression catches the previously corrupt output. Anonymous playback negotiation returned 401.
- Autoscan established its marker handshake and discovered a new theme downloaded by the hosted scheduled task. Reconciliation confirmed its exact owner. A repeat run did not download it again.
- Focused server tests for the theme repository, scanner, native theme routes and Jellyfin theme routes passed. The synthetic-item playback fix lives in the server’s Jellyfin compatibility handler. The SDK remains v0.17.0.

The Go race suite and vet cover inventory joins, unsafe layouts and mounts, locking, protected files, publication recovery, scan marker retries and resets, provider failures and mapping ambiguity. Provider HTTP and extractor tests use controlled fixtures.

The live ThemerrDB lookup for TMDB series 1399 resolved an exact YouTube URL. The plugin downloaded and validated a 2,574,764-byte MP3 with yt-dlp 2026.08.19, its EJS package and Node 22.23.2. An end-to-end run through the plugin CLI published the audio, the scanner discovered the exact owner, native and Jellyfin playback served it, and a repeated sync downloaded zero files. The previous failure came from treating yt-dlp’s normal `--max-downloads 1` exit code 101 as an error. Regression tests accept that code only in extraction, require a validated audio file, and still reject missing output and actual failures. No source fallback was used.

Rate-limit regressions cover concurrent pacing, newly configured clients, full Retry-After seconds and dates, exhausted quotas, millisecond reset precision, redirected requests, cancellation and deferred work. Tests also verify a shared YouTube search/download queue, cooldown after throttling, explicit runtime arguments and redacted diagnostics. HTTP pacing covers ThemerrDB, direct audio, Silo, AnimeThemes and both mapping sources.

Live mapping snapshots were reachable. The AnimeThemes API/audio service was unavailable during validation, so a live AnimeThemes download could not be verified. Its mapping, selection and failure behavior passed fixture tests. The live direct-audio test verifies the shared downloader and writer, not AnimeThemes asset availability.

The experimental TelevisionTunes source is disabled. Its TLS certificate failed the live probe; TLS verification is never bypassed.

## MP3 output in v0.1.5

The shared downloader passes real FFmpeg conversion and full decode checks for Ogg/Vorbis, Opus, FLAC, WAV, AAC, M4A and M4B sources, including mono and multichannel inputs. MP3 sources remain byte-identical. MP3 packets in a WAV container are copied without re-encoding. The AnimeThemes adapter also passes a generated Ogg-to-MP3 download test. CI and release jobs require these codec tools.

Regression tests cover missing conversion tools before a download, failed and oversized conversion, invalid output, cancellation with child-process cleanup, and publication with the converted extension. The existing publication/discovery test starts with an Ogg candidate, publishes an MP3, confirms discovery and avoids another download on repeated runs. Previously managed files keep their format and source identity.

## Hosted tasks in v0.1.8

On 2026-10-24, v0.1.7 failed every hosted Preview on a 37-movie library, while the same configuration passed through the plugin CLI. The server's `ScheduledTaskClient.Run` adds a 10-second deadline when the task manager's context has none. The plugin's request pacing then refused the next Silo read, reporting it as a rate limit. Earlier validation used fixtures small enough to finish within that deadline.

Tasks now run detached from the RPC, which returns a `running` report one second before its deadline. The status page receives the final report. Repeated triggers join the active run, cancelling the task in Silo stops it, and reconfiguration cancels background runs. Against the same server, the hosted Preview listed all 37 movies through `127.0.0.1:8080` using the default bundled ffprobe and FFmpeg paths.

That library's video files are symlinks to a remote mount, which v0.1.7 refused for every movie. Symlinks that are known catalog files are now accepted; any other symlink beneath an owner, including `theme-music`, is still refused, and dangling catalog links count as offline media. No downloads were run during this check because the server image does not include yt-dlp.

## Managed tools and setup defaults in v0.1.9

On 2026-10-24, the plugin installed yt-dlp 2026.10.21 (`yt-dlp_linux.zip`, the onedir build) and Deno 2.9.8 from GitHub in 5 seconds, using 184 MB. The onedir build starts in 0.25 seconds; the onefile build takes 0.53 seconds and unpacks into TMPDIR on every run, which the staging directory's size limit would count. The release signature verified against key AC0C BBE6 848D 6A87 3464 AF4E 57CF 6593 3B5A 7581. Through these copies, with no yt-dlp on PATH, the ThemerrDB source for TMDB series 1399 produced the same 2,574,764-byte MP3 as the v0.1.4 check.

The previous Deno check expected `deno X.Y.Z`, but Deno 2 prints `deno 2.9.8 (stable, release, x86_64-unknown-linux-gnu)`, so every Deno runtime was reported missing. Earlier validation used Node.

On the same server, a configuration with only an API key and two library IDs listed all 62 movies and series. The default profile, internal URL, state directory and library roots resolved inside Silo's container. Preview installed the managed tools there and planned one YouTube download. A Download run then reached YouTube and reported that the video had been removed. No file was written.

Fixture tests cover signature rejection, checksum mismatch, links and escaping paths in archives, an unrecognized release version, daily checks, early checks after failures, keeping the installed copy while GitHub is unreachable and pruning old versions. A test also verifies the real 2026.10.21 checksum signature against the embedded key.

## Specials and Silo pacing in v0.1.10

A hosted AnimeThemes preview of an 876-series library took about 45 minutes at two Silo requests per second. At eight per second it took nine minutes. Silo's standard API key tier allows 20 per second and 1,200 per minute, so both plugins on one key stay at 960 per minute. All 40 sampled "unsupported series layout" refusals came from a `Specials` folder. With `Specials` read as season 0, the remaining refusals on that library came from its read-only media mount.

## Stale files, reporting and logging in v0.1.11

On 2026-10-24, two items were refused because Silo's admin file list (`media_files` for the item) still included a release that Radarr or Sonarr had replaced; the catalog hides those rows with `missing_since IS NULL`. After the plugin skipped listed files missing on disk, both items resolved on the live server.

A hosted Preview of 62 items showed live progress on the status page while keeping the previous report, and the final report included a summary of all rows. Silo's plugin host logs plugin stderr through hclog at Info to the container's stderr, and parses hclog JSON lines at their level. The plugin now writes those JSON lines. Silo's Logs page does not show plugin output.

Revalidation before publication and during Reconcile previously read the whole library for each record. It now reads one item; the resolver still refuses unknown videos under the owner folder, which covers files of other items there.

## One plugin with automatic runs in v0.2.0

On 2026-10-31 the plugin ran in Silo's `ghcr.io/silo-server/silo-server:aio` image built from commit e0514dd01ce862f1dbd59a611617c15d52808db7, with SDK v0.32.0. That commit differs from Silo's main branch of the same day only in scanner probe and book code. The fixture held one movie and two series, matched through `{tmdb-…}` and `{tvdb-…}` folder names, and the plugin binary was installed through the native upload API.

- Before any settings were saved, opening the plugin's page started it. Configure succeeded and the page showed the setup step with links to API Keys and the settings.
- The settings form came through with its four sections, the collapsed Advanced section, defaults and the AnimeThemes switches' conditions. Saving only the API key stored the defaults and dropped the blank fields.
- With media mounted read-only, the first automatic run refused both libraries with the mount path and the `:ro` fix, and did not count as the day's full run.
- With media writable, a run installed yt-dlp 2026.10.26 and downloaded The Matrix and Breaking Bad from ThemerrDB. After each download the plugin asked Silo to scan the theme file (`POST /api/v2/scan` with the API key). Silo listed each theme under its exact owner within the first check, so no Autoscan source or library scan was needed.
- Cowboy Bebop mapped to AniDB 23 and went to AnimeThemes. AnimeThemes had changed its audio `filename` to omit the extension, which AnimeThemes 0.1.13 rejected for every theme; the plugin now reads `basename`. OP1 and ED1 were converted to MP3 in `Season 01`. The second theme waited for Silo to list the first, which took one check, so both arrived in one run.
- Adding a movie and scanning its library delivered `scan_complete` with the library ID as `{"raw": "1"}`. A minute later the plugin ran for that one item and downloaded its theme. The scan the plugin then requested for the new theme found no new items and started no run.
- The page's library checkboxes saved the unchecked library as `skip_library_ids` through `SetGlobalConfigEntry`. The stored API key was kept, and Silo read the saved entry back when the settings were next saved.
- With the AnimeThemes 0.1.13 plugin installed and enabled, Theme Songs showed its notice and left the anime series alone, opening its own AnimeThemes state only to see what it manages. After uninstalling it, the next run managed all five themes again.
- `RuntimeHost.ListLibraries` reports music and other non-video libraries as `mixed`, so the page lists libraries through the API key instead.
- The live run wrote themes as `0600`, readable only by Silo's user. Themes and `theme-music` folders now get modes 0666 and 0777 reduced by the umask, as Jellyfin's Theme Songs and AnimeThemes plugins write them; a unit test covers this.

## AnimeThemes GraphQL in v0.2.4

From 2026-11-10 19:22 UTC at the latest, `https://api.animethemes.moe` (the JSON:API) answered every request with HTTP 503 from nginx behind Cloudflare. It still did on 2026-11-12 03:29 UTC. Every Theme Songs run in that period downloaded 0 anime themes, and every anime season was reported as `source_unavailable`. The AnimeThemes website uses `https://graphql.animethemes.moe/`, and the API docs (animethemes-api-docs PR #140, 2026-11-08) moved to GraphQL, which they call experimental. The plugin now uses GraphQL only. A JSON:API fallback was not kept: the origin is down and appears deprecated, and each run would spend its retries and a 503 cooldown on it before reaching GraphQL.

The client was written against the live schema from an introspection query on 2026-11-12:

- `findAnimeByExternalSite(site: ANIDB, id: [Int!])` returns a plain list with no pagination. It refuses more than 100 IDs (`The id must not be greater than 100 characters.`), so batches stay at 100. A 100-ID batch returned 75 anime with complete nested data. The plugin still keeps only anime whose AniDB resource matches a requested ID.
- Nested lists are `animethemes` and `animethemeentries`, both plain lists with `first` and `page`, and `videos`, a connection with `pageInfo` and an `after` cursor. Each is requested with `first: 1000`. A list that fills its page is completed with `findAnimeByExternalSite` for one ID with `page`, `animethemePagination(id:)` with `page`, or `animethemeentryPagination(where: {column: ID, operator: EQ, value:})` with `after`. All three follow-ups were checked live with `first: 1` against Death Note theme 2279 and Fushigi Yuugi entry 769, which has two videos. One batch may make at most 20 follow-up requests.
- Values are upper case: `ANIDB`, `OP`/`ED`/`IN`, overlap `NONE`/`TRANS`/`OVER`. Selection already compared these without regard to case. Entry `version` is non-null and theme `sequence` is nullable. Audio `basename` keeps the extension and `filename` omits it, as in the JSON:API since 0.2.0.
- A response with a GraphQL `errors` array, a null `data` or a null collection is refused and not cached, so a server-side failure is not stored as "no themes". HTTP 429 and 503, `Retry-After`, `X-RateLimit-Remaining`/`X-RateLimit-Reset` and the shared per-origin pacing are handled as before. The GraphQL origin sends `X-RateLimit-Limit: 90`, and the plugin's one request per second stays under it.
- The schema follows Laravel Lighthouse conventions (`PaginatorInfo`, `HAS` where-conditions, the `Mixed` scalar), which suggests the same application and database serve it, so theme and audio IDs, and with them candidate IDs such as `animethemes-2279-1252`, are expected to match the JSON:API's. This was not checked against JSON:API output, since that API is down. Tanime had no AnimeThemes records to compare.

Live checks on 2026-11-12 used the new client:

- AniDB 23, 4563, 6662 and 9304 resolved to Cowboy Bebop, Death Note, Fairy Tail and JoJo no Kimyou na Bouken, with 2, 4, 28 and 3 candidates. Every candidate URL is on `a.animethemes.moe`, so the default `audio_hosts` is unchanged.
- 100 random AniDB IDs from the AniBridge v3 mapping resolved in one request in 2.1 seconds: 34 IDs had anime and there were 88 candidates.
- Through the adapter, Shoko-style file names with `[AniDB Anime=4563]` and `[AniDB Anime=6662]` produced 4 and 28 candidates without the mapping data. Preflight passed, and Fetch downloaded `DeathNote-ED1.ogg` (2,748,265 bytes, as the API reports) and converted it to a 1,675,850-byte MP3.
- A ranged GET of `https://a.animethemes.moe/DeathNote-ED1.ogg` returned 206 with `audio/ogg`, and a full GET returned 200. HEAD returns 403 for any user agent, but the downloader only uses GET.

Fixture tests cover the GraphQL request shape, exact AniDB matching, 100-ID batches, all three follow-up page kinds, the follow-up limit, cursor cycles, positive and negative cache TTLs, GraphQL errors and null data, and 429 and 503 retries.

Failed lookups are only reported, never saved. The schedule file holds the known items and the time of the last full run, so seasons that failed under 0.2.3 are looked up again by the next full run: daily, on **Download now**, or when **Download Theme Songs** runs. Nothing needs to be cleared.

## Theme volume and re-downloads in v0.3.0

Every download is now leveled to **Theme volume**, −16 LUFS by default. FFmpeg's `loudnorm` filter measures the integrated loudness and true peak (EBU R128). The theme is then encoded once with a single `volume` gain, limited so the true peak stays at or below −1 dBTP. `loudnorm` itself is not used to change the audio: its dynamic mode compresses music whose peaks would pass the limit, and it resamples to 192 kHz. A theme that measures as silence keeps its level, and an MP3 already within 0.5 dB of the target is kept byte for byte. **Original** keeps the previous behavior, including byte-identical MP3 sources.

yt-dlp now runs with `-x --audio-format best --audio-quality 0` instead of converting to 192 kbps MP3, so YouTube audio is encoded once instead of twice. With yt-dlp 2026.10.26 on 2026-11-21, a YouTube video produced one `theme.opus` file in an Ogg container and yt-dlp deleted the downloaded `theme.webm`. The downloader takes the one `theme.<audio extension>` file it finds and refuses several.

Live checks on 2026-11-21 used the shared downloader with FFmpeg 9.0.2 and a −16 LUFS target:

- YouTube video `jNQXAC9IVRw`, through yt-dlp 2026.10.26 and Deno, gave a 457,708-byte MP3 that measured 0.27 dB below −16 LUFS.
- `https://a.animethemes.moe/DeathNote-ED1.ogg` gave a 1,675,850-byte MP3 that measured 0.25 dB below −16 LUFS.

Fixture tests generate pink noise at quiet and loud levels as Ogg/Vorbis and MP3. Each comes out within 1 LU of −16 LUFS. Other tests cover gain limits from the true peak, silence, unreadable measurements, FFmpeg becoming required for MP3 sources when leveling is on, and yt-dlp output detection.

**Re-download themes that don't match these settings** is off by default. Each record now stores the audio processing it received (`audio`, such as `loudness:-16`). Records from before this version have none, which means the source's own level. With the switch on, a run replaces a discovered theme whose `audio` differs from the settings. It also replaces a general theme whose source changed, which earlier versions reported as `selection_changed`, and removes AnimeThemes themes that are no longer selected. Replacements carry the level in their file name, such as `-lufs16.mp3`, so Silo sees a new file rather than a changed one. A folder's old themes are removed only after every selected theme is saved there, so a failed download keeps the old one. A folder with no selected theme at all keeps its themes. The engine checks the owner marker and the file's checksum before deleting it, and a changed file becomes protected instead. A removal is recorded as `removing` before the file goes, and recovery finishes an interrupted one. After a removal the plugin asks Silo to scan the folder's `theme-music` directory.

Fixture runs against the fake Silo cover replacing a theme after a volume change, with dry run first, replacing a changed source, keeping the old theme when the download fails, and removing a deselected anime ending while keeping a season's themes when nothing is selected. Engine tests cover removal, a changed file and an interrupted removal.

Since then, a volume change makes the theme from the saved file where it can. The engine copies the file only if its checksum matches the record. FFmpeg measures the copy, and one gain and one encode bring it to the new level. Records of such themes are marked `releveled`, and a marked theme is downloaded for the next change, so a theme is never more than one encode further from its source than a download. An MP3 kept in its original encoding uses up its one local change too, since records do not tell it apart. Older versions ignore the mark and drop it when they save, which allows one more local change after going back to a newer version. A ThemerrDB link is confirmed first, as before a download; when ThemerrDB does not answer, the saved audio is used and a later run notices a replaced link.

Not yet checked against a live Silo server: whether Silo drops the old theme when it scans the `theme-music` folder after a removal. Until it does, Silo may list a theme whose file is gone.

## animap mappings

animap is now the first mapping source for TVDB seasons, ahead of AniBridge and Anime-Lists. On 2026-12-08 the plugin's parser read animap release `v2026.12.07` (11,206,115 bytes, built 2026-12-07, SHA-256 matching its `.sha256` file): 16,326 anime rows in about 0.2 seconds, indexed as 8,249 TVDB seasons with 10,135 anime placements and 4,629 TMDB movies, about 2.3 MB of heap. The same day's AniBridge v3 and Anime-Lists files were compared on every TVDB season any of the three maps:

- Monogatari (TVDB 102261): seasons 1 to 6 map to AniDB 6327, 8658, 9183, 11350, 13033 and 18424. AniBridge alone left season 4 ambiguous (11350 as both regular and special episodes) and had no season 5, where Anime-Lists was ambiguous; animap maps both. Season 0 gets nine anime in episode order, AniBridge's eight plus 18424's special.
- Attack on Titan (TVDB 267440): seasons 1 to 4 map to 9541; 10944; 13241 then 14444; 14977, 16177 then 17303, as AniBridge does. Season 0 adds the specials of 13241, 14444 and 14977.
- Spirited Away (TMDB movie 129) maps to AniDB 112, as AniBridge's and Anime-Lists' raw data say. The plugin still gives movies ThemerrDB themes, so this lookup is not used yet.
- 6,354 seasons give the same anime as before and 1,443 seasons only animap maps. 418 differ, mostly by specials animap places on season 0, and 34 that AniBridge left ambiguous now resolve.
- 483 seasons animap has nothing for keep their current answer, 469 from AniBridge and 14 from Anime-Lists. The fallbacks answer unfiltered, even with anime that animap places on another season or states are not on TheTVDB, since a missing theme is worse than a doubtful one.

Fixture tests cover two anime on one season in episode order, a target on another series, an Anime-Lists default, specials on season 0, a manual mapping winning, AniBridge and Anime-Lists answering unfiltered where animap places nothing, a missing or unreadable copy falling back to AniBridge, the release tag check, a checksum mismatch keeping the held copy, the `ETag` check for another URL, one check per interval across restarts, and refused files.

## Silo and SDK v0.40.0 on 2026-12-16

On 2026-12-16 the plugin was checked against Silo commit ae2ac8ee3673437e9cee8e85d50541333ba18db4 and SDK v0.40.0. This was a check of the contract, not a hosted run: no library was scanned and no theme was downloaded.

- Silo's own manifest validation accepted `manifest.json`, read the daily 04:37 default schedule, and its plugin host started the linux/amd64 binary.
- Every `/api/v2` endpoint, parameter and response field the plugin uses is in Silo's `contracts/api/v2/openapi.json`, and none is deprecated.
- Silo stopped cataloging hidden files, such as macOS `._` files, on 2026-12-13 (Silo-Server/silo-server#5931). The resolver refused a whole item as holding an unknown video when one was left beside the episodes, or when a video was in `@eaDir`, `#recycle` or another folder Silo never scans. It now skips what Silo's scanner skips; tests cover each name and that other unknown videos are still refused.
- The race suite passed with FFmpeg present, and govulncheck found nothing after `golang.org/x/net` moved to v0.65.0.

## Current Silo and SDK v0.40.0

On 2026-12-20 the plugin was checked against the commits recorded in [compatibility.json](compatibility.json), Silo's main branch that day, by reading Silo's code. As before, this was a check of the contract, not a hosted run.

- Silo still pins SDK v0.40.0. `manifest.json` passes the SDK's manifest validation and Silo's own checks, and every endpoint, parameter and response field the plugin uses is unchanged, as is the `catalog.library.changed` event.
- Since 2026-12-19 (Silo-Server/silo-server@06d028e) a profile can exclude custom tags, and Silo hides titles carrying them from that profile, the primary one included, as it already did for content rating and advisory age limits. Those titles never reached the plugin and silently got no themes. Each run now reads the profile's `excluded_tags`, `max_content_rating` and `max_advisory_age` and says in its report which titles the profile cannot see.
- The resolver counted `.vob`, `.iso` and `.strm` files as unknown videos, though Silo catalogs none of them, and missed `.3gp`, `.3g2`, `.f4v`, `.divx`, `.mts`, `.asf`, `.flv`, `.ogv` and `.ogm`, which it does. It now uses Silo's list of video containers and, like Silo, leaves out clips in a Blu-ray `BDMV/STREAM` folder.
- Videos excluded by Silo's `.nomedia`, `.ignore` and `.siloignore` files refused their item as unknown videos. The resolver now reads those files from the library root down, with Silo's rules: `.nomedia` or an `.ignore` without a valid pattern excludes its folder, `.ignore` takes gitignore patterns where the last match wins, any `.siloignore` glob excludes, and an outer library root's files apply inside a root nested in it. An ignore file that cannot be read refuses the item, and an item whose own folder is excluded is refused, since Silo would never find its themes. Tests cover each kind of file and pattern.
