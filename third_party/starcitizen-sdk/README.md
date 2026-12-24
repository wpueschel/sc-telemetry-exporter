# Star Citizen SDK telemetry schema

From [cig-oss/starcitizen-sdk](https://github.com/cig-oss/starcitizen-sdk), tag `sc-5.0.4` (commit `6142464`):

- `proto/`: `crates/sc-telemetry-proto/proto/`, unmodified
- `LICENSE`, `NOTICE`: the SDK's, unmodified
- `telemetryv1/`: Go code generated from `proto/` by protoc-gen-go (`make proto`, config in `buf.gen.yaml`), not edited by hand

These files are under the Star Citizen Developer Terms and Licence in `LICENSE`, not under the MIT licence of the rest of this repository.

Update: copy `crates/sc-telemetry-proto/proto/` of a newer SDK release into `proto/`, update the tag above, run `make proto` and `make test`.
