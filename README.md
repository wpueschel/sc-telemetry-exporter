# sc-telemetry-exporter

Prometheus exporter for the Star Citizen local telemetry API (`sc.game.telemetry.v1`, game version 5.0+): play time, activities, ship, character and performance metrics, with a Grafana dashboard.

Unofficial, not affiliated with Cloud Imperium Games. Read-only: it only calls `TelemetryStream`, never `TriggerGameAction`, which sends input to the game.

Early development, tested on Windows with game build 5.0.205. The Linux build is meant for Wine/Proton and is untested.

## Setup

1. In the game, under Options > Comms, FOIP, VR & Head Tracking, enable Game Telemetry and note the passphrase. Keep the service on Local Only: "External" exposes it unencrypted, including the API that sends input to the game.
2. Download a binary from the [releases](../../releases). The Windows `nowindow` build is the same program without a console window, for autostart.
3. Run it:

       $env:SC_TELEMETRY_PASSPHRASE = "<passphrase>"
       .\sc-telemetry-exporter.exe serve

4. Open the port (default TCP 9842) in the Windows firewall. `/metrics` has no authentication.
5. Scrape `<host>:9842` and import `grafana/sc-telemetry.json`.

Flags of `serve`:

- `-listen`: address for `/metrics`, default `:9842`
- `-target`: telemetry address of the game, default `127.0.0.1:2942`
- `-passphrase`: overrides `SC_TELEMETRY_PASSPHRASE`, but is visible in the process list
- `-log-file`: append the log to this file instead of writing it to the console; not rotated, about 1 MB per day while the game is closed

### Autostart on Windows

Scheduled task at logon, no administrator rights needed:

    setx SC_TELEMETRY_PASSPHRASE "<passphrase>"
    $action   = New-ScheduledTaskAction -Execute "C:\path\to\sc-telemetry-exporter.exe" -Argument 'serve -log-file "C:\path\to\exporter.log"'
    $trigger  = New-ScheduledTaskTrigger -AtLogOn -User "$env:USERDOMAIN\$env:USERNAME"
    $settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
    Register-ScheduledTask -TaskName "sc-telemetry-exporter" -Action $action -Trigger $trigger -Settings $settings

- `-ExecutionTimeLimit ([TimeSpan]::Zero)`: the default stops the task after 72 hours.
- The `nowindow` build prints nothing, not even startup errors; they only go to `-log-file`.
- Start order does not matter: the exporter retries until the game answers.

### Other commands

- `capture -seconds 300 -out capture.jsonl`: records the stream as JSONL. Player name, aUEC balance and contract ID are removed unless `-no-redact` is given.

## How it works

- The game streams about 20 frames per second over gRPC, also in the main menu and while loading.
- The schema comes from the official Star Citizen SDK and is built in. Within `v1`, patches only add fields, so a build keeps working after a patch; new fields need a build with a newer SDK.
- Each frame is a full snapshot: parts missing from a frame (e.g. the vehicle on foot) disappear from `/metrics`. After 5 seconds without frames, all game metrics disappear and `sc_telemetry_up` is 0.

## Metrics

- Exporter: `sc_telemetry_exporter_build_info{version}`, `sc_telemetry_up`, `sc_telemetry_frames_total`, `sc_telemetry_reconnects_total`, `sc_telemetry_last_frame_timestamp_seconds`
- Play time: `sc_game_state_seconds_total{state}`, `sc_ingame_seconds_total{locomotion,crew_role}`, `sc_operator_mode_seconds_total{mode}`, `sc_vehicle_seconds_total{vehicle_class}`, `sc_quantum_travel_seconds_total`
- Events: `sc_actor_events_total{type}`, `sc_quantum_jumps_total`, `sc_quantum_distance_meters_total`, `sc_server_hitches_total`
- Info: `sc_game_info`, `sc_actor_info`, `sc_actor_location_info`, `sc_vehicle_info`, `sc_vehicle_quantum_info`
- Gauges: client and server performance, network, character vitals, vehicle instruments, power, annunciators, shields, weapons

Units follow the official [API reference](https://developers.robertsspaceindustries.com/sc/sdk/5.0.0/api/sc-game-telemetry-v1/), converted to Prometheus base units where one exists. Other units are kept as a suffix (`_g`, `_atmospheres`, `_degrees`, `_beats_per_minute`); values without a documented unit have no suffix.

Known gaps in game build 5.0.205: no events arrived in tests (seat, spawn), and the weapons preset name is empty.

## Development

- `make test`: vet and tests. Never commit captures; they are git-ignored.
- `make proto`: regenerates the Go code from the SDK protos, see [third_party/starcitizen-sdk](third_party/starcitizen-sdk/README.md)
- `make build`: local binary in `dist/`
- `make dist`: release binaries, `SHA256SUMS` and `THIRD_PARTY_LICENSES`
- Release: push a signed `v*` tag; a suffix (`v0.2.0-rc.1`) makes it a pre-release. The release build is the Concourse task `ci/build.yml`.

## Authorship

The code, tests, dashboard and documentation were written by Claude (Anthropic's Claude Code). Willi Püschel directed and supervised the work, reviewed it and tested it in game.

## License

MIT, see [LICENSE](LICENSE), except [third_party/starcitizen-sdk](third_party/starcitizen-sdk/README.md): CIG's telemetry schema and the Go code generated from it, under the Star Citizen Developer Terms and Licence. The licenses of everything compiled into the binaries are in `THIRD_PARTY_LICENSES` on each release.
