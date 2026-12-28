# Configuration

Two places: the environment for what bifrost connects to and where it keeps things, and a YAML file
for how it behaves (see [Behaviour](#behaviour)), which is reread while it runs.

| Variable | Default | What it is |
| :--- | :--- | :--- |
| `CONFIG_FILE` | `/config/bifrost.yml` | The behaviour file. Missing, the defaults apply |
| `SOURCE_URLS` | required | The channel list: comma-separated routes to it, the first that answers wins. Several lists as JSON, see below |
| `ACESERVE_BASE_URL` | `http://aceserve:6878` | The engine's HTTP API |
| `CHANNEL_BASE_URL` | `http://bifrost:6879/channel/` | How Jellyfin reaches this proxy; written into the M3U |
| `GUIDE_SOURCE_URL` | empty (no guide) | Full XMLTV guides, comma-separated (plain or `.gz`), cut down together into one `guide.xml`. A channel takes its programmes from the first guide that has its id |
| `JELLYFIN_URL`, `JELLYFIN_API_KEY` | required | To run Refresh Guide |
| `PUSHGATEWAY_URL` | empty | Where the `acestream_*` metrics go |
| `OUTPUT_FILE` | `/data/channels_ace.m3u` | Jellyfin's playlist; `guide.xml` is written next to it |
| `STATE_DIR` | `/state` | Run counters, the cached full guide, `sources.json` (what was last seen of each source, so a restart still tries a lately failed one last and keeps a source that failed to open hidden; a week unseen is dropped), `remembered.json` (every channel and source the list has carried, see [Rules](rules.md#the-list-drops-what-still-plays)), and `invites.json` (who invited each viewer, which Cloudflare cannot tell) and `join-links.json` (invite links not used yet, by hash), `blocked.json` (sources taken out of a channel from the page), `infohashes.json` (the engine's catalogue ids translated to content ids, see [Streams](streams.md#what-is-on-air)), `content-ids.json` (each content id's infohash and trackers, for retesting hidden sources, see [Streams](streams.md#sources-that-fail-to-open)) and `thumbs/` (each source's latest thumbnail, a week unseen is deleted) |
| `BIFROST_NAME` | the hostname | The machine's name, shown on the status page |
| `FFMPEG` | `ffmpeg` | The ffmpeg that remuxes every source so a switch keeps one clock (the image ships a minimal one); `off` relays sources raw |
| `ACCESS_TEAM_DOMAIN` | empty (sharing off) | The Cloudflare Access team in front of bifrost, `<team>.cloudflareaccess.com`. See [Sharing](sharing.md) |
| `ACCESS_AUD` | empty (sharing off) | This bifrost's Access app's tag: Access app → Overview → Application Audience (AUD) Tag. Tokens for any other app are refused |
| `ACCESS_JOIN_AUD` | empty (no invite links) | The AUD tag of a second Access app on `<domain>/join/*` that lets anyone sign in. See [Invite links](sharing.md#invite-links) |
| `CLOUDFLARE_ACCOUNT_ID`, `CLOUDFLARE_API_TOKEN` | empty (sharing off) | The account that holds the Access app, and an account-owned token with only Access: Apps Read, Access: Policies Read and Access: Groups Edit |
| `BIFROST_ADMINS` | empty (nobody) | Comma-separated emails that may change who has access from the page. They can also make members admins from the Share dialog (kept in `STATE_DIR/admins.json`); the ones listed here cannot be changed from the page |

## Behaviour

`CONFIG_FILE` holds how bifrost behaves: how long it waits, when it switches sources, how it reads
channel names. [bifrost.example.yml](bifrost.example.yml) lists every key with its default and what it
does; a file needs only the keys it changes. Durations are Go durations (`45s`, `3m`, `72h`).

It is reread every 5 s, and an edit applies without a restart, which would cut every playing stream.
Playing streams keep playing; a new value applies at the next decision: the next probe, the next
open, the next list read (a changed name rule regroups the channels then). `machine` applies to the
next viewer and the next check, never to one in flight, and `switch.starving_below` and `buffer` to
channels opened after the edit.

An edit that does not parse (an unknown key, a duration without its unit, a pattern that does not
compile or a resolution pattern without exactly one group) is not applied: the config in force stays,
the log says why, and `/api/status` shows it as `config.error` until the file is fixed. At start, such
a file stops bifrost. `config.loaded_at` is when the file was last applied, absent while the
defaults apply.

Jellyfin's tuner points at `/data/channels_ace.m3u` and its XMLTV provider at `/data/guide.xml`
(as Jellyfin sees those paths).

## Several lists

`SOURCE_URLS` takes a JSON array for more than one list, each with optional backup routes to the
same list. It can also be the path of a file holding that array (it starts with `/`), reread on
every pass so an edit applies without a restart:

Lines starting with `//` are skipped, so a list can be kept in the file switched off, ready to
come back with one edit and no restart.

```json
[
  {"url": "http://kubo:8080/ipns/<key>/list.m3u", "backup": ["https://ipfs.io/ipns/<key>/list.m3u"]},
  {"url": "http://lists.local/other.m3u"}
]
```

Their sources add up: a channel gets the sources every list has for it, the first list's first. A
later list's entry joins a channel by its name, or by the same guide id and resolution when it names
it otherwise; a content id in two lists counts once. Tags (logo, guide id, group) come from the list
that brought the channel. A list none of whose routes answers is read from its last copy in
`STATE_DIR/lists`, so it drops nothing.

## HTTP

| Route | What it answers |
| :--- | :--- |
| `GET /` | The status page: every channel with its state (playing, last open played, left early, failed, not opened yet) and its sources first, then an Activity tab with what is playing, recent opens, and the list and guide. Reads the two API routes below every 10 s |
| `GET /c/<link>` | The status page with that channel's sources open, so each channel has a link of its own. `<link>` is the channel's `link` in `/api/channels`, the first 8 hex characters of the sha256 of its slug: stable while the channel keeps its name, and the name stays out of the address. 404 for a link the catalog does not hold, once the first list read after a start has filled it; no path of one segment, nor any other under `/c/`, reaches the proxy |
| `GET /channel/<slug>` | The channel's stream, from the first source that produces video |
| `GET /ace/getstream?id=<id>` | One source, as the engine would serve it (shared the same way) |
| `GET /api/channels` | Every channel with its link, group, logo, tvg-id and sources (the one that last played first), what is playing on it now, its last open since bifrost started, and what it airs now and next by the guide. `sources` lists them in the playlist's order with what was last seen of each: height and audio from the remux, headroom and peers, when, and whether it played, was probed or failed, and when its thumbnail was cut, and `availability` while the engine's catalogue lists it live (absent otherwise, see [Streams](streams.md#what-is-on-air)). `n` is a source's place in the channel's playlist. A source that failed to open lately is left out of `ids` and `sources` and counted in `hidden`, unless every source of the channel is (see [Streams](streams.md#sources-that-fail-to-open)). `blocked` lists the sources taken out from the page the same way |
| `POST /api/channels/<slug>/source` | `{"id": "<content id>"}`: moves a playing channel to another of its own sources, as a switch does. One switch at a time on the machine; the automatic switch then waits its cooldown. 404 for an id of another channel, 409 when it is not playing or another switch runs, 502 when the source did not start (the stream stays where it was) |
| `POST`, `DELETE /api/channels/<slug>/blocked/<id>` | Takes a source out of that channel (it disappears from `/api/channels`, the proxy and the resolution ladder) or puts it back, kept in `STATE_DIR/blocked.json`. Per channel: the id stays in any other channel that lists it. 409 for the source playing now or the channel's last one |
| `GET /api/thumbs/<id>` | A 640-wide JPEG of the source, cut from a keyframe of its own bytes once it has played 20 s, again every 2 minutes while it plays (the Activity tab shows it), one at a time; 404 until it has played or been checked |
| `POST /api/channels/<slug>/survey` | Opens the channel's sources not seen in the last 5 minutes, except the one playing and hidden ones, one after another for up to 10 s each, for their thumbnail, height, audio and peers. Answers `{"checking": n}` at once; `/api/channels` shows its progress as `survey`. 409 while that channel is being checked or the machine checks as many channels as `machine` allows |
| `GET /api/status` | The behaviour file in force (`config`: `file`, `loaded_at`, `error`), the last read of the engine's catalogue (`catalogue`: `read_at`, `error`, `broadcasts`, `translated`), the last list read and change, the last Jellyfin refresh, what is playing (channel, source, viewers, since, seconds until the engine's first video, the programme on air and the next one, from guide.xml, its `swarm`, the `availability` and `live` of its source, the lead it keeps against the swarm's holes (`buffer_s`, see [Streams](streams.md#keeping-a-lead)), and whether it is probing another source, how often it switched and its last switch and probe, see below), the last 20 opens with their outcome, and how Jellyfin is playing each live channel (which user on which device and client, copy or transcode, with Jellyfin's reasons, and its speed against live: ffmpeg's frame rate over the channel's, below 1 it stalls), asked from its /Sessions on each request |
| `GET /api/access` | Whether sharing is on, and who is looking (`me`, `admin`). For an admin, also the link to send and the lists of people the Access app lets in, each with its members and whether bifrost may edit it |
| `POST`, `DELETE /api/access/members` | Add addresses to a list (`{"group", "emails"}`) or take one off (`{"group", "email"}`). Admins only; answers what `GET /api/access` does |
| `POST`, `DELETE /api/access/links` | Make an invite link for a list (`{"group", "hours"}`, with `hours` 1, 24 or 168, the default; answers it once as `created`, with when it `expires`) or take one back (`{"id"}`). Admins only |
| `GET /join/<token>` | Adds whoever opens an invite link to its list, once, and sends them to the page |
| `GET /healthz` | 200 once a list has been read |

None of them opens a channel: `/api/status` and `/api/channels` only report what bifrost already
knows from the list and from the streams passing through it. A player that goes to the engine
directly (and so skips the shared connection) can take a channel's current source from
`/api/channels`.

## Metrics

Pushed to `PUSHGATEWAY_URL` with PUT, so a series that disappears is removed. Two jobs, so the two
PUTs do not wipe each other:

- `acestream_updater`, per list pass: `acestream_run_total`, `acestream_updates_with_changes_total`,
  `acestream_updates_no_changes_total`, `acestream_update_errors_total`, `acestream_last_run_timestamp`,
  `acestream_unique_channels`, `acestream_jellyfin_refresh_http_code`,
  `acestream_jellyfin_last_refresh_timestamp` and `acestream_source_http_code{url}`. They keep the
  names of the service this replaced, so existing dashboards and alerts keep working.
- `acestream_streams`, every 5 s for the playing channels, labelled `channel="<slug>"`:
  `acestream_stream_viewers`, `_peers`, `_download_bytes_per_second`, `_upload_bytes_per_second`,
  `_bitrate_bytes_per_second`, `_headroom`, `_starving`, `_buffer_seconds`, and the counters `_stalls_total`,
  `_source_switches_total` and `_remux_restarts_total`. See [Streams](streams.md#the-swarm).
