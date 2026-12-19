# sc-telemetry-exporter

Prometheus exporter for the Star Citizen local telemetry API (`sc.game.telemetry.v1`, game version 5.0+): play time, activities, ship, character and performance data for Grafana.

Unofficial, not affiliated with Cloud Imperium Games. Read-only: the exporter only calls `TelemetryStream` and never `TriggerGameAction`, which sends input to the game.

Status: early development, tested on Windows with game build 5.0.205.

## Download

Binaries for Windows and Linux (amd64) are attached to the [GitHub releases](../../releases), with a `SHA256SUMS` file.

- Windows: `Get-FileHash .\sc-telemetry-exporter_<version>_windows_amd64.exe` must match the line in `SHA256SUMS`. The binary is not code-signed, so SmartScreen may warn on first start.
- Linux: `sha256sum -c --ignore-missing SHA256SUMS`, then `chmod +x`. The Linux build is meant for the game under Wine or Proton; point `-exe` at `StarCitizen.exe` inside the prefix. Untested so far.

## Game setup

1. In Star Citizen, open Options > Comms, FOIP, VR & Head Tracking and enable Game Telemetry.
2. On the same page, note the Game Telemetry Passphrase. If it is empty, the game creates one.
3. Keep the telemetry service on Local Only. "External" opens it to the network, including the API that sends input to the game, over an unencrypted connection.

## Running

    $env:SC_TELEMETRY_PASSPHRASE = "<passphrase>"
    sc-telemetry-exporter serve -exe "C:\Program Files\Roberts Space Industries\StarCitizen\LIVE\Bin64\StarCitizen.exe"

Metrics are then served on `http://<host>:9842/metrics`.

- `-exe`: path to `StarCitizen.exe`, the source of the telemetry schema. The default is the path above.
- `-listen`: address for `/metrics`, default `:9842` (all interfaces). Use `127.0.0.1:9842` for local tests.
- `-target`: telemetry address of the game, default `127.0.0.1:2942`.
- `-passphrase`: overrides `SC_TELEMETRY_PASSPHRASE`.

### Passphrase

The game expects the passphrase as `authorization: Bearer <passphrase>` on the stream.

- Prefer the environment variable over `-passphrase`: a command-line flag is visible in the process list and stored in plain text in a scheduled task.
  - Current PowerShell session: `$env:SC_TELEMETRY_PASSPHRASE = "..."`
  - Permanently for your user: `setx SC_TELEMETRY_PASSPHRASE "..."` (applies to programs started afterwards)
- Leading and trailing spaces are removed; the game allows up to 128 printable ASCII characters.
- After "Regenerate" in the game options, the exporter logs `Unauthenticated` until it gets the new passphrase.
- The telemetry connection is not encrypted. Keep `-target` on localhost.

### Windows firewall

`/metrics` has no authentication. Allow the port only from your Prometheus host (administrator PowerShell):

    New-NetFirewallRule -DisplayName "sc-telemetry-exporter" -Direction Inbound -Action Allow -Protocol TCP -LocalPort 9842 -RemoteAddress <prometheus-ip> -Profile Private

### Autostart on Windows

Copy the exe to a local folder, not a network share: anyone who can write to the share could replace the binary that starts at your next logon.

    $dir = "$env:LOCALAPPDATA\Programs\sc-telemetry-exporter"
    New-Item -ItemType Directory -Force $dir
    Copy-Item .\sc-telemetry-exporter_<version>_windows_amd64.exe "$dir\sc-telemetry-exporter.exe"

Store the passphrase with `setx` (see Passphrase), then create a task that starts the exporter at your logon, in the same PowerShell window:

    $action   = New-ScheduledTaskAction -Execute "$dir\sc-telemetry-exporter.exe" -Argument "serve"
    $trigger  = New-ScheduledTaskTrigger -AtLogOn -User "$env:USERDOMAIN\$env:USERNAME"
    $settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
    Register-ScheduledTask -TaskName "sc-telemetry-exporter" -Action $action -Trigger $trigger -Settings $settings

- `-ExecutionTimeLimit ([TimeSpan]::Zero)` removes the run time limit; without it, Task Scheduler stops the exporter after 72 hours.
- Game in another location: `-Argument 'serve -exe "D:\Games\StarCitizen\LIVE\Bin64\StarCitizen.exe"'`.
- The exporter may start long before the game; it retries until the game's telemetry answers.
- The task opens a console window with the log. Minimize it; closing it stops the exporter.
- Start it without logging off: `Start-ScheduledTask sc-telemetry-exporter`
- Update: `Stop-ScheduledTask sc-telemetry-exporter`, copy the new exe over the old one, `Start-ScheduledTask sc-telemetry-exporter`.
- Remove: `Unregister-ScheduledTask sc-telemetry-exporter -Confirm:$false`

### Other commands

- `capture -seconds 300 -out capture.jsonl`: records the stream as JSONL, one `{"t": seconds, "frame": {...}}` per line, for analysis. Player name, aUEC balance and contract ID are removed unless `-no-redact` is given. Takes the same `-exe`, `-target` and `-passphrase` flags.
- `extract-proto [-out dir] [StarCitizen.exe]`: writes the schema embedded in the game as `telemetry.protoset` (usable with `grpcurl -protoset`) and `telemetry.txtpb` (text, for diffing between patches).
- `version`

## How it works

- The game streams about 20 frames per second over gRPC once telemetry is enabled, also in the main menu and while loading.
- The schema changes between patches. CIG publishes it in their Star Citizen SDK under the Star Citizen Developer Terms; this exporter instead reads it from the installed `StarCitizen.exe` at startup and again when the file changes. It always matches the installed game, needs no rebuild after a patch, and the schema is not redistributed. A field that changes type in a patch is skipped, not fatal.
- Each frame is a full snapshot: a part of it (game, actor, vehicle, weapons) missing from a frame disappears from `/metrics` at once, e.g. the vehicle when you leave the seat. Without frames for 5 seconds, all game metrics disappear and `sc_telemetry_up` is 0.

## Metrics

Prefix `sc_`. Main groups:

- Exporter: `sc_telemetry_up`, `_frames_total`, `_reconnects_total`, `_last_frame_timestamp_seconds`
- Play time counters: `sc_game_state_seconds_total{state}` (front_end, loading, in_game), `sc_ingame_seconds_total{locomotion,crew_role}`, `sc_operator_mode_seconds_total{mode}`, `sc_vehicle_seconds_total{vehicle_class}`, `sc_quantum_travel_seconds_total`
- Event counters: `sc_actor_events_total{type}`, `sc_quantum_jumps_total`, `sc_quantum_distance_meters_total`, `sc_server_hitches_total` (counted once per game server report)
- Gauges for client and server performance, network, character vitals and state, vehicle instruments, power, annunciators, shields and weapons
- Info metrics (value 1, data in labels): `sc_game_info`, `sc_actor_info`, `sc_actor_location_info`, `sc_vehicle_info`, `sc_vehicle_quantum_info`

Units follow the official [API reference](https://developers.robertsspaceindustries.com/sc/sdk/5.0.0/api/sc-game-telemetry-v1/), converted to Prometheus base units where one exists: seconds (game: ms), bytes (game: MiB, bits per second), meters, celsius, grams (game: kg/m³), ratio (game: percent or 0–1). Units without a Prometheus base unit keep the game's unit as suffix: `_g`, `_atmospheres`, `_degrees`, `_beats_per_minute`. Values the reference gives no unit for (vitals gauges, radiation rate, g-meter) have no suffix.

Known gaps in game build 5.0.205: the events stream stayed empty in tests (no seat or spawn events), and the weapons preset name is empty.

## Prometheus and Grafana

    scrape_configs:
      - job_name: star-citizen
        static_configs:
          - targets: ["<gaming-pc>:9842"]

- The exporter is only up while the gaming PC runs, so do not alert on `up` for this job.
- Play time history needs a retention longer than the Prometheus default of 15 days, or recording rules.
- Grafana: import `grafana/sc-telemetry.json` (Dashboards > New > Import) and pick your Prometheus data source. Panels: live status, play time per day, activities, ships, flight instruments, power, character vitals and client/server performance.

## Development

- `make test`: `go vet` and the tests. Tests that need the real schema skip unless `proto/telemetry.protoset` exists; create it with `sc-telemetry-exporter extract-proto -out proto`. The schema and captures are git-ignored and must not be committed.
- `make build`: binary for this machine in `dist/`.
- `make dist`: release binaries for Windows and Linux plus `SHA256SUMS` and `THIRD_PARTY_LICENSES`, versioned by `git describe`.
- Release: push a signed version tag (`git tag -s v0.1.0 -m v0.1.0 && git push origin v0.1.0`). The release workflow runs the tests, builds with `make dist` and publishes a GitHub release. Tags with a suffix (`v0.2.0-rc.1`) become pre-releases.

## Authorship

The code, tests, dashboard and documentation were written by Claude (Anthropic's Claude Code). Willi Püschel directed and supervised the work, reviewed it and tested it in game.

## License

MIT, see [LICENSE](LICENSE). The release binaries include third-party Go modules under the Apache-2.0, BSD and MIT licenses; their license texts are attached to each release as `THIRD_PARTY_LICENSES`.
