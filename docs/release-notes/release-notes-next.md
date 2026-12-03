# Loop Client Release Notes

Previous release: [v0.36.1-beta](release-notes-0.36.1.md)

#### New Features

#### Breaking Changes

#### Bug Fixes

* `loop static in --fast` now requires a change output. If the swap spends
  the full value of the selected deposits, the CLI reports
  `--fast requires a change output` before prompting for confirmation.

* `loop static listaddresses --include-deposits --filter <state>` lists only
  the addresses that have a deposit in that state. Before, it listed every
  address and only emptied the deposit lists of the others. The
  `ListStaticAddresses` RPC does the same when `state_filter` is set, so a
  page can hold fewer addresses than `page_size`, or none, while
  `next_after_id` is set.

* Static address deposits now stay linked to the loop-in that spent them.
  If a loop-in's htlc confirmed after its payment deadline, and other
  loop-ins had selected its deposits in the meantime, the deposits were
  listed under those loop-ins and the first loop-in's on-chain cost was
  missing. loopd also repairs existing deposits at startup.

* A looped-in static address deposit that an earlier, failed loop-in had
  selected is now linked to the loop-in that spent it. It stayed linked
  to the failed loop-in, so the loop-in that spent it listed no deposits
  and reported an unknown on-chain cost.

#### Maintenance

* Log swap state machine action failures at warning level and include the
  state name. A static address loop-in that fails during initiation reports
  the cause once in the daemon log. Cleanup of an unstored swap no longer
  emits missing-record warnings.

#### Contributors (Alphabetical Order)
