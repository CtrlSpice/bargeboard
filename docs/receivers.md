# Receivers

The shipped [configuration](../config.yaml) enables `f1livetiming` and `otlp`.
For a finished session, use `f1static` in place of `f1livetiming`. OpenF1 and
Jolpica can add results independently. See the
[companion configuration](../README.md#replay-with-companion-receivers) for pipeline lists.

## f1livetiming

The live receiver reads a local F1 TV `subscriptionToken` from `auth.token_file`.
With `auth.optional_token: true` in the shipped configuration, a missing file
leaves input inactive. An existing invalid file still fails startup.
See [token setup](../README.md#f1-tv-token) for the path and permissions.

Setup starts with an unauthenticated OPTIONS request for an `AWSALBCORS`
affinity cookie. A nonempty cookie can satisfy preflight even on HTTP 405.
The receiver then negotiates, upgrades to WebSocket, completes the SignalR
handshake and writes Subscribe. Negotiation and stream endpoints share an
authority and use HTTPS and WSS outside loopback.

Initial setup errors fail startup immediately. After startup:

- A keepalive follows 15 seconds of outbound inactivity. A 30-second server
  wait without a complete accepted record or initial subscription completion
  triggers reconnect. Pings cannot complete a subscription. Neither budget
  includes time spent processing locally.
- Network failures and HTTP 408, 429, 500, 502, 503 and 504 retry. An upgrade
  404 starts fresh negotiation. A negotiation 404 stops input.
- Backoff starts at one second and doubles to 30 seconds with no attempt
  limit. A valid `Retry-After` can extend the wait. Ctrl-C cancels it.
- Invalid source data, redirects, unexpected statuses and a server close that
  forbids reconnect stop input. The Collector can still serve other pipelines.
  For a 401 or 403, check which stage failed before replacing the token.
  Preflight does not test credentials.

### Live smoke check

1. Set up the token file and choose a short window during a live session.
   Keep `localhost:4317`, `localhost:4318`, `127.0.0.1:8000` and
   `127.0.0.1:8888` free. If you change the OTLP ports, update the matching
   `extensions.duckdb.otlp_grpc_port` and `otlp_http_port`.
2. From the repo root, run `make validate` and then `make run` in the
   foreground. For a custom file, pass `CONFIG=path/to/config.yaml` to both. Validation checks the
   configuration shape, not token readability or upstream access.
3. Watch stderr for `First Live Timing updates observed with validated subscription`.
   This confirms an accepted subscription and a normalized update on the same
   connection. A ping or empty snapshot alone does not count.
4. Read the operational metrics from a second terminal:

   ```sh
   curl --fail --silent --show-error --max-time 5 http://127.0.0.1:8888/metrics
   ```

5. Press Ctrl-C. Wait for the input summary and Collector exit. Record the
   last stage reached, any later failure and any unresolved outage. Keep tokens,
   cookies and source records private.

### Operational metrics

The `otelcol_f1livetiming_` prefix identifies input measurements:

| Suffix | Meaning |
| --- | --- |
| `connection_active` | Setup reached the Subscribe write |
| `subscription_active` | The current subscription completion and snapshot passed normalization |
| `normalized_updates` | Total accepted envelopes, including subscription snapshots |
| `last_update_age` | Seconds since local acceptance of a nonempty batch, absent before the first |

Counters survive reconnects. Use the recovery notice to confirm new input on
the new connection. Waiting, unresolved outages and stopped input produce
status notices every 30 seconds. Waiting alone does not start an outage.
The final summary includes attempts, outage duration, recoveries, updates and
consumer failures. These observations measure input, not downstream export.
`service.telemetry.metrics.level: none` disables metrics but keeps notices.

## f1static

Enable `f1static` for one archive replay per Collector run. Set `session_path`
to an explicit archive path, or use `session: latest` or `year/meeting/session`
to select a completed session from the season index. `2025/last/race` selects
the last completed Race of 2025.

`bargeboard sessions` and `bargeboard replay` send a Bearer token to the
configured archive endpoint for `Index.json` and archive files. They use
`~/.config/bargeboard/f1tv-token` unless you supply `--token-file PATH`.
A missing default file permits an unauthenticated request. An explicit file
has to exist and contain one nonempty line. In Collector YAML, use
`f1static.auth.token_file`. On 401 or 403, check the endpoint and selected file.

Replay downloads topic files and uses a bounded k-way merge to read them in
[historical order](architecture.md#static-archive-order). `pace: instant`
skips playback waits. Use an integer multiplier from `1x` through `1000x` for
paced replay. Circuit enrichment defaults to `enabled: true`. Disable
`circuit_enrichment.enabled` or pass `--no-circuit` to the replay command
to skip geometry lookups.

Team radio transcription is off by default. Pass `--transcribe-radio` to
`replay` or set `f1static.radio_transcription.enabled: true`. For local
transcription, install `whisper-server` (`brew install whisper-cpp` on macOS)
and point `--whisper-model` or `model_path` at a
[whisper.cpp model](https://github.com/ggml-org/whisper.cpp/tree/master/models)
you downloaded separately. The default is
`~/.cache/bargeboard/whisper/ggml-base.en.bin`. Set `server_binary` to
select the executable. Otherwise replay looks beside the Bargeboard binary,
then on `PATH`. It starts the server on loopback for the first uncached clip
it downloads and stops it when replay ends.

To use an existing server, set `--transcribe-endpoint` or `endpoint` under
`radio_transcription`. Use HTTPS or loopback HTTP. Supply the base URL or a
full URL ending in `/inference` or `/transcriptions`. Set `prompt` to replace
the F1 vocabulary hint. Transcripts in `cache_dir` (default
`~/.cache/bargeboard/transcripts`) are reused even if the model or prompt
changes. Each JSON filename is the hex SHA-256 of the session path, a zero
byte and the clip path, followed by `.json`.

## openf1

Enable `openf1` in the logs pipeline to observe post-session Race and Sprint
results from `/v1/session_result`. An unchanged result emits no new log.
The receiver does not supply official classifications.

With `session_key: 0` or omitted, discovery selects a session from
`/v1/sessions` with the latest completed end time that matches your filters.
Filter by `year` (or `season`), `country_name` and
`session_name` (`race` or `sprint`). With an explicit positive `session_key`,
supply `season`, `meeting_key` and `session_name` for the same session.
An empty `drivers` list uses the session roster from `/v1/drivers`.
`root_drivers` separately lists driver numbers whose result logs link to
driver traces. An empty `root_drivers` list leaves the logs unlinked.
The polling adapter allows one request in flight, at most 128 attempts and
a one-hour observation window. Transient failures back off from 30 seconds
to five minutes.

## jolpica

Enable `jolpica` in the logs and metrics pipelines for published FIA Race
classifications and World Drivers' and Constructors' Championship standings.
`round: 0` selects the latest published round in `season`. Leave both `season`
and `round` at zero for the latest published round of the current season.
Use an explicit season with a numbered round.

`include_standings` defaults to true. Set `include_sprint: true` for Sprint
classifications when available. To link classification logs to the timing
traces, set `correlate_traces: true` and the matching positive `meeting_key`.
Polling defaults to `poll_interval: 5m` and `max_attempts: 16`.

## circuitmap

Live timing and replay use `internal/circuitmap` for optional MultiViewer
enrichment. It caches lookup results in memory by circuit key and year.
An eligible event with driver coordinates can match the nearest corner
within 75 metres and marshal-sector marker within 250 metres, independently.
If geometry is unavailable or no marker is close enough, the event keeps
its timing data without the missing circuit attributes.
