Theme Songs v0.5.1

Fixes for themes that got stuck, tools that stopped downloading and wrong anime matches.

**Themes and folders**

- A temporary read error, such as a disk that is briefly offline, no longer takes a theme out of management for good (#42).
- When a title is deleted together with its folder, the plugin forgets its themes. The error in every later run is gone, and the title gets a theme again when you add it back. Themes on a disk that is not mounted stay managed (#43).
- One theme in a missing or unusable folder no longer keeps the others from being recovered after an interruption (#44).
- Themes that failed or were still pending no longer end up locked out of management (#44).

**Downloads and search**

- `yt-dlp` is installed again when its files are gone, and releases with a revision number are accepted (#44).
- Searches work for titles written only in non-Latin letters, such as Japanese (#44).
- When `yt-dlp` cannot start, the report says so instead of blaming the search (#44).

**Anime**

- Mappings from Anime-Lists apply only to the site they name, so seasons no longer get a wrong TMDB match (#44).
- Seasons whose specials only TVDB or TMDB lists, or that take regular and special episodes from one anime, are accepted (#44).
- Only one version of a theme is saved when you ask for one (#44).
- A manual mapping with an invalid AniDB ID is reported instead of ignored (#44).

**Reports**

- **Preview** lists a theme as `would_remove` only when its replacement is planned, a cancelled run is always shown as cancelled, and new items that need review have their links (#44).

Nothing needs to be changed after upgrading. Themes that 0.5.0 already marked as `protected` stay that way.

Requires a Silo server from October 21, 2026 or later; older servers refuse plugins that declare a default schedule.

Linux amd64 and arm64 binaries and checksums are attached.
