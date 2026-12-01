Theme Songs v0.3.4

Movies and shows stored in more than one library get themes again.

- Silo lists an item's files from every library that holds it, unless an administrator turns on `catalog.scope_versions_to_library`. Theme Songs expected only the files of the library it was reading, so it refused a movie stored in both Movies and Animated Movies in both libraries, and did the same to a show whose episodes are split across libraries, with `catalog file missing from selected library admin inventory`. A file that Silo places in another library is now left to that library. A file Silo has no record of at all is still refused. Thanks to @ArmoiraglatZ (#16).

Nothing needs to be changed after upgrading. The next full run picks up the items that were refused. For a run right away, choose **Download now** on the Theme Songs page.

Linux amd64 and arm64 binaries and checksums are attached.
