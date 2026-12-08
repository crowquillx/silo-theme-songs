#!/usr/bin/env python3
"""Collect dependency license texts from `go list -m -json all`."""
import json
from pathlib import Path
import subprocess


# animap.json is downloaded at run time, not shipped, but its ODbL notice is
# kept here with the other attributions.
ANIMAP_NOTICE = (
    '\n## animap data\n\n'
    'Theme Songs downloads [animap](https://github.com/cplieger/animap)\'s '
    '`animap.json` at run time to map anime seasons to AniDB. It does not ship the data.\n\n'
    '```text\n'
    'animap is made available under the Open Database License (ODbL) 1.0; its contents under the Database Contents License (DbCL) 1.0. It contains information from AniDB (https://anidb.net): which episodes exist, with their kind, number and AniDB episode id, the anime types and MyAnimeList links, licensed under CC BY-NC-SA 4.0; the initial AniList links from anime-offline-database (https://github.com/cedya77/anime-offline-database), made available under the ODbL 1.0 and DbCL 1.0; the initial mappings from Anime-Lists (https://github.com/Anime-Lists/anime-lists); and AniList ids (https://anilist.co). This product uses the TMDB API but is not endorsed or certified by TMDB. TVDB series and episode ids are from TheTVDB (https://thetvdb.com).\n\n'
    'ODbL 1.0: https://opendatacommons.org/licenses/odbl/1-0/\n'
    'DbCL 1.0: https://opendatacommons.org/licenses/dbcl/1-0/\n'
    '```\n'
)


def main():
    subprocess.run(['go', 'mod', 'download', 'all'], check=True)
    remaining = subprocess.check_output(['go', 'list', '-m', '-json', 'all'], text=True)
    decoder = json.JSONDecoder()
    sections = [
        '# Third-party notices\n\n'
        'This release uses the modules below. Each section preserves the license '
        'and notice files distributed with its pinned Go module.\n'
    ]
    while remaining.strip():
        remaining = remaining.lstrip()
        module, end = decoder.raw_decode(remaining)
        remaining = remaining[end:]
        if module.get('Main'):
            continue
        root = Path(module['Dir'])
        files = sorted(p for p in root.iterdir() if p.is_file()
                       and p.name.lower().startswith(('license', 'copying', 'notice')))
        if not files:
            raise SystemExit(f"No license found for {module['Path']}")
        sections.append(f"\n## {module['Path']} {module['Version']}\n")
        for path in files:
            sections.append(f'\n{path.name}\n\n```text\n{path.read_text().rstrip()}\n```\n')
    go_root = Path(subprocess.check_output(['go', 'env', 'GOROOT'], text=True).strip())
    sections.append('\n## Go standard library\n\n```text\n'
                    + (go_root / 'LICENSE').read_text().rstrip() + '\n```\n')
    sections.append(ANIMAP_NOTICE)
    rendered = ''.join(sections)
    Path('THIRD_PARTY_NOTICES.md').write_text(
        '\n'.join(line.rstrip() for line in rendered.splitlines()) + '\n')


if __name__ == '__main__':
    main()
