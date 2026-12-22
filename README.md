# Navidrome BPM export and Lyrion rating and playback sync

This program exports a [Navidrome](https://navidrome.org/) user's ratings to music-file `BPM` tags (1–5 stars become 20–100 BPM). [Lyrion](https://lyrion.org/) can import those tags using the **Ratings Light** plugin. Install **Rescan Music Library** in Lyrion to schedule rescans.

Two optional imports can run together or independently. `-import-lyrion-ratings` fills empty Navidrome ratings from Lyrion. `-sync-last-played` imports newer last-played timestamps so smart playlists reflect listening on either server. Both cover all matched local track formats. BPM tagging supports MP3, FLAC, and M4A.

## Build and rating-only usage

```sh
go build -o /tmp/nd-ratings-to-bpm .
docker build -t navidrome-rating-to-bpm:local .
```

The default run exports the selected user's Navidrome ratings to BPM using local files only. Get the user ID from that user's page URL in the Navidrome web UI.

```sh
docker run --rm \
  --mount type=bind,src=/srv/navidrome/data,dst=/navidrome,readonly \
  --mount type=bind,src=/srv/music,dst=/music \
  navidrome-rating-to-bpm:local \
  -db /navidrome/navidrome.db \
  -user-id YOUR_NAVIDROME_USER_ID \
  -lib-path /music \
  -dry-run -v
```

Remove `-dry-run` to write tags. `-clear-unrated` removes BPM tags for rating 0; by default those tags are left alone. `-lib-path` overrides the root for relative Navidrome track paths; absolute paths must be accessible at their stored locations.

## Import missing ratings from Lyrion

For each uniquely matched track, an existing Navidrome rating determines the BPM. If the selected user has no rating and Lyrion has a positive integer rating from 1 to 100, the tool converts it to the nearest whole star, rounding half-stars up with a minimum of one star. For example, Lyrion 70 becomes 4 stars and 80 BPM. With neither rating present, BPM is preserved unless you enable `-clear-unrated`.

Preview a rating import from the command line (use your local database paths and library mapping):

```sh
/tmp/nd-ratings-to-bpm -import-lyrion-ratings -dry-run \
  -db /srv/navidrome/data/navidrome.db -user-id YOUR_NAVIDROME_USER_ID \
  -lyrion-db /srv/lyrion/prefs/persist.db -lyrion-root '1=/music' \
  -lib-path /srv/music
```

For a live import, set `NAVIDROME_PASSWORD` for that user, add `-navidrome-url`, and remove `-dry-run`. Ratings alone need no playback player ID. To enable the import in an existing playback sync command, add `-import-lyrion-ratings`.

Before calling Subsonic `setRating`, the tool checks the user's rating again in the live Navidrome database. A simultaneous edit between this check and the API call can still race the import. After the call, the tool reads the stored rating back and uses that value for BPM. An unconfirmed import leaves the tag alone, even with `-clear-unrated`. If tagging fails after the rating is saved, rerunning repairs the tag. Clearing a rating in Navidrome makes the track eligible for import again while Lyrion still has a rating.

## Configure Lyrion imports

Use the Navidrome account whose ratings or playback history you want to update. The SQLite database and server URL **must refer to the same running Navidrome instance**. Both databases are read-only. Navidrome updates go through the Subsonic API.

| Option | Meaning |
| --- | --- |
| `-import-lyrion-ratings` | Fill the selected user's unrated Navidrome tracks from Lyrion |
| `-sync-last-played` | Enable Lyrion → Navidrome timestamp updates |
| `-lyrion-db` | Path to Lyrion's `persist.db` |
| `-lyrion-root ID=/path` | Navidrome library ID and its corresponding root as seen by Lyrion; repeat for additional libraries |
| `-navidrome-url` | Server URL, including any base path, e.g. `https://music.example.com/navidrome` |
| `-navidrome-player-id` | Dedicated sync player with external scrobbling disabled, required for playback sync |
| `NAVIDROME_PASSWORD` | Environment variable containing the selected user's password |
| `-init-sync-player` | Register/discover the dedicated player, print its ID, and exit |

The username is read from the database using `-user-id`. Authentication uses Subsonic's salted password token and a fixed client name, `navidrome-rating-to-bpm-sync`. It does not require player API keys or administrative API credentials. Use HTTPS when connecting over an untrusted network.

### 1. Register the sync player for playback sync

Supply the password in the environment, for example interactively in Bash:

```bash
IFS= read -r -s -p 'Navidrome password: ' NAVIDROME_PASSWORD
export NAVIDROME_PASSWORD
```

```sh
docker run --rm \
  --mount type=bind,src=/srv/navidrome/data,dst=/navidrome,readonly \
  --env NAVIDROME_PASSWORD \
  navidrome-rating-to-bpm:local \
  -db /navidrome/navidrome.db \
  -user-id YOUR_NAVIDROME_USER_ID \
  -navidrome-url https://navidrome.example.com \
  -init-sync-player
```

This makes an authenticated `ping`, which can register the player and update its metadata. It submits no plays and writes no music tags. Copy the printed player ID. In Navidrome's **Players** settings, find that player and **disable external scrobbling** before running sync. Lyrion continues handling Last.fm scrobbles.

The program verifies the player's user, client identity, and disabled scrobbling setting before syncing, confirms the server's returned player cookie, and checks the setting again before every submission. It stops on identity or scrobbling-setting failures. Keep that player configured and do not delete it or change its scrobbling setting while a run is active; the checks and API submission are separate operations.

If initialization returns **Subsonic error 40**, authentication was rejected before player registration. Run with `-v` to see the username selected by `-user-id`; it must match the account whose password is in `NAVIDROME_PASSWORD`. Check that `-db` and `-navidrome-url` refer to the same instance. Re-enter the password using the command above (which preserves spaces and special characters), and pass `--env NAVIDROME_PASSWORD` when using Docker. Supply the actual account password, not a token or a database password hash. The program preserves the environment value exactly rather than trimming it.

If the account and password are correct, inspect Navidrome's server logs for the failed `/rest/ping`: Navidrome can also return error 40 for authentication throttling or server-side password-decryption/database failures. Avoid repeatedly retrying while diagnosing a rejected login. Never include passwords or authenticated request URLs in diagnostic output shared with others.

### 2. Map music roots and mount databases

For example, if library `1` in Navidrome corresponds to `file:///music/Artist/Album/song.flac` in Lyrion, use `-lyrion-root '1=/music'`. This is Lyrion's stored root, not the host's music directory or this program's `-lib-path`. Track matching uses the library ID and relative file path, with URL decoding and case preserved. Missing, ambiguous, and remote entries are skipped. Playback requires a valid past or current timestamp. A rated track can be imported even if it has never been played. Unmapped libraries still get their normal rating export.

You can inspect Navidrome library IDs with:

```sh
sqlite3 -readonly /srv/navidrome/data/navidrome.db 'SELECT id, path FROM library;'
```

Mount each **database directory** read-only, including its existing `-wal` and `-shm` files. Mounting only `navidrome.db` or `persist.db` can hide recent writes. Live WAL reads require readable, available sidecars and compatible SQLite permissions. Do not use an old Navidrome database copy or SQLite's `immutable` option: verification must observe the API's latest writes. Lyrion usually keeps `persist.db` in its persistent/preferences directory, separately from `library.db`; locate it in your deployment.

For example, replace a single-file mount such as `-v /srv/navidrome/data/navidrome.db:/navidrome.db:ro` with:

```sh
--mount type=bind,src=/srv/navidrome/data,dst=/navidrome,readonly
```

Then change the program argument to `-db /navidrome/navidrome.db`. Recreate the sync container with that directory mount; the sidecar files must remain alongside the database at their original names. Do not delete them or copy the main database over the live instance.

If you see **“last-played update not confirmed” with API success**, earlier updates may already have succeeded while the program read an outdated checkpoint. Correct the mount before rerunning. The program will then see those timestamps and skip them. The error includes the timestamp before submission, the requested timestamp, and the observed timestamp; it stops further submissions when API success cannot be confirmed. If the live directory is already correctly mounted, check Navidrome's own log for `Cannot find track for scrobbling` or `Error updating play counts`, since individual failures can still return API success.

### 3. Preview, then enable writes

```sh
docker run --rm \
  --mount type=bind,src=/srv/navidrome/data,dst=/navidrome,readonly \
  --mount type=bind,src=/srv/lyrion/prefs,dst=/lyrion,readonly \
  --mount type=bind,src=/srv/music,dst=/music \
  --env NAVIDROME_PASSWORD \
  navidrome-rating-to-bpm:local \
  -db /navidrome/navidrome.db \
  -user-id YOUR_NAVIDROME_USER_ID \
  -lib-path /music \
  -sync-last-played \
  -lyrion-db /lyrion/persist.db \
  -lyrion-root '1=/music' \
  -navidrome-url https://navidrome.example.com \
  -navidrome-player-id YOUR_SYNC_PLAYER_ID \
  -dry-run -v
```

`-dry-run` reads local databases and reports proposed changes. It performs **no HTTP requests or tag writes**, and does not require the password. Consequently it checks the stored player settings but cannot test server authentication or connectivity. It cannot be combined with `-init-sync-player`.

Remove `-dry-run` to enable both rating exports and playback updates. Navidrome receives one local play at Lyrion's last-played time only when that time is newer. Equal/older timestamps are skipped. This incidentally increases the local play count by one and can add a local history entry; it does not reconstruct every Lyrion play or synchronize total counts. External scrobbling stays disabled for the sync player.

After each submission, the program verifies the timestamp through a fresh database read, even if the API reported success. If a response is lost but the timestamp advanced, it treats the desired state as achieved. It never blindly retries a submission; unresolved errors produce a nonzero exit code. Correct any database-mount problem before rerunning. Rating failures do not block other playback updates, and ordinary per-track playback failures do not block rating exports. Identity/scrobbling failures and unconfirmed API successes stop the run.

Smart playlists use their owner's playback data and refresh when accessed, subject to Navidrome's global or per-playlist refresh delay. After the first real run, check a synced track's last-played value and a representative playlist after that delay.

## Scheduling and verification

Prevent overlapping runs with a **host-side lock** shared by all invocations. Put the Docker command and environment setup in a script, then use a cron entry such as:

```cron
0 3 * * * /usr/bin/flock -n /srv/navidrome-sync/run.lock /srv/navidrome-sync/run.sh
```

Create that directory first and use the same lock when running the script manually. The program does not maintain an additional sync-state database or take a cross-container lock itself.

Logs include separate totals for imports (`ratings_imported`), BPM exports (`ratings_exported`), and playback. The BPM total includes successful no-op tag checks. In dry runs, update totals describe proposed actions. Credentials and authenticated request URLs are not logged.

```sh
go test ./...
go vet ./...
go build -o /tmp/nd-ratings-to-bpm .
```

Tests use temporary SQLite databases and an HTTP test server; they do not contact a live Navidrome, Lyrion, or Last.fm instance.

