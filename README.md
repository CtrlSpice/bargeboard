# bargeboard

> *Ceci n'est pas un déflecteur latéral.*

Bargeboard is an OpenTelemetry Collector for Formula 1. Follow a driver from
a stint down to a sector, or follow a field speed histogram's fastest reading
back to the driver's trace. The embedded [axolot(e)l viewer](https://github.com/CtrlSpice/otel-desktop-viewer)
stores traces, metrics and logs in a local DuckDB database.

## Quick start

[Download and verify a release](docs/releases.md), extract it, and put the
`bargeboard` executable on your path. Set up your [F1 TV token](#f1-tv-token)
for the official archive. List sessions and replay a completed Race:

```sh
bargeboard sessions 2025
bargeboard replay 2025/last/race
```

Open [the viewer](http://127.0.0.1:8000). It stays open after replay finishes.
Press Ctrl-C to shut it down. The records remain in `./bargeboard.duckdb` in
the directory where you ran the command.

Omit the year from `bargeboard sessions` to list the current UTC season. Add
`--json` for machine-readable output. Use a meeting and session name from
the list, such as `2025/las-vegas/race`. Hyphens and underscores stand for spaces.
Without a selector, `bargeboard replay` selects the latest completed Race.
Add `--any-type` to select the latest completed session of any type.

### F1 TV token

Save your own F1 TV `subscriptionToken` as a single line of plain text in
`~/.config/bargeboard/f1tv-token`. Bargeboard reads the token from disk. It
does not log in to your account or refresh the token. Keep the value out of
YAML, shell history, logs and Git.

On POSIX systems, create the file with owner-only access before entering the
token in a text editor:

```sh
mkdir -p "$HOME/.config/bargeboard"
(umask 077 && touch "$HOME/.config/bargeboard/f1tv-token")
chmod 600 "$HOME/.config/bargeboard/f1tv-token"
```

On Windows, restrict the file to your account. Export `HOME` in the PowerShell
session that will run the packaged configuration:

```powershell
$env:HOME = $HOME
$dir = Join-Path $HOME ".config\bargeboard"
New-Item -ItemType Directory -Force $dir | Out-Null
notepad (Join-Path $dir "f1tv-token")
```

### Query a replay with `odv`

Use `--once` to flush the database, close it and print a JSON summary. Install
`odv` from [otel-desktop-viewer](https://github.com/CtrlSpice/otel-desktop-viewer).
After replay exits, reopen the file:

```sh
bargeboard replay 2025/last/race --once --db ./bargeboard.duckdb
odv --db ./bargeboard.duckdb
```

In another terminal, use `odv trace <trace_id_sample>` with the ID from the
summary. If no driver trace was emitted, the sample is empty. Use `odv metrics`
to list metrics and `odv export metric <id>` to inspect exemplars, the sampled
readings that link a metric point to a trace.

```sh
bargeboard skills
bargeboard skills --install ~/.agents/skills
```

The first command prints the [query guide](skills/bargeboard/SKILL.md).
The second installs it in the specified skills directory.

## Run from source

Use Go 1.27.0 or newer, GNU Make and a POSIX shell. DuckDB needs a native
C/C++ compiler: Xcode Command Line Tools on macOS, GCC/G++ on Linux or
MinGW-w64 GCC/G++ on Windows with Git Bash. `go env CGO_ENABLED CC CXX`
shows the compiler settings. `CGO_ENABLED` needs to be `1`.

```sh
make check
make run
```

`make run` starts the Collector with [config.yaml](config.yaml). From an
extracted release, run `./bargeboard --config config.yaml` instead.

| Endpoint | Use |
| --- | --- |
| `localhost:4317` | Send OTLP over gRPC |
| `localhost:4318` | Send OTLP over HTTP |
| `http://127.0.0.1:8000` | Browse stored telemetry |
| `http://127.0.0.1:8888/metrics` | Read Collector and live input metrics |

With the default configuration, a missing token file leaves live timing
inactive. Local OTLP and the viewer still work. During a live session, use the
[live smoke check](docs/receivers.md#live-smoke-check) to verify receipt.

## Replay with companion receivers

`bargeboard replay` reads only the F1 static archive. To add observed results
from OpenF1 and official classifications from Jolpica, edit a copy of
`config.yaml`. Add these entries under the existing `receivers` key:

```yaml
  f1static:
    enabled: true
    session_path: 2025/2025-05-04_Miami_Grand_Prix/2025-05-04_Race
    auth:
      token_file: ${env:HOME}/.config/bargeboard/f1tv-token
    pace: instant
  openf1:
    enabled: true
    season: 2025
    meeting_key: 1259
    session_key: 9998
    session_name: race
  jolpica:
    enabled: true
    season: 2025
    round: 6
    include_standings: true
```

In `service.pipelines`, replace the `receivers` list for each signal:

| Pipeline | `receivers` |
| --- | --- |
| `traces` | `[f1static, otlp]` |
| `metrics` | `[f1static, jolpica, otlp]` |
| `logs` | `[f1static, openf1, jolpica, otlp]` |

The example selects the 2025 Miami Race in all three sources. OpenF1 uses
meeting and session keys. Jolpica uses season and round.
Run `bargeboard --config path/to/config.yaml` with the installed binary or
`make run CONFIG=path/to/config.yaml` from the source tree.

## Documentation

- [Documentation index](docs/README.md)
- [Receiver configuration and live checks](docs/receivers.md)
- [Architecture and OTLP signals](docs/architecture.md)
- [Release downloads, verification and packaging](docs/releases.md)

## Acknowledgements

- [OpenF1](https://openf1.org/) for public historical F1 timing and telemetry
  data that informs the accepted future Go source architecture.
- [@anthropic-ai/claude-code](https://docs.claude.com/claude-code) for being the
  world's most patient pair-programmer through this project.

## License

Licensed under the [Apache License 2.0](LICENSE).
