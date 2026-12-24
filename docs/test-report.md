# Test report

Linux (WSL2), Go 1.27.2. No phone, iPhone or Google account was used, so nothing here is "real" in the sense of real data or devices.

- **synthetic**: the real binary or code against a made-up backup and export (`internal/testfixture`), or fakes for the browser and phone.
- **auto**: covered by `go test ./...`.
- **manual**: one-off scripted run (pty for the CLI, headless Chromium at 1100 px and 360 px for the GUI), with Google unreachable. Not in the repo.
- **not testable here**: needs your phone, account or Mac. See the checklist.

The fixtures have a one-to-one RCS chat, a group with the owner listed three times, emoji and other non-ASCII text, photo/video/vCard attachments, a failed attachment, an empty conversation, a 3,000 to 20,000 message conversation and (GUI) 3,000 conversations. The backup's `sms.db` is a cut-down schema, not a full iOS one.

## CLI

| Feature | How | Result |
|---|---|---|
| `pair` (browser) | synthetic, manual: fake `chromium` that closes early | Pass up to Google: falls back to paste. Real sign-in not testable here |
| `pair -paste` | synthetic, manual: 9 KB cookie line in a terminal, bad input, Ctrl+C | Fixed (long lines, Ctrl+C). macOS terminal not testable here |
| `pair -cookies FILE` | auto (bad file), manual (good file, offline) | Pass up to Google |
| `pair -qr` | manual, offline | Error path passes. QR scan not testable here |
| `export` | auto with a fake phone: resume after sign-out, attachment download; no or unreadable sign-in | Pass. Real download not testable here |
| `export -out -list-only -refresh-list -retry-previews -parallel` | manual: parsed, then stop at the unreadable sign-in | Behaviour with a phone not testable here |
| `backups` | auto | Pass; emoji device name. Encrypted label: code review only |
| `inject` (dry run) | auto | Pass; backup unchanged |
| `inject -write` | auto | Pass |
| `inject -no-attachments` | auto | Pass |
| `inject -limit N` | auto | Pass |
| `inject -me` | auto (accepted on a write); owner detection auto | Pass |
| `inject` again: skip duplicates | auto | Pass; backup unchanged |
| `inject` again: repair blank bubbles, move misfiled | auto | Pass |
| `inject` on encrypted backup | auto | Refused |
| `-backup`, `-archive` (relative, `[` in path) | auto | Fixed |
| `verify` | auto | Pass; exit 1 when problems |
| `verify -all -csv`, `-me` | auto (`-all -csv`), `-me` shares inject's code | Pass |
| `undo` | auto: byte for byte, two writes, other copy, newer backup | Fixed, see below |
| `unpair` | auto (broken sign-in) | Fixed. Real removal from the phone not testable here |
| `<step> -h` | manual | Fixed: `unpair -h` used to unpair |
| `gui`, no argument | manual | Pass; opens browser |
| `gui -listen` | manual, over the LAN address of this machine; bad value | Pass. Port 80 fix is code review only (no permission to bind). A second physical device not testable here |
| `MV2IOS_NO_BROWSER` | manual | Pass |
| `MV2IOS_DEBUG` | code review (turns on libgm logging) | Not testable here without a session |
| `--version`, `help`, unknown step | auto | Pass |
| Release targets linux amd64/arm64, macOS arm64/amd64 | cross-compiled and vetted with the workflow's flags | Pass. macOS binaries not run; workflow not run on GitHub |

## GUI

All manual, synthetic, at both widths unless noted.

| Action or endpoint | Result |
|---|---|
| Sign in with Google | Pass up to Google (fake browser closed early shows the paste box) |
| QR code button | Error path passes; showing and scanning the code not testable here |
| Paste sign-in: open, cancel, empty, incomplete, complete | Pass. Fixed: instructions overflowed at 360 px |
| Unlink | Pass with a broken sign-in |
| Folder field; status and button states | Pass: no conversations, 4, 3,000 |
| "Fetch the list again", "Retry previews", Download messages | Button state and sign-in errors only; download not testable here |
| Backup list, Look for backups again | Pass. Encrypted or multiple backups: code review only |
| Check what will be added | Pass; backup unchanged |
| Add to backup | Pass |
| Verify against download | Pass, before and after writing |
| Undo changes | Pass; byte for byte |
| Stop button | Now shown only for pair, export, unlink. Stopping a live export not testable here |
| Page reload mid-flow | Pass |
| Donate links | Link target checked |
| Steps out of order (export/unlink unpaired, undo before write, verify before inject) | Pass, clear errors |
| Missing or wrong token, foreign Host or Origin | 403 (auto and manual) |
| Wrong method, unknown path, bad body | 405, 404, 400 |
| `GET /`, `/api/state`, `/api/events`; `POST pair, export, inject, verify, undo, unpair, cancel` | Exercised by the above |
| Ctrl+C with the page open | Pass |

## Bugs fixed

"Test" is the automated test, or "script" for the manual runs only.

| Bug | Test |
|---|---|
| `undo` after making a new backup overwrote it with old files. It now refuses (see finding 2) | auto |
| `undo` could restore a different folder with the same device ID, and report success for the one you named | auto |
| `inject -write` with a relative `-backup` could not be undone from another folder | auto |
| Two writes in the same second would overwrite the saved originals | auto (back-to-back writes) |
| An unfinished undo folder blocked all earlier undos | review |
| Folder names containing `[` gave "no conversations found" and hid undo | auto |
| A chat with nothing to import was created empty, and empty groups were reported as "removed from an earlier import" | review |
| `unpair -h` unpaired; stray arguments silently dropped every later flag | auto |
| CLI `unpair` could not delete a sign-in Google had rejected | auto |
| Ctrl+C was ignored at the paste prompt and during inject/verify (a second press now quits) | script (prompt) |
| Pasted cookie lines over 4095 bytes (Linux) or 1024 (macOS) were cut off | script (Linux) |
| GUI: buttons could stay disabled after a step finished, including when a large run overflowed the event queue | auto (queue) |
| GUI: "Add to backup" could be enabled for a backup or folder that was not the one checked | script (folder) |
| GUI: quitting could cut off a write in progress | review |
| GUI: Stop did nothing during inject, verify, undo | review |
| GUI: Unlink stopped with the Stop button deleted the sign-in | review |
| GUI: a second mv2ios on another port signed the first page out | auto (cookie name) |
| GUI: `-listen` on port 80 rejected every request | review |
| GUI: paste instructions overflowed on a phone | script |
| Ctrl+C took 3 s with a page open | script |

## Code audit

Findings from the audit of 76fb459. "Already" means the fix was in before this round; those were checked by reading the code.

| # | Finding | Status | Test |
|---|---|---|---|
| 1 | Cut-off conversation list accepted as complete | Fixed: silence only counts if the phone still answers a request it answered before; the archive request is retried | auto |
| 2 | Stale undo overwrites a newer backup | Fixed: the journal records file hashes. Undo journals without them (older versions) are refused if the backup is dated later and `Manifest.db` differs from the saved original, or `sms.db` or `Manifest.db` is missing | auto |
| 3 | Partial conversations and failed downloads saved as finished | Fixed: retried and merged; `export -update` (GUI checkbox) for new messages | auto |
| 4 | Interrupted write leaves a bad manifest | Fixed: the next inject rolls it back; verify checks Manifest rows, sizes and digests of `sms.db` and attachments | auto |
| 5 | Ctrl+C on gui does not wait for the job | Waiting and Stop: already. Added: no job starts while quitting; SIGTERM and SIGHUP also wait. A second Ctrl+C still quits at once | code review |
| 6 | Fatal events ignored after connecting | Fixed | auto |
| 7 | Cookies pasted over plain HTTP | Warning in the GUI and README | code review |
| 8 | Failed save of originals hides a good undo | Fixed: built under a temporary name, then renamed; damaged folders skipped | auto |
| 9 | `pair -paste` truncated long lines | Already | manual (earlier) |
| 10 | Undo keyed by folder name | Already | auto |
| 11 | Chrome on macOS keeps running | Wording now says to quit the browser. Not verified on a Mac | not testable here |
| 12 | Later Ctrl+C swallowed | Already | code review |
| 13 | `saveSession` unlocked, not atomic | Fixed | code review |
| 14 | Imported message never gains a later attachment | Fixed | auto |
| 15 | Snap Chromium private `/tmp` | Profile goes in `~/snap/<name>/common`. Not tried with a snap | not testable here |
| 16 | Replayed dry run enables "Add to backup" | Already | code review |
| 17 | `gui -listen` on port 80 | Already | code review |

The GUI changes (warning, new checkbox, verify and inject notes) were not viewed in a browser.

## Not fixed

- `-retry-previews` originals don't replace previews already injected. Undo, then inject again.
- `verify` reports messages as missing if you used `-limit` or `-no-attachments`.
- `verify`'s Manifest.db check has not been run on a backup made by a real iPhone; if it reports files you did not change, say so.
- `undo` now also refuses if restore software rewrites `Manifest.db` or `sms.db` in the backup folder (not checked with Finder or `idevicebackup2`).
- An attachment that can never be downloaded makes its conversation be fetched again on every export.
- On macOS, if the terminal lacks Full Disk Access, mv2ios may say no backups were found rather than permission denied (not verified).
- Undo leaves empty folders it created inside the backup.

## Checklist: what you need to test

Use an iPhone you are willing to set up again. Build first: `go build -o mv2ios ./cmd/mv2ios`.

**Pairing and export** (Android phone, Google account)
- [ ] `./mv2ios pair`: sign in, close the window, tap the emoji on the phone.
- [ ] `./mv2ios unpair`; check the computer is gone from Google Messages > Device pairing.
- [ ] `./mv2ios pair -paste` on the Mac, following the printed steps. The whole cURL command must paste, then press Enter on an empty line.
- [ ] `./mv2ios pair -qr` if your phone offers the QR scanner.
- [ ] `./mv2ios export`, press Ctrl+C partway, run it again: it should skip finished conversations. Then `./mv2ios export -retry-previews`.
- [ ] `./mv2ios gui`: repeat sign-in, QR and download from the page, and press Stop during a download.
- [ ] `./mv2ios gui -listen 0.0.0.0:8080`: open the printed address on your phone's browser.

**Backup and restore** (iPhone, Mac)
- [ ] Finder > the iPhone > untick *Encrypt local backup* > *Back Up Now*.
- [ ] `./mv2ios backups` lists it (if not, give the terminal Full Disk Access).
- [ ] `./mv2ios inject`, then `./mv2ios inject -write`.
- [ ] On the iPhone turn off iCloud Messages and Find My. Finder > *Restore Backup*.
- [ ] Check a group chat, a photo, a video and an emoji message.
- [ ] *Back Up Now* again, then `./mv2ios verify -all -csv report.csv`.
- [ ] `./mv2ios undo` should now refuse, because of the new backup.

**Linux** (still untested end to end)
- [ ] `idevicepair pair`, `idevicebackup2 encryption off` if needed, `idevicebackup2 backup --full ~/iphone-backups`.
- [ ] `./mv2ios inject -write`, then `idevicebackup2 restore --system --settings ~/iphone-backups`.
- [ ] Back up again and `./mv2ios verify`.
