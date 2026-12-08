Theme Songs v0.4.0

Anime seasons are mapped with animap first, so more seasons find their AnimeThemes openings and endings.

- [animap](https://github.com/cplieger/animap) is now the first source for which AniDB anime a TVDB season holds. It lists every anime whose episodes land on the season, in episode order, and season 0 also gets the anime whose specials land there. On the December 7 release it maps 1,443 TVDB seasons that AniBridge and Anime-Lists don't, and settles 34 they left ambiguous, such as Monogatari's fourth and fifth seasons.
- AniBridge and Anime-Lists stay as fallbacks. They answer as before for every season animap has nothing for, and for series with only a TMDB ID. Shoko VFS file names and `manual_mappings` still come first.
- animap is checked once every `mapping_update_hours` (24 by default). The plugin downloads the file, about 11 MB, only when a new release is out, checks it against its published SHA-256, and keeps the last good copy in its state directory. The new `animap_url` setting points it at another copy.
- The Theme Songs page shows the animap release in use, how old it is and the last update error, along with AniBridge and Anime-Lists update failures.

Nothing needs to be changed after upgrading. The next full run downloads animap and picks up the newly mapped seasons. For a run right away, choose **Download now** on the Theme Songs page.

Requires a Silo server from October 21, 2026 or later; older servers refuse plugins that declare a default schedule.

Linux amd64 and arm64 binaries and checksums are attached.
