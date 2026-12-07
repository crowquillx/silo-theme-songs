Theme Songs v0.3.5

Theme Songs runs every day on its own.

- **Download Theme Songs** now has a default schedule: every day at 04:37 in the Silo server's time zone (its `TZ`, UTC in Silo's container). Before, Silo ran it only when Silo started unless you added a daily trigger, and the plugin's own daily timer stopped whenever Silo idled the plugin. A schedule you set yourself is kept. To change the time, open **Download Theme Songs** in **Administration → Scheduled Tasks** and choose **Edit Schedule**.
- The setup steps no longer ask you to restart Silo or add a trigger: current Silo adds plugin tasks as soon as a plugin is installed.
- Release binaries are signed with GitHub's build provenance attestation, so Silo shows the plugin as verified.

Requires a Silo server from October 21, 2026 or later; older servers refuse plugins that declare a default schedule.

Linux amd64 and arm64 binaries and checksums are attached.
