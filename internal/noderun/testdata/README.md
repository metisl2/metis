# Recovery conflict fixtures

## Settlement endpoint and observation conflicts

`settlement-conflict.tar.gz` is a controlled five-height Gloas development
history. It contains native Codec 1 records, Witnesses, Genesis, the local
settlement route and the finalized H3/H5 publication openings. No Blob or
production approval is required to compare these endpoints.

The fixture preserves the development execution and settlement claims.
Its light-client observations were signed with a controlled test committee.
The numbered conflict files carry alternative finalized Beacon roots with
the same execution block at the specified observations. H1 publishes the
first update, H2 and H3 observe CL-only candidates, and H4 advances execution.
The H3 Accepted record retains the local BlockID but disagrees on the
consensus root. H5 agrees with the installed chain.

Run `go test -count=1 ./internal/noderun -run '^Test(ArchiveSettlementConflict|TentativeFinalityConflict)$'`.
The tests authenticate both sides independently, exercise live service
revocation, and read the original Head and persisted evidence after restart.
These synthetic contradictions provide no evidence of production finality.

## Mounted UPDATE conflict

`mounted-update.tar.gz` contains the public inputs for a controlled Gloas
development history through H7. It includes Genesis, signed records and
Witnesses, the Settlement route, finalized H1 and H7 publication evidence
and the two single-Blob Codec 1 Batches. Both endpoints agree with local
history. The test derives each Manifest from the verified publication and
places it beside its Blob under the mounted archive keys.

A controlled committee signed the original H2 UPDATE and an alternative
observation in `history/2.conflict.json`. The fixture contains no signing
keys, node database or production program approval.

Run `go test -race -count=1 ./internal/noderun -run '^TestMountedUpdateConflict$'`.
The test verifies the complete unmodified mount first. It then changes
only H2 and calls signature maintenance. Malformed input permits retry.
The authenticated disagreement withdraws the Validator route and preserves
both openings and the installed Head across restart.
