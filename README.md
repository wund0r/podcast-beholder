# podcast-beholder

A small podcast workflow helper with a terminal status dashboard.

```sh
go build -o beholder .
./beholder
```

`beholder status` opens the same dashboard. Use `--plain` for a single text snapshot
(also selected automatically when input or output is not a terminal).

The default locations are `~/nc/Подвал/{vodim,zp}` and `~/git/rpgbasement`.
They can be overridden:

```sh
./beholder --root /path/to/podcast-folders --blog /path/to/rpgbasement
./beholder status --plain
```

Go 1.24 or newer is required. The interface uses Bubble Tea and Lip Gloss.
Audio rendering needs `reaper`, `ffmpeg` and `ffprobe` on PATH. Video and artwork
generation also use FFmpeg. Storage uploads need `ssh` and a modern OpenSSH `scp`
(SFTP mode); the file-manager shortcut needs `lf`.

## Working on an episode

Put the built binary on your PATH, for example by adding this checkout:

```sh
export PATH="$PATH:/home/wund0r/git/podcast-beholder"
cd ~/nc/Подвал/vodim
beholder 80
```

The current directory selects the podcast: `vodim` uses the `hoav` prefix, and
`zp` uses `zp`. No title or action name is required. Bonus IDs such as `s2` work
too. Run the same command again as you progress through the episode.

For a new episode, the command creates:

```text
hoav_80/
  hoav_80-notes.md     # starts with "# 80"; add the title later
  hoav_80.xcf         # copied from hoav_xx.xcf
  hoav_80_video.xcf   # copied from hoav_xx_video.xcf
```

Both templates must exist in the podcast directory. They are copied before the
episode directory is put in place, so a failed copy can be retried. Existing
notes and artwork are preserved.

For existing episodes, the command performs the next available step. With a saved
REAPER project, title and square cover, it prepares audio artwork and metadata,
then renders a 128 kbps CBR MP3 and a 24-bit/48 kHz FLAC master. The next invocation
generates the spectrum video from that FLAC and prepares blog and social drafts inside the
episode directory, then stops at **Ready to
publish**. Review/edit the drafts, then invoke it again to upload the MP3 and
square cover and copy the blog files into Hugo. This finishes at **Transferred**;
source recordings stay in the episode directory. With Nextcloud configured, the
audio render also creates an expiring MP3 share, and another invocation after
**Transferred** compresses and archives the episode, freeing its local space.
Blog deployment and social
posting remain manual. A title is needed for rendering and posts, but not for
creating an episode.

Options go before the episode, for example `beholder --blog /path/to/blog 80`.
`--root` selects the dashboard's scan directory; episode actions always use the
current directory. Running without an episode continues to open the dashboard.

## Podcast settings

The two existing podcasts work without configuration. To override their settings
or use another podcast directory, place `podcast.json` in that directory:

```json
{
  "name": "Водим",
  "prefix": "hoav",
  "blog_prefix": "v-hoav-",
  "spectrum_color": "auto",
  "template_set": "vodim",
  "templates_dir": "/home/wund0r/git/podcast-beholder/templates/vodim",
  "season": 3,
  "tags": ["hoav", "osr", "vodim", "vodim-s3"]
}
```

`name` and `prefix` are required for a new podcast; omitted settings retain the
defaults in `vodim` and `zp`. For new podcasts, `blog_prefix` defaults to the file
prefix followed by `-`. Templates are named `<prefix>_xx.xcf` and
`<prefix>_xx_video.xcf`. The dashboard discovers configured podcast directories
under `--root` and adds tabs for them.

`template_set` selects bundled `vodim` or `zp` templates (matching the known
podcast by default; `zp` for a new podcast). `templates_dir` is optional and
overrides individual template files; omitted files use the bundled version.
Relative paths are resolved from the podcast directory. Changes in that directory
take effect on the next scan/action without rebuilding the binary. `season` and
`tags` supply blog metadata; season zero omits the season field.

## REAPER metadata and audio rendering

Save and close the episode in REAPER, then select it and press **Enter**, or run
`beholder NUMBER`. With the project, a title and `<base>.png` present, Beholder:

1. Creates `<base>_audio.jpg`, fitting the square cover within 1000 × 1000.
2. Updates the saved project's render metadata: podcast name as album/artist,
   episode title, numeric track number, Russian language, date/year and artwork.
   The existing metadata families used by `release.sh` are kept in sync, and
   custom tags are preserved. The original project is backed up to
   `<base>.RPP.before_beholder` before each metadata change.
3. Starts `reaper -newinst -nosplash -renderproject <temporary-project.RPP>`.
4. Checks the MP3's 128 kbps bitrate, duration, title/album/artist and embedded artwork,
   and the FLAC's duration, 24-bit depth, 48 kHz sample rate and channel count. Once both
   succeed, it places them at `output/<base>_final.mp3` and
   `output/<base>_final.flac` and shows **Rendered**.

Водим titles use `3.79: Episode title`; Зайду позже uses the episode title. Bonus
IDs appear in the title and do not get written into numeric track fields. The
metadata date is retained on reruns; an existing date is reused only when the
project identifies the same podcast and episode. `TYER` contains just the year.

The saved project's render source must be **Master mix**. The temporary render
copy explicitly selects **128 kbps CBR MP3** and **24-bit FLAC** (compression level 5)
as its two outputs, both at **48 kHz**. It retains the project's channel count
(stereo if unset), mix, effects and normalization settings. Both files come from
one REAPER render between exactly one `=START` and one later `=END` marker,
with no render tail. The saved project's format settings are preserved; only the
temporary copy overrides them. No video-cover item is added to the timeline;
the video PNG is needed only for the later spectrum video step.

The output duration must match the marker range (allowing 250 ms for encoder
rounding). This catches a partial file left by cancelling in REAPER's own window.
Render settings that trim/pad time or change project playback speed may fail this
check and need adjustment before using the automated step.

The render copy lives alongside the saved project so relative media paths still
work. REAPER runs as a separate process and exits when rendering finishes. It may
show its own render window or a dialog for missing media/plugins; this prototype
uses the normal desktop REAPER installation. Beholder displays elapsed time and
supports **Esc/Ctrl+C** cancellation. Diagnostic output is saved in
`output/<base>_reaper.log`. Both audio files are staged and checked before either
previous output is replaced. Failed/cancelled renders preserve the previous pair;
failures while installing the new files or saving state roll back the replacements.

Metadata and cover changes return managed episodes to **Prepare render**. A
failed/cancelled render can be retried with Enter. New render records track both
audio outputs and the effective render settings, including marker bounds. A
missing or changed managed FLAC master requires another audio render. Episodes
with only an MP3, or with a previous Beholder WAV render record, return to the
audio-render step. An externally rendered MP3/FLAC pair is also usable without
a Beholder render record. Existing files are kept until their replacements succeed.
For this prototype, changes to the mix or source recordings after a successful
render are not detected. If you re-edit the audio, move the old final MP3 aside
to request a fresh render. Save and close REAPER
before starting: unsaved edits are not part of the render, and an open editor
could later overwrite the metadata update.

After the audio render finishes, press **Enter** again to generate the video and
posts. The two actions let you listen to the final MP3 before encoding the video.

## Spectrum video

Select a **Rendered** episode and press **Enter**, or run `beholder NUMBER` from
its podcast directory. Both use the same next-step handler:

```text
output/zp_122_final.flac + zp_122_video.png
    → output/zp_122_visualized.mp4
    → local blog + social drafts (also needs zp_122.png and the episode title)
    → Ready to publish

Review/edit the drafts, then press Enter again:
    → MP3 + square PNG uploaded to storage
    → reviewed blog Markdown + thumbnail copied into Hugo
    → Transferred
```

The video uses the cover's dimensions, 25 fps, and full-width frequency bars
extending downward from the top edge. Bar height is 160 pixels at 1080p, scaled
for other cover sizes. H.264 video and AAC audio are encoded from the PNG and FLAC;
a REAPER video render or image item on its timeline is not required. Existing
`_final.mp4` files are preserved. The FLAC supplies both the spectrum and the
video's audio, and remains in `output/` as the local archival master. Hosting
uploads and the blog's audio-size metadata continue to use the MP3.

Video generation requires `output/<base>_final.flac`, with no MP3 or WAV fallback.
The soundtrack is encoded directly from this lossless master to AAC at 160 kbps.
Existing MP3/WAV-based spectrum videos are regenerated from FLAC on the next
video step. Older WAV files are left in place, but are no longer generated or used.

By default, a small Go palette sampler chooses a recurring accent with contrast
against the top of the cover, falling back to a light or dark neutral. No external
palette service or ImageMagick is needed. Set `spectrum_color` to a hex value such
as `"#e8bc80"` in `podcast.json` to override the automatic choice.

Progress shows percentage, encoding speed and estimated time remaining. The
dashboard stays responsive during rendering. **Esc/Ctrl+C** cancels the current
action; **q** cancels it and quits. Closing `lf` returns to the dashboard and
refreshes the episode list.

Successful renders are recorded in the episode's `.beholder.json`. The prototype
compares input size and modification time, color settings, recipe version, and
output size/modification time, and the source format. An
unchanged video is skipped; changing its audio source, cover or settings requests
a new video (or an audio render first if a managed output no longer matches its
record). This is inexpensive local
change detection, not content hashing. An older REAPER MP4 alone does not count
as a completed spectrum video.

Rendering uses a temporary file. Only successful completion replaces the
generated video and updates state. Encoding cancellation/failure preserves any previous
video and can be retried with Enter. **Ready to publish** means the video and
local post drafts are ready for review and transfer. Generation does not upload
media or write into the blog repository. **Transferred** means
the configured media uploads and blog copy are complete; it does not claim that
the blog has been deployed or social posts have been sent.

## Blog and social posts

The same **Enter** action creates missing drafts and generates the video. Episodes
with a current video show **Prepare posts** if local draft files are missing.
Templates are checked before a new video render starts when drafts need creating.
Existing drafts are reused without reading templates or notes again.

Generated files live in the episode directory:

```text
blog/
  index.md
  thumbnail.webp
posts/
  telegram.txt
  youtube.txt
  vk.txt
```

The blog Markdown and WebP thumbnail stay here until the separate transfer step
copies them into `<blog>/content/blog/<blog_prefix><episode>/`. Existing
directories with a suffix, such as `zp-119-dungeons-3`, are reused when there is
exactly one match. The blog URL comes from that planned destination, Hugo's
`baseURL`, and any front matter `slug` or `url` override. For example, `v-hoav-78` gives
`https://rpgbasement.xyz/v-hoav-78/`. All social templates receive this URL.
The prototype reads `hugo.toml` or `config.toml` and supports the blog's existing
`/:slugorcontentbasename/` permalink rule.

There are four independent templates per podcast in `templates/vodim/` and
`templates/zp/`: `blog.md.tmpl`, `telegram.txt.tmpl`, `youtube.txt.tmpl` and
`vk.txt.tmpl`. These are embedded when building; use `templates_dir` as shown above
to edit them without rebuilding. They use Go `text/template` with **`[[ ... ]]`**
delimiters, leaving Hugo shortcodes such as `{{% pod_zp_footer %}}` intact.

Available data:

| Variable | Source/meaning |
| --- | --- |
| `.Podcast.Name`, `.Podcast.Key` | Display name and template set (`vodim` / `zp`). |
| `.Episode`, `.EpisodeValue` | Episode ID; the latter is numeric for regular episodes, a string for bonus episodes. |
| `.Season`, `.Tags` | Podcast settings, or preserved existing blog metadata. |
| `.Title` | Dashboard title, normally the first notes heading with the episode prefix removed. |
| `.Description` | Markdown after the first notes heading. |
| `.DescriptionText` | Plain text version, retaining lists and link destinations. |
| `.Chapters` | REAPER `CHAP=` markers, sorted by time and relative to `=START`; each has `.Seconds`, `.Timestamp`, `.Title`. |
| `.YouTubeChapters` | Same chapters, with `00:00:00 Начало` prepended if needed. |
| `.BlogURL`, `.BlogSlug` | Public URL and actual destination directory name. |
| `.Date`, `.Summary`, `.Author` | Blog metadata; existing values are preserved. |
| `.AudioBytes` | Size of the final MP3 for the blog's podcast feed. |
| `.Slug`, `.URL` | Preserved Hugo front matter overrides, if present. |

Use `[[ toml .Title ]]` for TOML strings (it includes quotes and escapes), and
`[[ toml .Tags ]]` for arrays. For example:

```gotemplate
[[ .Podcast.Name ]] №[[ .Episode ]]: [[ .Title ]]

[[ .DescriptionText ]]

Слушать: [[ .BlogURL ]]
[[ range .Chapters ]]
[[ .Timestamp ]] [[ .Title ]]
[[ end ]]
```

Only project markers count; markers before `=START` or at/after `=END` are
excluded. Episodes without chapters are supported. The YouTube file contains
separately labeled title and description for copying into the upload form.

Dates are assigned on first generation and retained when filling missing files.
Existing Hugo metadata is imported when no local draft exists. After generation,
edit `blog/index.md` and the files in `posts/` directly: these files are authoritative.
Later changes to notes, chapters, templates or rendered audio do not regenerate
them. If you edit the blog's `slug` or `url`, update links in your social posts too.

Generated blog and social text replaces hyphens surrounded by ordinary spaces
(`" - "`) with en dashes (`" – "`), including text written directly in templates.
Tabs and newlines do not count as surrounding spaces. This formatting applies
during generation; transfer copies the reviewed drafts verbatim.

Beholder creates only missing local draft files and preserves every existing file,
including the blog thumbnail. It never creates `.generated` siblings in the
episode's `blog/` or `posts/`, and there is no **Review drafts** stage. Old local
candidate files and review records are ignored; the originals remain authoritative.
Once all local files exist, the next step transfers the edited blog files verbatim.
Deleting a draft explicitly makes it eligible for generation from the current
inputs again; other local drafts remain untouched. No social messages are sent
and no site deployment runs.

## Media and blog transfer

Select a **Ready to publish** episode and press **Enter**, or run `beholder NUMBER`
again. This separate action uploads the final MP3 and original square PNG and copies
the reviewed blog files. Source WAV recordings are preserved. Defaults for storage match
the existing `release.sh` scripts: SSH host `wundor@cloudsdale.eq.testchamber.one`,
under `/srv/rpgbasement/data/podcast/`:

| Podcast example | Directory | Audio | Cover |
| --- | --- | --- | --- |
| Водим 79, season 3 | `vodim/3-79/` | `vodim_3-79.mp3` | `vodim_3-79_logo.png` |
| Зайду позже 122 | `zp/122/` | `zp_122.mp3` | `zp_122_logo.png` |

The source cover is `<prefix>_<episode>.png`; the MP3 comes from
`output/<prefix>_<episode>_final.mp3`. Bonus episode IDs follow the same naming
rule, for example `vodim/3-s4/vodim_3-s4.mp3`.

Uploads use your SSH configuration and agent in batch mode. Keys and host trust
must already be set up; authentication errors appear in Beholder instead of
opening a password prompt inside the dashboard. During transfers, Beholder shows
the file being uploaded and elapsed time. **Esc/Ctrl+C** cancels the action.

Each file is copied to a temporary remote name and renamed after a successful
transfer. An interrupted transfer preserves the previous destination file.
Successful transfers are recorded individually in `.beholder.json`, including
the destination and local file size/modification time. A retry skips completed,
unchanged files; edits to post text or templates do not repeat uploads. Transfers
made previously by `release.sh` are uploaded once to establish Beholder's record.

If video and posts are complete but a transfer is missing or failed, the dashboard
shows **Ready to publish**. Press Enter to retry without regenerating the local
assets. Scanning and `--plain` use the local upload record and never connect to
the server; they do not detect files subsequently deleted or changed remotely.

After uploads succeed, Beholder copies the actual local `blog/index.md` and
`blog/thumbnail.webp`, including your edits, without rendering templates again.
Each completed copy is recorded in `.beholder.json`. A local blog edit requests
another copy without repeating unchanged media uploads.

If a copy would overwrite an edited Hugo file, Beholder leaves a `.generated`
candidate in the destination and shows **Review blog copy**. Apply it or delete
it to keep the existing file, then press Enter to finish the transfer.
This also protects existing blog posts created by `release.sh`.

Older combined post records are split automatically into local-draft and
blog-copy records, preserving completed uploads and pending reviews. Scanning
does this in memory; the next action that saves state persists the split.

To override the storage settings, add this object to the podcast's `podcast.json`:

```json
{
  "storage": {
    "host": "wundor@cloudsdale.eq.testchamber.one",
    "root": "/srv/rpgbasement/data/podcast",
    "podcast": "vodim"
  }
}
```

`podcast` controls both the remote subdirectory and filename prefix; `season`
from the podcast settings is prepended to the episode ID when nonzero. Known
podcasts inherit omitted storage fields. Use `"storage": null` to disable uploads
for a podcast; other podcast directories have uploads disabled until configured.
With uploads disabled, the separate transfer step still copies the blog files
before finishing at **Transferred**.

## Nextcloud sharing and archival

Nextcloud integration is optional. Copy `nextcloud.example.json` to
`~/.config/beholder/nextcloud.json` (or pass `--nextcloud-config /path/to/config.json`).
The example contains your existing server, user, sync root and archive destination.
Keep `/_archive_` excluded from the desktop client's synchronization, as in your
current setup. No API requests occur during dashboard scans or `--plain`.

Create a dedicated app password in Nextcloud's personal security settings. Store
only that password in `~/.config/beholder/nextcloud-password`, with permissions
`0600`, or supply it through `BEHOLDER_NEXTCLOUD_PASSWORD`. The environment variable
takes precedence. Passwords are never stored in episode state or passed to shell
commands. Keep the credential file outside this repository and the synced folder.
The configuration file itself contains only connection/path settings.

`sync_root` maps to `remote_root` (normally `/`). `archive_root` defaults to
`/_archive_/подвал`; archives go in its `vodim` or `zp` subdirectory. `work_dir`
defaults to `~/.cache/beholder/archives` (respecting `XDG_CACHE_HOME`) and must be
outside the sync root. It needs room for a compressed episode. `socket` optionally
overrides the desktop client's `$XDG_RUNTIME_DIR/Nextcloud/socket` path.
Nextcloud's desktop client must be running. Archiving also requires `7z` on PATH.

After REAPER produces the final MP3/FLAC pair, Beholder waits for MP3 sync, checks
that the remote bytes match the new render, and creates a public, read-only share.
Its expiration date is one calendar month ahead, clamped to the last day of the
following month when needed. The URL and expiry appear in the dashboard and CLI
and are saved in `.beholder.json`. A rerender updates the managed share; retries
recover it by its Beholder label instead of creating duplicates. Refreshing or
revisiting the episode does not extend the expiry. If sharing fails, the audio
remains rendered; the next Enter retries sharing before preparing video/posts.
Other, manually created shares are left alone.

After the usual media/blog transfer, press **Enter** on **Transferred** to archive:

1. Wait for sync and revoke the managed MP3 share.
2. Compress the complete episode into a `.7z` archive outside the sync directory.
   This includes source recordings, the FLAC master, video, artwork, REAPER files
   and edited posts. LZMA2 compression uses a delta filter for supported PCM WAVs;
   original files are preserved without audio re-encoding. Compression uses up to
   the available logical CPU count minus one (minimum one thread), and shows the
   thread count and elapsed time. Upload and verification show percentage progress.
3. Test the archive, upload it in resumable 64 MiB chunks, and stream the uploaded
   archive back through SHA-256 verification. This requires reading the archive
   over the network but does not create a second downloaded copy on disk.
4. Check that the source has not changed, delete the original folder from
   Nextcloud, and permanently purge only the newly deleted episode's trash entry.
   Existing unrelated or older trash entries are preserved.
5. Wait for the desktop client to remove the local folder, then remove the
   temporary archive and recovery journal.

Examples: `/_archive_/подвал/vodim/hoav_69.7z` and
`/_archive_/подвал/zp/zp_122.7z`. Existing destination files are never overwritten.
The source is kept until the archive passes verification. Symlinks/special files
are rejected rather than silently following them or omitting their targets.

**Archived** remains visible across refreshes for the current dashboard session.
The row disappears after restarting. Its local-file shortcuts are disabled.
`beholder NUMBER` checks the archive destination before creating a missing episode,
so an archived number does not accidentally create a new folder.

Esc/Ctrl+C cancels the current work. A temporary journal in `work_dir` lets the next
Enter resume a failed upload or cleanup, including after restarting or after the
local source folder has disappeared. Pending recovery rows show **Transferred**
with “Resume archive upload/cleanup”. Completed archives have no permanent local
catalog. Do not edit an episode while it is being archived; changed source files
stop cleanup. Successful transfer alone never deletes source recordings.

Without Nextcloud configuration, **Transferred** remains the final step and source
WAVs and the FLAC master stay in the episode directory.

## Controls

- **↑/↓** or **j/k**: select an episode and see its next step and available files.
- **Tab** or **←/→**: switch between all podcasts and each individual podcast.
- **Enter**: perform the selected episode's next available step.
- **Space**: open `lf` in the selected episode's directory.
- **r**: open the selected episode's `.RPP` project in REAPER.
- **R** (Shift+r): rescan the files, including changes saved in REAPER.
- **q**: quit (cancels an active action first).
- **Esc/Ctrl+C**: cancel an active action, or quit when idle.

REAPER opens without blocking the dashboard. The REAPER and refresh shortcuts
are available while no pipeline action is running.

The interactive view needs a terminal of at least 65 columns by 18 rows.

## Prototype stages

| Stage | Local evidence |
| --- | --- |
| Planned | Episode directory exists, but its main RPP does not. |
| Editing | RPP exists; the square cover for audio artwork is missing. |
| Prepare render | Title/artwork/metadata needs preparation; Enter prepares and starts REAPER. |
| Awaiting render | Metadata is current; the managed final audio render is missing or needs retrying. |
| Draft rendered | Metadata is prepared and a draft MP3 exists; Enter renders the final MP3 and FLAC master. |
| Rendered | Final MP3 and FLAC master are ready; the spectrum video is missing or outdated. |
| Prepare posts | Spectrum video is current; some local draft files are missing. |
| Ready to publish | Video and local drafts are current; Enter uploads media and copies the blog files. |
| Review blog copy | Edited Hugo files have copy candidates awaiting review. |
| Transferred | Media uploads and blog copy are complete; with Nextcloud, Enter archives the episode. Also used for interrupted archive recovery. |
| Archived | Verified remote archive and completed cleanup; retained only in the current dashboard session. |

Later artifacts take precedence over earlier stages. Early stages remain simple
heuristics: the prototype does not compare the MP3 to the REAPER project or
determine whether the blog was deployed. The detail panel shows local blog and
post readiness alongside the generated spectrum video.

Titles come from the first Markdown heading in episode notes. Numeric placeholder
headings appear as `Untitled`. The scanner also recognizes `notes.md` and a single
alternatively named `*-notes.md`, and supports bonus episodes such as `hoav_s2`.
Before drafts exist, REAPER metadata provides a fallback only when its track
number matches the episode, avoiding titles inherited from templates. Once all
local drafts exist, notes are no longer read: the saved REAPER metadata supplies
the audio title, with the blog title as a fallback. Editing notes at this point
does not send completed audio back to rendering.

`main.go` handles startup, `config.go` identifies podcasts, `workflow.go` dispatches
steps, `video.go` renders and records videos, and `palette.go` chooses colors.
`reaper_project.go` edits project blocks, `reaper_metadata.go` prepares tags and
artwork, and `reaper_render.go` runs the isolated audio render.
`posts.go` renders templates and preserves edited drafts, `post_data.go` collects
blog metadata and descriptions, and `chapters.go` extracts REAPER chapters.
`upload.go` transfers media and `blog_copy.go` copies reviewed blog files.
`scan.go` infers stages; `dashboard.go` and `actions.go` handle the interface and
background actions. Scanning and `--plain` remain read-only.
