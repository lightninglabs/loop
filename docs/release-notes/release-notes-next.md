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

* An instant out now publishes its cooperative sweep again on every block
  while it waits for the sweep to confirm. If the sweep has not confirmed
  shortly before the swap's htlc expires, the client publishes the htlc
  transaction and sweeps it with the preimage, and goes back to the sweep
  once the htlc could no longer be swept in time. The client also follows
  the htlc path when the htlc transaction confirms in place of the sweep. If
  another transaction spends the swap's reservations, the swap now fails
  instead of waiting forever. A notifier error during this wait no longer
  stops the swap.

#### Maintenance

* Update lndclient to v0.22.0-0 and the Go build toolchain to 1.27.5.

* Log swap state machine action failures at warning level and include the
  state name. A static address loop-in that fails during initiation reports
  the cause once in the daemon log. Cleanup of an unstored swap no longer
  emits missing-record warnings.

#### Contributors (Alphabetical Order)
