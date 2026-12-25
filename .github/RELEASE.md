Theme Songs v0.5.2

One fix for a title that could never get a theme again.

- When the plugin was stopped while it saved a theme, and the title was then deleted and added again under a new Silo ID, every later run refused it with `owner claimed by another catalog item`. The title now gets a theme like any other (#45).

Titles that were stuck this way get their theme in the next run. Nothing needs to be changed after upgrading.

Requires a Silo server from October 21, 2026 or later; older servers refuse plugins that declare a default schedule.

Linux amd64 and arm64 binaries and checksums are attached.
