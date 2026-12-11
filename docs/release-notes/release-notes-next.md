# Loop Client Release Notes

Previous release: [v0.36.1-beta](release-notes-0.36.1.md)

#### New Features

#### Breaking Changes

* Loop now uses the btcd v2 modules. Projects compiling against Loop's
  exported Go APIs must migrate address, transaction, and related types to the
  corresponding btcd v2 packages.
  The lnd snapshot retains the v0.21.4 forwarding-response recovery fixes.
  Projects that import Loop must also copy the lnd `replace` and the
  lndclient `exclude` from Loop's `go.mod`, and pin the same Taproot Assets
  revision: its version sorts below v0.8.6, so a v0.8.x requirement would
  win otherwise.
  [PR #1199](https://github.com/lightninglabs/loop/pull/1199)

#### Bug Fixes

* Autoloop no longer counts a Loop In whose invoice has been paid towards the
  in-flight limit (`autoinflight`). Such a swap only waits for the server's
  sweep, which can take hours because sweeps are batched. With the default
  limit of 1, it blocked every new suggestion with `AUTO_REASON_IN_FLIGHT`
  until the sweep confirmed. Its worst-case fees still count against the
  budget until it completes.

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

* Update lndclient to v0.22.0-0 and the Go build toolchain to 1.27.5.

* Log swap state machine action failures at warning level and include the
  state name. A static address loop-in that fails during initiation reports
  the cause once in the daemon log. Cleanup of an unstored swap no longer
  emits missing-record warnings.

#### Contributors (Alphabetical Order)
