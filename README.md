# jellybot

jellybot organizes media files into a [Jellyfin](https://jellyfin.org) library. It identifies each file by its contents, not by its name. Thus, a file called `the other movie with Mace Windu.mkv` becomes:

```
Movies/The Matrix (1999) [tmdbid-603]/The Matrix (1999) [tmdbid-603].mkv
```

jellybot uses only deterministic methods: file hashes, exact file sizes, embedded tags, and audio fingerprints. Every lookup goes into a local database, so the first run is slow and the next runs are fast.

## Install

```
go install github.com/amwolff/jellybot/cmd/jellybot@latest
```

For audio files without tags, also install `fpcalc` (Chromaprint), for example `apt install libchromaprint-tools` or `brew install chromaprint`. To convert subtitles in `.txt` files, install `ffmpeg` (with `ffprobe`), for example `apt install ffmpeg` or `brew install ffmpeg`. jellybot finds them in `PATH`.

## Usage

```
jellybot tui  SOURCE DESTINATION   # two-pane preview; apply with "a"
jellybot plan SOURCE DESTINATION   # dry run: print the plan, change nothing
```

`DESTINATION` is the root of your libraries. jellybot writes into these subdirectories:

| Directory | Jellyfin library type |
|---|---|
| `Movies/` | Movies |
| `Shows/` | Shows |
| `Music/` | Music |
| `Unidentified/` | Home Videos and Photos (Jellyfin does no lookups there) |

Unmatched files stay in `SOURCE`. To send one to `Unidentified/`, press `u` on its row. The file keeps its name and its path below `SOURCE`. With `--unidentified-flat`, it keeps only its name.

Files that are not media files, sidecars, or album images (an `.nfo` file, for example) also stay in `SOURCE`. jellybot does not list them, but it tells how many the scan found: `12 other files` in the status line and in the summary of `jellybot plan`. Without `-r`, the scan finds only the files directly in `SOURCE`.

### Flags

Each flag also reads an environment variable: `--tmdb-api-key` reads `JELLYBOT_TMDB_API_KEY`, and so on.

| Flag | Default | |
|---|---|---|
| `--move` | copy | Start in move mode. The `m` key changes the mode. |
| `-r`, `--recursive` | off | Scan subdirectories. The `r` key changes it. |
| `--chmod` | | Octal mode overrides: `D0750` for directories, `F0640` for files, a bare `0755` for both. |
| `--chown` | | Owner override as numeric `UID:GID`, for example `1000:1000`. |
| `--jobs` | 4 | Files to identify at the same time. |
| `--db` | `~/.cache/jellybot/jellybot.db` | The database. |
| `--log-file` | | Log of the TUI (with `--debug` for more detail). |
| `--tmdb-api-key` | | TMDB key or read access token. Needed for videos. |
| `--opensubtitles-api-key` | | OpenSubtitles key. |
| `--acoustid-api-key` | | AcoustID application key. |
| `--acoustid-min-score` | 0.9 | Lowest AcoustID score to accept, above 0 and at most 1. |
| `--imdb-cross-check` | off | Drop an ambiguous OpenSubtitles candidate whose TMDB record has another IMDb ID (see [ambiguous videos](#how-identification-works)). |
| `--movies-dir`, `--shows-dir`, `--music-dir`, `--unidentified-dir` | `Movies`, … | Subdirectory names. |
| `--unidentified-flat` | off | Put unidentified files directly in `Unidentified/`, without their subdirectories. Two files with the same name then show a conflict. |

The overrides apply to the files that jellybot copies or moves, their sidecars, and the directories that jellybot creates. jellybot does not change directories that exist.

### API keys

All keys are free for non-commercial use:

- **TMDB:** <https://www.themoviedb.org/settings/api>
- **OpenSubtitles:** <https://www.opensubtitles.com/en/consumers>
- **AcoustID:** <https://acoustid.org/new-application>

srrDB and MusicBrainz do not need keys.

### TUI keys

| Key | Action |
|---|---|
| `↑`/`↓`, `k`/`j`, `pgup`/`pgdn`, `g`/`G` | Move |
| `space` | Skip or include the row |
| `m` | Copy or move |
| `r` | Recursive on or off (scans again) |
| `u` | Send an unmatched file to `Unidentified/` |
| `c` | Next candidate of an ambiguous file, the most-linked first (jellybot records the choice) |
| `R` | Look up the row again, without the cache |
| `a` | Apply (asks first) |
| `q`, `ctrl+c` | Quit (`ctrl+c` during the apply step stops after the current file) |

## How identification works

**Videos:**
1. The [OpenSubtitles hash](https://trac.opensubtitles.org/projects/opensubtitles/wiki/HashSourceCodes) (size and the first and last 64 KiB) goes to OpenSubtitles, which knows the hashes of many releases.
2. If OpenSubtitles has no match, srrDB finds scene releases by exact file size. jellybot confirms each candidate with the CRC32 of the full file.
3. TMDB gives the names.

**Ambiguous videos:** users link subtitles to movies by hand, so OpenSubtitles can link one hash to more than one movie or episode. jellybot then shows each candidate with the number of subtitles that link it, the most-linked first. With `--imdb-cross-check`, jellybot also drops each candidate whose TMDB record has another IMDb ID than OpenSubtitles gives (a sign of a wrong link). If one candidate is left, it is the identity. If the check would drop all of them, it keeps them all. For a series, the check costs one more TMDB request.

**DVDs:** a `VIDEO_TS` folder with `.vob` files in it is a DVD, which Jellyfin plays as one video. jellybot copies or moves the folder as a whole into the folder of the movie, for example `Movies/The Matrix (1999) [tmdbid-603]/VIDEO_TS/`. No provider knows the contents of a DVD, so the folder that holds `VIDEO_TS` must have the name of the movie in the form `tmdb:603` or `imdb:tt0133093` (see [Naming a file yourself](#naming-a-file-yourself)). A DVD can only be a movie, and no other file can go to its folder. Without `-r`, jellybot finds the DVDs whose folders are directly in `SOURCE`. `SOURCE` itself cannot be the folder of a DVD. jellybot does not read Blu-ray folders (`BDMV`).

**Disc images:** Jellyfin plays an `.iso` file of a DVD or a Blu-ray as one video, so jellybot copies or moves it like any other video: `tmdb:603.iso` becomes `Movies/The Matrix (1999) [tmdbid-603]/The Matrix (1999) [tmdbid-603].iso`. No provider knows the contents of a disc image, so it must have a name of the form `tmdb:<ID>` or `imdb:<tt ID>`. Without one, it stays unmatched and jellybot asks OpenSubtitles and srrDB nothing. jellybot does not read `.img` files.

**Audio:**
1. Embedded tags (artist, album, and title) give the path directly.
2. Without tags, `fpcalc` makes a fingerprint, AcoustID finds the recording, and MusicBrainz gives the release.

AcoustID gives each match a score from 0 to 1. jellybot accepts a score of 0.9 or more; `--acoustid-min-score` changes this. AcoustID does not know tracks shorter than about 13 seconds (a short intro, for example), so jellybot cannot match these by fingerprint.

**Sidecars:** subtitles (`.srt`, `.ass`, …) and lyrics (`.lrc`) go with their main file and keep their suffix, for example `.en.forced.srt`.

- Subtitles can also be in a `Subs`, `Sub`, `Subtitles`, or `Subtitle` directory (in any case) next to the video, one level down. A file there whose name starts with the name of the video goes with that video. If the directory is next to only one video, all its subtitle files go with that video, and the whole name becomes the suffix: `Subs/English.srt` gives `.English.srt`. A numbered name in the RARBG style gives a dot after the number, so that Jellyfin finds the language: `Subs/2_English.srt` gives `.2.English.srt`. A directory with media files in it is not a subtitle directory.
- VobSub subtitles (`.idx` and `.sub`) go only as a pair with the same name. A `.sub` file that is text (MicroDVD) goes alone.
- Album images go with the tracks of their album, with their names (`.jpg`, `.png`, `.webp`, and others). Jellyfin reads these names in the album folder:
  - The cover: `folder`, `cover`, `poster`, `jacket`, `default`, or `albumart`.
  - Other album art: `logo`, `clearlogo`, `clearart`, `cdart`, `disc`, `banner`, `landscape`, and `thumb`, and the backdrops `fanart`, `background`, `art`, and `backdrop`, also numbered from 1 to 20 (`fanart-1`, `backdrop2`).

  It does not read other names, such as `front.jpg` or `back.jpg`, so jellybot leaves these in the source. jellybot also leaves the `extrafanart` directory (more backdrops) in the source. The images of a multi-disc album can be in the parent of its disc folders (`CD1`, `Disc 2`, …), unless a disc folder has a cover of its own. The images go only if all the tracks of the album folder go to one album; if not, or if the library has another file with the name, the images stay in the source with a warning. Without a cover, Jellyfin falls back to a cover embedded in a track and to TheAudioDB.
- Jellyfin does not read subtitles in `.txt` files, so they become `.srt` files: `Movie.pl.txt` gives `.pl.srt`. SubRip subtitles only get the new extension. ffmpeg converts MicroDVD, MPL2, TMPlayer, and SubViewer subtitles to SubRip; for MicroDVD, which counts frames, it uses the frame rate of the video unless the first line gives one. A line without an end time (the last line of a TMPlayer file) lasts 5 seconds. In move mode, the `.txt` file goes away after the conversion; in copy mode, it stays.

  jellybot leaves a `.txt` file in the source and shows a warning (⚠) below the row if ffmpeg is not installed, if the file is not UTF-8 (ffmpeg would leave out its lines with other characters), or if the `.srt` file would get the name of other subtitles of the video (`Movie.txt` next to `Movie.srt`). Convert these files yourself, then scan again. The apply prompt tells how many of these files stay in the source.

## Naming a file yourself

If jellybot cannot identify a file but you know what it is, give the file the name `<provider>:<ID>` and keep the extension. This name goes before all other methods. jellybot gets the titles from the provider.

| Name | Meaning |
|---|---|
| `tmdb:603.mkv` | The movie with the TMDB ID 603. |
| `tmdb:1396:s01e02.mkv` | Season 1, episode 2 of the series with the TMDB ID 1396. |
| `imdb:tt0133093.mkv` | The movie or the episode with this IMDb ID. |
| `imdb:tt0903747:s01e02.mkv` | Season 1, episode 2 of the series with this IMDb ID. |
| `tmdb:603:part1.avi` | Part 1 of the movie with the TMDB ID 603, which is in several files (see below). `imdb:tt0133093:part1.avi` works too. |
| `musicbrainz:<recording MBID>.flac` | The MusicBrainz recording. |
| `tmdb:603.iso` | A disc image of the movie with the TMDB ID 603, which must have a name (see [disc images](#how-identification-works)). |
| `tmdb:603/VIDEO_TS/` | A DVD of the movie with the TMDB ID 603: the name goes on the folder that holds `VIDEO_TS`. |

The IDs are in the page addresses of the providers, for example `themoviedb.org/movie/603`, `imdb.com/title/tt0133093`, and `musicbrainz.org/recording/<MBID>`.

If the name is not valid, or the provider does not have the ID, the file stays unmatched and its row tells why. Sidecars go with the file as usual: `tmdb:603.en.srt` goes with `tmdb:603.mkv`.

**Movies in several files:** `tmdb:603:part1.avi` and `tmdb:603:part2.avi` become `The Matrix (1999) [tmdbid-603]-part1.avi` and `The Matrix (1999) [tmdbid-603]-part2.avi` in the folder of the movie, and Jellyfin plays them as one movie. Give each file of the movie a part name; Jellyfin does not join a part to a file without one. Only a movie has parts, and Jellyfin does not play DVD folders as parts.

**Albums:** give a directory the name `musicbrainz:<release MBID>`. The audio files in it and in its subdirectories (`CD1` and `CD2`, for example) then get the tracks of that release:

- The files take the tracks in the natural order of their names (`2` is before `10`). The directory must have as many audio files as the release has tracks.
- The length of a file must be within 10 seconds of the length of its track. If it is not, the file stays unmatched and its row tells why.
- A file in the directory with the name `musicbrainz:<recording MBID>` takes the track of that recording. The other files take the other tracks in order. Use this when the order of the names is not the order of the tracks.

jellybot records the identity for the contents of the file. Thus, the file keeps the identity when it has another name. The exception is an audio file with complete tags: without the name, the tags go first.

## Safety

- The destination file is byte-identical to the source, except for converted subtitles. A copy goes to a temporary file. jellybot then reads the copy again and compares SHA-256 hashes before it renames the copy into place.
- A move is a rename. Across filesystems, it is a verified copy, and jellybot removes the source only after the copy is in place.
- A DVD goes as a whole. Its files go to a temporary folder next to the destination, and jellybot renames the folder into place when all the files are there. If a step fails, all the files of the DVD stay in the source.
- ffmpeg writes converted subtitles to a temporary file, which jellybot renames into place. jellybot removes the `.txt` file only after that, and keeps it if ffmpeg reports an error.
- jellybot never overwrites a file. If a different file is at the destination, the row shows a conflict.

## The database

- The database holds file hashes, the identity of each file (IDs only), and the raw provider responses.
- "Not found" responses expire after 30 days. TMDB responses expire after 180 days, as the TMDB terms require.
- jellybot discards an expired entry when it reads it.

## Data sources

- This product uses the TMDB API but is not endorsed or certified by TMDB. ![TMDB](https://www.themoviedb.org/assets/2/v4/logos/v2/blue_short-8e7b30f73a4020692ccca9c88bafe5dcb6f8a62a4c6bc55cd9ba82bb2cd95f6c.svg)
- Subtitle hash data: [OpenSubtitles](https://www.opensubtitles.com).
- Scene release data: [srrDB](https://www.srrdb.com).
- Fingerprint data: [AcoustID](https://acoustid.org) (CC BY-SA 3.0).
- Music metadata: [MusicBrainz](https://musicbrainz.org) (CC0).

## License

MIT
