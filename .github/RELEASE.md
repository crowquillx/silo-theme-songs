Theme Songs v0.3.6

Theme Songs works with Silo FFmpeg.

- Silo Server now ships its own FFmpeg build, Silo FFmpeg, in place of jellyfin-ffmpeg. The plugin now finds ffmpeg and ffprobe in either: Silo FFmpeg (`/opt/silo-ffmpeg/bin`) first, then jellyfin-ffmpeg (`/usr/lib/jellyfin-ffmpeg`) on older Silo images, then PATH.
- An **ffprobe path** or `ffmpeg` setting saved as the old jellyfin-ffmpeg path keeps working after you update Silo: when that file is gone, the plugin uses Silo FFmpeg instead. Custom paths are used as you set them.

Requires a Silo server from October 21, 2026 or later; older servers refuse plugins that declare a default schedule.

Linux amd64 and arm64 binaries and checksums are attached.
