# Approved protocol schedules

Each registered network has a checked-in `<network>/upgrades.json` with
`NetworkInstanceID`, `GenesisBlockID` and ordered `Upgrades`. Each entry
contains a Unix-seconds `Timestamp` and a numeric `Version`. The initial
version comes from the verified Genesis manifest. Development instances
without a registration have no upgrades. This checkout has no approved
target network. Registration and comparison against the previous release
are required before target-network activation.

Use the exact field names above, with no additional or duplicate fields.
Use `[]` for an empty plan. Each instance can occur only once. Go and Rust
validate all entries, including networks other than the one being started.
See the [shared acceptance cases](../testvectors/network-registrations.json).
