# Architecture

## Data flow

Bargeboard runs one Collector. Live timing and static replay use the same F1
session engine. OpenF1 and Jolpica produce post-session records independently.
The `otlp` receiver also accepts traces, metrics and logs from local clients.

```mermaid
flowchart LR
  Live[f1livetiming] --> Engine[internal/f1engine]
  Replay[f1static] --> Engine
  Engine --> Batch[Collector pipelines: batch]
  OpenF1[openf1] -->|logs| Batch
  Jolpica[jolpica] -->|metrics and logs| Batch
  OTLP[otlp] --> Batch
  Batch --> Desktop[desktop exporter]
  Desktop --> Store["duckdb extension: 127.0.0.1:8000 and ./bargeboard.duckdb"]
  Store <--> Browser[Browser UI]
  Store <--> CLI[odv CLI]
```

## Code map

| Responsibility | Entry points |
| --- | --- |
| Start the executable and register Collector components | [`main.go`](../main.go), [`components.go`](../components.go) |
| List sessions, run replay and install the query guide | [`internal/cli/`](../internal/cli/) |
| Discover completed archive sessions | [`internal/f1index/`](../internal/f1index/) |
| Read the archive token and authenticate requests | [`internal/archiveauth/`](../internal/archiveauth/) |
| Normalize updates, reduce session state and project OTLP | [`internal/f1engine/`](../internal/f1engine/) |
| Validate shared identities and derive trace and span IDs | [`internal/f1id/`](../internal/f1id/) |
| Fetch circuit geometry and match event coordinates | [`internal/circuitmap/`](../internal/circuitmap/) |
| Connect to SignalR and supervise live input | [`receiver/f1livetimingreceiver/`](../receiver/f1livetimingreceiver/) |
| Download topic files and merge them in replay order | [`receiver/f1staticreceiver/`](../receiver/f1staticreceiver/) |
| Observe Race and Sprint result snapshots | [`receiver/openf1receiver/`](../receiver/openf1receiver/) |
| Read published classifications and standings | [`receiver/jolpicareceiver/`](../receiver/jolpicareceiver/) |
| Inspect traces, metric points and exemplars | [`skills/bargeboard/`](../skills/bargeboard/) |

## Unified F1 engine

`internal/f1engine` takes a previous state, a normalized batch and explicit
observation and tick times. Its pure reducers return the next state and effects
describing spans, metric points and logs. Projection turns those effects into
the Collector's in-memory telemetry types (`pdata`).
The receivers own I/O, clocks, cancellation and calls to downstream consumers.

Feed batches represent individual updates. Subscription snapshots carry the
requested and present topics so the reducer can distinguish a missing topic
from an empty value. A snapshot establishes current state. It cannot establish
the time of a transition that the receiver missed.

### Input boundaries

Normalization checks the batch shape, raw UTF-8 and JSON syntax before
reduction. Compressed `.z` topics carry standard base64 around raw DEFLATE.
The encoded limit is 64 KiB and the inflated limit is 1 MiB. Normalization
removes the suffix and keeps the JSON bytes, including string escapes.

A syntactically valid JSON string can contain an unpaired surrogate. Parsers
check the original scalar tokens before using a field for identity, routing
or display. They do not replace malformed text with a replacement character.
The field owner decides which dependent values are unavailable. A bad optional
field need not discard an independently valid observation. An invalid wire
batch fails as a unit.

### Session identity

`SessionInfo` supplies season, meeting key, canonical session type and session
name. The source session key routes updates but does not identify a trace.
A route correction for the same identity and schedule keeps existing IDs.
Replacing the session starts a new generation of state.

Classification uses meeting and session descriptors rather than path strings.
Practice, qualifying, sprint qualifying, Sprint, Race and pre-season testing
have distinct rules. `Sprint Qualifying` in 2021 names a race-like session.
Later sprint qualifying and Sprint Shootout have qualifying phases. Testing
uses season-specific practice or day names. The
[descriptor fixtures](../internal/f1engine/testdata/session_info/SOURCES.md)
identify the observed naming eras and the 2020 unnumbered practice exception.

`DriverList` freezes the roster on the first coherent, nonempty authoritative
snapshot after identity resolves. It accepts at most 32 drivers. A canonical
driver key is a positive decimal number. If `RacingNumber` is present it
matches the key. `Tla` has one to four uppercase ASCII letters.
Sparse updates alone cannot establish a complete roster.

A disconnect suspends dependent projections. The same session retains its
frozen roster and needs an agreeing snapshot to resume. A late join can open
a driver root on the first subsequent supported racing fact. It does not
backdate that root to the scheduled start.

### Static archive order

`SessionInfo.json` and `DriverList.json` establish the replay identity and
roster. Topic stream lines start with `HH:MM:SS.mmm`. `Position.z` and
`CarData.z` carry compressed JSON. A UTC value in `Heartbeat`, or in the
`SessionData` status series, anchors the relative offsets. Without a historical
anchor replay fails rather than substituting the process clock.

The receiver downloads topic files before replay and keeps one pending record
per stream in a heap. Within a topic, file order wins even if the offset goes
backwards. Each effective offset is the greatest offset seen in that stream
so far. Across streams, the lowest effective offset wins. Ties follow the
[topic list](../receiver/f1staticreceiver/materialize.go) in declaration order.
This merge order is reproducible. Separate files cannot establish the original
cross-topic callback order.

Each bootstrap file is limited to 4 MiB and each topic stream to 64 MiB.
A 404 for an optional stream means it is absent. A 403 is also accepted
for the optional team-radio stream. Authentication failures on required
files stop replay.

The original offset determines publication time. The nondecreasing effective
offset determines observation order. Replay applies every batch at a given
offset before the virtual one-second tick at that time. `pace` changes the
wait between batches without changing the recorded timeline.

## OTLP signal model

### Traces

Each driver has a trace for the session. Spans nest as follows:

```text
driver.session
  qualifying.phase (qualifying and sprint qualifying only)
    stint
      lap
        sector
```

Outside qualifying, the stint is a child of the driver root. `SessionPart`
selects `q1` through `q3` or `sq1` through `sq3`. An unresolved part blocks
phase-scoped export. Stint ordinals are one-based and sectors are 1 through 3.
A position change records the observed change in order, not its cause.

A stint ends at a pit-separated lap boundary. The in-lap belongs to the old
stint and the out-lap to the new one. Pit entry, stop and exit times remain
events. Position samples supply event coordinates only when a synchronized
sample exists at or before the event and is no more than one second old.

`Finished` stops competition but leaves roots open for trailing timing data.
At `Finalised`, Race and Sprint have a five-minute grace period. `Ends`,
session replacement or shutdown can close roots earlier. A missing race
outcome leaves status unset rather than implying a successful finish.

The `bargeboard.otlp.id/v1` scheme hashes named UTF-8 parts with SHA-256.
Each part starts with its four-byte big-endian byte length. Integers use
decimal digits without leading zeros. The trace key includes a trace marker,
logical session identity and driver number. The first 16 digest bytes form
the TraceID. Span keys use a span marker and the following parts. Their first
eight digest bytes form the SpanID.

| Span | Parts after the driver number |
| --- | --- |
| `driver.session` | Root marker |
| `qualifying.phase` | Qualifying phase |
| `stint` | Phase or `none`, stint ordinal |
| `lap` | Phase or `none`, lap number |
| `sector` | Phase or `none`, lap number, sector number |

Live and replay therefore derive the same IDs for the same driver and racing
fact. A collision suppresses the affected subtree. Events can carry pit
entry and exit, lap-time changes, personal bests and driver notices.
When an eligible event has coordinates, MultiViewer geometry can add
`f1.circuit.corner.*` and `f1.circuit.marshal_sector` to the event.

### Metrics

`CarData.z` supplies timestamped `Entries` with per-car `Channels`. The
adapter selects the latest valid reading per driver and channel at or before
each whole UTC second. It skips readings older than one second and pools the
remaining readings into 10-second field windows. It excludes invalid values
rather than clamping them.
Channels `2`, `0`, `3` and `4` supply speed, RPM, gear and throttle.
Throttle is a percentage at input and a fraction in OTLP. Channel `45`
supplies DRS state when present.

| Metric | OTLP point | Population |
| --- | --- | --- |
| `f1.field.speed` | Delta ExponentialHistogram, scale 4 | Field speed in km/h |
| `f1.field.engine_speed` | Delta ExponentialHistogram, scale 4 | Engine speed in revolutions per minute |
| `f1.field.gear` | Delta explicit histogram | Neutral and gears 1 to 8 |
| `f1.field.throttle` | Delta explicit histogram | Throttle fraction from 0 to 1 |

The speed and engine speed histograms retain sparse exemplars for the lowest
and highest readings. Equal extremes need only one exemplar. The exemplar
carries driver context and links to the lap, or the driver root if no lap
is resolved. Those attributes do not create driver-specific field series.
Late readings do not reopen finalized windows.

Other points describe timing gaps, lap and sector duration, pit duration,
session clock, lap count, cars running and weather. Session Gauges describe
known state. Missing data is not a measured zero. Weather and clock state
can expire between source updates.

Field histogram labels exclude driver, lap, stint and trace IDs. Per-driver
timing uses the bounded roster. Classification and standings Gauges identify
the driver or constructor in the result table. Lap numbers, stint ordinals,
event IDs and trace IDs never split metric series. Receiver connection and
outage metrics are separate from racing metrics.

### Logs

Race control contributes indexed messages and team radio contributes clip
metadata. Session, track
and rainfall transitions can also produce logs. Source time and observation
time have separate OTLP fields. High-frequency position and car samples do
not produce a log per sample.

A `f1.team_radio.available` log has no trace link unless the driver's active or
exported session root covers the log timestamp (capture time, or publication
time if capture time is unavailable). Within that root, the log links to the
active or exported lap span covering that time and includes `f1.lap.number`.
If no lap covers it, the log links to the root.

Static replay can transcribe clips before delivering the log batch. It checks
the disk cache by session path and clip path before downloading audio or
starting a local server. A cache miss downloads at most 8 MiB from the
archive. Only the archive receives the F1 token. Replay sends the audio and
prompt to the transcription server and accepts a response of at most 1 MiB.
A nonempty result adds a `f1.team_radio.transcript` log in the same scope.
Its body is the trimmed text. It copies both timestamps, clip and driver
attributes (including `f1.team_radio.path` and `f1.team_radio.index`), and
any lap number and trace link from the availability log.
A failed clip leaves the availability log intact. Replay warns once per
session and continues with later clips.

OpenF1 reports the current Race or Sprint result without a publication time
or revision number. A first observation emits `f1.driver.result.observed`.
A changed result emits `f1.driver.result.revised`. Observation time does not
establish when a retirement or disqualification occurred.

Jolpica supplies official FIA classification logs (`f1.classification.fia`)
and classification and championship Gauges. These use Collector observation
time. A result log can link to a driver root without rewriting timing spans.

## Storage and viewer boundary

Bargeboard embeds `otel-desktop-viewer v0.8.1`. The `desktop` exporter sends
batched OTLP to the store owned by the `duckdb` extension. The extension
serves the browser UI and `odv` at `127.0.0.1:8000`. Its database defaults to
`./bargeboard.duckdb` relative to the working directory. `db_max_size: "0"`
disables automatic pruning.

Only Bargeboard's source clients handle F1 credentials. The viewer stores F1
telemetry through the same OTLP interface as records from other clients.

## Synthetic test fixtures

Fixture directories record source references and observations in
`testdata/**/SOURCES.md`. Tests use independently authored synthetic records
to exercise those rules. Public CI uses invented credentials and local HTTP
and WebSocket servers. It never calls live F1, OpenF1, Jolpica or MultiViewer.
