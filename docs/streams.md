# Streams

What bifrost watches while a channel plays, and what it does about it.

## The swarm

A channel can open in a second and still stall every minute: the engine downloads slower than the
stream plays, its buffer runs dry, and the TV gives up and reopens. One evening a 1080p channel of
about 800 KB/s got 527–750 KB/s from its swarm, and nothing in bifrost said so.

So while a stream plays, bifrost asks the engine how its swarm is doing every 5 s. It does not open
anything to ask: aceserve redirects `/ace/getstream` to `/ace/r/<infohash>/<session>`, and
`/ace/stat/<infohash>/<session>` answers for that same playback. The engine does not say the
bitrate, so bifrost measures it: the bytes it relayed over the last minute, divided by how far the
engine's live position moved. Wall time would sink with the download exactly when it matters.

Each playing stream in `/api/status` carries a `swarm`:

| Field | What it is |
| :--- | :--- |
| `status` | The engine's state: `dl` while it downloads, `prebuf` while it refills its buffer |
| `peers` | Peers the engine is connected to |
| `download_bytes_per_second`, `upload_bytes_per_second` | The engine's rates (it counts in KiB/s; these are ×1024) |
| `bitrate_bytes_per_second` | The stream's rate, once ten seconds have played |
| `headroom` | Download over bitrate. Below 1 the buffer drains |
| `starving` | The download has been under the bitrate for three samples in a row (15 s) |
| `stalls` | Times the engine left `dl` since the stream started |
| `sampled_at`, `unavailable` | When the engine last answered, and why the last ask failed, if it did |

The page shows it in KB/s next to the channel (`12 peers · 850/820 KB/s`), red below 1, and the
log says when a channel starts and stops starving. The same numbers are pushed per channel slug
under their own job, `acestream_streams`, so the list loop's PUT and this one do not wipe each
other: `acestream_stream_viewers`, `_peers`, `_download_bytes_per_second`,
`_upload_bytes_per_second`, `_bitrate_bytes_per_second`, `_headroom`, `_starving`, `_buffer_seconds`,
`_stalls_total`, `_source_switches_total` and `_remux_restarts_total` (since bifrost started), all
labelled `channel="<slug>"`. A dashboard that filters on
`job="acestream_updater"` has to take in `acestream_streams` too to see them. A channel nobody
watches any more drops out of the group.

## Moving to a better source

A channel's sources do not degrade together. In the same hour the playing source sat at
0.65–0.95x of its bitrate for minutes, and the TV cut out or lost its audio, while another source
of the same channel downloaded twice that. So a stream that keeps starving moves its viewers to a
better source of its channel, under rules meant never to leave them with nothing:

- **Only once it owes enough video.** Every sample adds what the download fell short of the bitrate
  (0.8x for 5 s owes 1 s of video) and takes off what it ran ahead, and a probe starts once the
  stream owes `switch.behind`: about 10 s into a starve at 0.5x, and within minutes on a source that
  flaps between 0.9x and just over 1x. Waiting for a starve to last 30 s missed those: each flap above
  the bitrate restarted the clock, while the TV froze.
- **One probe at a time, on the whole machine, and rarely.** The probe is a second engine session
  for the candidate's content id, next to the one playing. It lasts the open (at most 15 s) plus
  `switch.probe_for`, and the channel waits `switch.cooldown` after it before another. Candidates are
  taken in turn: one never probed first, else the one probed longest ago. The probe asks the engine
  with a `pid` of its own: the engine stops a player's previous download when it starts a new one,
  and without a pid a player is its address, so the first probe stopped the very stream it was
  meant to rescue.
- **Measured, not guessed.** The candidate is polled like the playing source, and its video is
  read and thrown away meanwhile, so the engine serves it as it would a player. Its first sample,
  the engine filling its opening buffer flat out, is left out; the rest still show more what its
  swarm can give than the rate it will settle at, which on a live stream is close to 1x. Its
  headroom is its download over the channel's measured bitrate, or its own if higher (sources of
  one channel can differ: one measured 470 KB/s, another 850), against the playing source's
  average over the last 30 s.
- **Clearly better or nothing.** It is switched to when it keeps up, at `switch.min_headroom` (1.1x)
  or more, and beats the playing source by `switch.margin` (0.2). When no source keeps up, the
  least bad one is taken only by twice that margin: 0.95x is worth leaving 0.5x for, not 0.7x. A
  candidate with fewer than half the playing source's peers needs one margin more. One that
  stalled in its last sample or gave fewer than two usable samples keeps the stream where it is. A
  playing source that recovered meanwhile and keeps up on average is left only for `ladder.step_up_ratio` (1.3x) or more,
  and its margin and a half: a source at 1.0x lost to one at 1.56x. One that only recovered
  between two starves (0.85x on average) does not count as recovered.
- **The playing source is not touched until the new one delivers.** Each source has its own
  clock, PIDs and GOP, and splicing a new one in raw froze the Samsung TV on its first switch. So
  every source runs through its own `ffmpeg -c copy`, which starts at the first keyframe and always
  writes the same PIDs, and a handed-over source is remuxed next to the playing one, which keeps
  playing until the new remux has delivered a timestamp for every track. Then bifrost shifts the
  new run's timestamps and continuity counters to carry on right after the old run's, drops the
  audio from before the new keyframe, and gives a PMT that changed (other codecs or tracks) the
  next version, so the player sees one stream. The picture jumps (another source is at another
  point of the broadcast) but does not stall, and the delay to live does not grow. A remux that never
  delivers within 15 s keeps the old source. Only then is the old session closed, and the new
  source becomes the channel's last good one. The remux costs ~0.6% of a Pi 4 core and ~8 MB per
  stream; without ffmpeg (`FFMPEG=off`, or not found) sources are relayed raw, packet-aligned, and a
  switch may freeze some players.
- **The sound the TV started with.** A Samsung TV playing direct went silent after a switch from a
  source with MP2 audio to one with AAC. With `audio.same_on_switch` a stream moves only to a source
  whose first audio track has the codec and layout ("AAC stereo") of the source it started on; the
  language may differ. A candidate already known to differ is never probed; one whose audio nobody
  has listed yet is listed from the bytes its probe read, once it measures better, and refused if
  it differs. A source with video and no audio track is never switched to (`audio.required`),
  and is tried last when a channel opens. Picking a source on the page skips both checks.
- **One codec from the slate on.** The TV sets its audio decoder on the slate, which is AAC, so an
  MP2 source after it played silent even with no switch. The remux copies the codecs in `audio.copy`
  and re-encodes the rest to `audio.to` (AAC stereo 48 kHz by default, about 8% of one Pi core per
  playing channel); a source whose audio is not known yet is re-encoded. `same_on_switch` then
  compares what the TV gets, not what the source sends.
- **A probe that fails changes nothing.** One that never opens, sends no video, ends, or is not
  better is closed, and the reason is logged and kept in the stream's `last_probe`.

The log says each step: `probing <id>` with the playing source's numbers, `[swarm] … probe <id>:
1.85x, 24 peers over 3 samples; playing <id>: 0.71x`, and then `switched <old> -> <new>, headroom
0.71x -> 1.85x` or `kept <id>: probe <id> not clearly better…`. The page leaves switches out,
since a viewer only sees the picture jump; the log and the metrics above carry them to Grafana.
Each playing stream in `/api/status` carries:

| Field | What it is |
| :--- | :--- |
| `source` | The content id playing now |
| `probing`, `probing_source` | Whether another source is being measured, and which |
| `switches` | Times this stream moved to another source |
| `last_switch` | When, from and to which source, why, and the headroom before and after |
| `last_probe` | The last probe: when, which source, `switched` or `kept`, why, and both readings |

### Stepping down to a lower version

A channel's 720p and 1080p versions are separate entries with the same guide id. When a channel
starves and none of its own sources is clearly better, its lower versions' sources (closest first)
are probed the same way, and the stream steps down to one that keeps up: same broadcast, fewer pixels,
no stalls. After `ladder.step_up_after` (5m) stable there, its own sources are probed again and it
steps back up only to one measuring `ladder.step_up_ratio` (1.3x) or more, so it does not bounce. Jellyfin shows the TV a short message on each
step ("Switched to 720p: the 1080p source was too slow", "Back to 1080p"): one call to its sessions
API, nothing in the video path. Never across channels: only names that differ in the resolution (`ladder.same_name`), by the
`names.resolution` pattern.

### Picking a source by hand

Sources of one channel can carry different audio. On the page, a playing channel with several
sources shows its count as a button: it opens the channel's sources, best first by what was last
seen of each, with a Play button each, and the state line offers "Switch to best". Either moves
everyone watching it, through the same remuxed handover; a source that does not start leaves the
stream where it was.

## What is on air

One evening every source of the list died at once, and bifrost spent some 30 s on each to find out.
The engine knows better: its catalogue (`/search`) lists every live broadcast with an availability
(0.75 to 1), and leaves dead ones out. So every `catalogue.refresh` (5m) bifrost reads it, and
ranks a channel's sources by it when it opens and when it picks one to probe: live ones first, the
most available first, then those it cannot tell, and those the catalogue leaves out last, with the
ones that failed lately, even the source that last played: a broadcast the engine no longer lists
has ended. Never dropped: the catalogue can be wrong. Otherwise the existing rules decide (the last
good source first, a looping one after the rest, a failed or silent one last), the catalogue orders
sources within each of them, and a probe skips an off-air source while another is left.

The catalogue names broadcasts by infohash, bifrost knows content ids. The engine translates one in
1-3 s (`get_content_id`), and the answer never changes, so bifrost asks in the background, one a
second, broadcasts named like one of its channels first, and keeps the answers in
`STATE_DIR/infohashes.json`. An infohash the engine says it cannot translate waits 30 minutes; three
requests in a row that fail on the way rest it for 30 minutes. A source whose content
id is known and absent from the read is off air; one never translated counts as off air only once
every broadcast of the read is translated. Until then, and whenever the catalogue cannot be read
(or `catalogue.enabled` is false), nothing is known and the order is the one above without it.

The page shows a live source's availability (`92%`) and dims one off air ("No broadcast"); the API
carries `availability` and `live` per source. A change to `catalogue` applies at the next read.

## Sources that fail to open

A list carries dead sources next to working ones, and the picker showed them as a striped "Failed"
row beside the source that plays. So a source that fails to open (no video within its wait, an
engine error, a pick or a probe that never starts, a check that gets nothing) is hidden: an open
does not try it, a probe passes over it, "Check sources" skips it, and `/api/channels` leaves it out
of `ids` and `sources` and counts it in `hidden`. The picker says how many ("2 hidden sources") in
small muted text. A probe that opens and is kept only because the playing source is better is not
a failure.

Hiding is not the blocklist: nothing is removed, and a hidden source comes back by itself.

- **Retested in the background.** Every `sources.retest_hidden_every` (10m) bifrost asks the
  BitTorrent trackers of each hidden source whether anyone seeds it, and opens only those someone
  does. That covers every hidden source, even those of a channel whose every source is hidden, those
  the catalogue cannot tell about before those it leaves out, the one tried longest ago first.
  - **Its swarm**: the content id's transport file, fetched once from AceStream's `gettorrent`
    mirrors (`s1`-`s3.torrentstream.info`, `.net`, `.org`) and kept in `STATE_DIR/content-ids.json`
    since it never changes, names the infohash and the trackers. The protocol is as documented by
    [aceclient](https://github.com/donmerendolo/aceclient).
  - **The scrape**: a UDP tracker scrape (BEP 15, 5 s per tracker) of the first 3 `udp://` trackers
    of each source that answer, all hidden sources of a tracker in one request. Only seeders count:
    dead sources still show many leechers. `http://` trackers are not asked.
  - **Seeders on a tracker**: it is opened briefly the way "Check sources" does, with a pid of its
    own, one at a time, never next to a probe, a pick, a check or a channel still looking for its
    first video, and cut short the moment one starts. Video shows it again with its picture and
    facts; no video keeps it hidden. Cut short, it is left for the next pass. Without ffmpeg there is
    no such open, and nothing comes back this way.
  - **No seeders on any tracker that answered**: stays hidden, and its last try moves. The engine is
    not touched.
  - **No tracker answered, no server knows the id, or a request failed**: left as it is. An id no
    server knows is asked about again after 6 hours. A pass where no tracker answers, or failing
    `gettorrent` mirrors (or a 429/503 with `Retry-After`), hold those requests back 10 minutes and
    twice as long after each failure in a row up to 2 hours, or as long as asked (up to a day).

  Nothing comes back without giving video. `0s` turns it off, leaving only the catalogue and
  `hide_failed_for` to bring a source back.
- **Listed live.** The engine's catalogue listing it live shows it at once.
- **At most `sources.hide_failed_for`** (24h) from the first of its failures in a row, however often a
  retest failed since; then an open tries it again, last, and a new failure hides it again. Playing
  or being probed shows it too.

It is kept in `STATE_DIR/sources.json` with the rest of what was seen of each source, so a restart
does not bring it back. A channel whose every source is hidden still opens: it tries them all, by
the usual order, and the picker shows them, each with a grey crossed-out eye and `hidden: true` in
`/api/channels`. While the slate plays, each new look ranks the sources
again, so one that failed on the last look gives way to those it hid. `hide_failed_for: 0s` turns
hiding off: a failed source is then only tried last for `sources.failed_last_for`, as before.

## While nothing delivers

With ffmpeg available (and `slate` not `false`) a channel does not answer with an error. The viewer is
sent a 24 s looping slate at once, so the player starts without waiting: a loading slate ("Tuning in…")
while the sources are first tried, then the off-air slate ("Waiting for the broadcast") after 30 s with
no video, or sooner if every source has already failed. The 30 s do not wait for the search: a channel
with many dead sources can take minutes to try them all, and the loading slate that long reads as a
hung TV. bifrost keeps trying the sources every 30 s while anyone watches. The first one to
deliver video is remuxed next to the slate and takes over through the same handover as a switch, so
the stream never restarts. Both slates are embedded MPEG-TS played at their own pace, at no CPU cost;
see [internal/slate/render/README.md](../internal/slate/render/README.md) to rebuild them.

## Keeping a lead

A source that keeps up on average still leaves holes: its swarm starves for a few seconds every few
minutes, and every 30–60 s the engine goes back 1–6 s to send video again, which bifrost drops so the
TV does not see it twice, and nothing new comes while it resends. Relayed as it came, the TV played
right at the live edge and showed every hole as a stutter.

A channel opens exactly as before: the first video goes out the moment it exists. What changes is what
comes faster than live. The engine sends a burst when a stream opens, another when it catches up after
a starve, and a switched-to source can be ahead; bifrost keeps that video as a lead, up to `buffer`
(15 s), and sends it at the pace of the video's own clock (its PCR), 1x. A hole then drains the lead
instead of the picture. Past `buffer`, the oldest goes out early; with no lead left, video goes out as
it arrives, and no wait is ever added to rebuild one.

bifrost holds the lead rather than passing the burst on: pushed as fast as the socket takes it, it
would land in Jellyfin and the TV, whose players may jump to the live edge of what they have (an HLS
player starts a few segments from the end) and throw it away.

- **The start is not held back.** The first 2 s of a source's opening go out at once, as the slate's
  lead does, so the player has a whole GOP to start on; only the rest of the burst is paced.
- **The lead is only what the swarm gives.** A swarm that sends at exactly 1x builds none: at 1.05x
  it grows by 0.05 s each second, 15 s in five minutes. Most of it comes from bursts.
- **Switches happen at the live edge.** A switch or a remux restart joins the held video where it
  ends; the viewers reach it when the lead has played.
- **Every viewer has the same lead.** A second viewer joins what is being sent to the first.
- **Nothing held is lost.** When the playing source ends, what is held is sent at once.
- **Memory, not CPU.** The lead is shared by every viewer of the channel: 11 MB for 15 s at 6 Mbit/s,
  75 MB at 40 Mbit/s. A channel never holds more than `machine`'s viewer backlog (96 MB on small) and
  lets the oldest go early past it, and a buffer that would not fit at 40 Mbit/s is refused (over 20 s
  on small). The cost is reading each packet's clock: no ffmpeg of its own.
- **Needs the slate** (`slate: true` and ffmpeg). `0s` relays the video as it comes. A change applies
  to channels opened after it.

Each playing stream in `/api/status` carries `buffer_s`, the lead its viewers have now: it rises on a
burst and dips on a hole. The metric is `acestream_stream_buffer_seconds`.

## Streams nobody watches

Jellyfin can lose track of a session and keep pulling a channel with nobody in front of it: a TV
cut off mid-stream (a bifrost restart) reopens the channel, and its later "stopped" is applied to the
old session, so the engine goes on downloading a stream for nobody. Once a minute, while a stream is
open, bifrost asks Jellyfin which channels its sessions play. A stream whose every viewer is Jellyfin
(by User-Agent) and that no session has played for `orphan_after` in a row is let go, with a
`[proxy] … closed: no Jellyfin session has played it` line. It never closes on doubt: not while a
viewer that is not Jellyfin is on it, and not while Jellyfin cannot be asked. The `[proxy] …
requested` line names who opened a stream, `Jellyfin` or `direct: <User-Agent>`.

The 15 minutes are well past the five or six Jellyfin itself takes to notice a TV switched off
without a stop. A Jellyfin recording has no playing session either, so set it higher, or `0`, if
recordings are made from these channels.
