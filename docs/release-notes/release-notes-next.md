# Loop Client Release Notes

Previous release: [v0.36.1-beta](release-notes-0.36.1.md)

#### New Features

* Autoloop can wait for more than one confirmation of a Loop Out HTLC before
  it reveals the preimage, like `loop out --htlc_confs` for manual swaps. Set
  it with `loop setparams --loopout_htlc_confs` or the
  `loop_out_htlc_confirmations` liquidity parameter, from 1 to 6
  confirmations. The default stays at 1 confirmation.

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

* loopd no longer stops at startup when the server's terms are unavailable
  while it restores the saved autoloop parameters. It logs the error and
  retries on each autoloop tick; autoloop stays off until the parameters are
  restored. Until then, `loop getparams` shows the saved parameters, and
  parameters set with `loop setparams` replace them.

* `loop static in --fast` now requires a change output. If the swap spends
  the full value of the selected deposits, the CLI reports
  `--fast requires a change output` before prompting for confirmation.

* `loop static listaddresses --include-deposits --filter <state>` lists only
  the addresses that have a deposit in that state. Before, it listed every
  address and only emptied the deposit lists of the others. The
  `ListStaticAddresses` RPC does the same when `state_filter` is set, so a
  page can hold fewer addresses than `page_size`, or none, while
  `next_after_id` is set.

* Loop In and static address loop-ins handle swap invoices that lnd reports
  as pending settlement
  ([lnd#11555](https://github.com/lightningnetwork/lnd/pull/11555)): lnd
  released the preimage, but the payment can still fail. A swap now waits for
  the final invoice state and neither refunds its htlc nor completes until
  then. The server cost of a Loop In only counts the settled htlcs of the
  invoice. If lnd cancels a swap invoice after it released the preimage, Loop
  logs an error. A Loop In then records the uncollected amount as server cost
  if the server sweeps the htlc, or what the invoice collected as a negative
  server cost if the htlc is refunded. A static address loop-in whose htlc the
  server claimed fails instead of retrying the timeout sweep, and its deposits
  move to the looped-in state.

* A static address loop-in no longer fails if loopd stops while it moves the
  swap's deposits to their final state, for example after the htlc timeout
  sweep confirmed. Before, the deposits that already moved made the retry
  after the restart fail, and the other deposits stayed in the timeout sweep
  state.

#### Maintenance

* Update lndclient to v0.22.0-0 and the Go build toolchain to 1.27.5.

* Log swap state machine action failures at warning level and include the
  state name. A static address loop-in that fails during initiation reports
  the cause once in the daemon log. Cleanup of an unstored swap no longer
  emits missing-record warnings.

#### Contributors (Alphabetical Order)
