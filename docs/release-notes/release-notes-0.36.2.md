# Loop Client Release Notes

- **Release date:** Pending
- **Release page:** [v0.36.2-beta](https://github.com/lightninglabs/loop/releases/tag/v0.36.2-beta)
- **Previous release:** [v0.36.1-beta](release-notes-0.36.1.md)
- **Next release:** [Next release](release-notes-next.md)

#### New Features

#### Breaking Changes

* Loop now uses btcd v2. Projects that use Loop's exported Go APIs must
  migrate address, transaction, and related types to the corresponding
  btcd v2 packages. Copy the lnd `replace` and lndclient `exclude` directives
  from Loop's `go.mod` and pin the same Taproot Assets revision. A v0.8.x
  requirement would take precedence over the pinned revision. The lnd
  snapshot retains the v0.21.4 forwarding-response recovery fixes.
  [PR #1199](https://github.com/lightninglabs/loop/pull/1199)

#### Bug Fixes

* Autoloop frees an in-flight slot as soon as a Loop In invoice settles.
  With the default `autoinflight` limit of 1, Autoloop can now suggest
  another swap while the server batches its sweep. The swap's worst-case
  fees still count against the budget until the sweep confirms.
  [PR #1322](https://github.com/lightninglabs/loop/pull/1322)

* If the server's terms are unavailable at startup, `loopd` keeps running
  and retries restoring the saved Autoloop parameters on each tick.
  Autoloop stays off until the parameters are restored or replaced.
  In the meantime, `loop getparams` shows the saved parameters and
  `loop setparams` replaces them.
  [PR #1324](https://github.com/lightninglabs/loop/pull/1324)

* `loop static in --fast` requires a change output. If the swap spends the
  full value of the selected deposits, the CLI reports
  `--fast requires a change output` before prompting for confirmation.
  [PR #1320](https://github.com/lightninglabs/loop/pull/1320)

* Standard and static address Loop Ins now wait for a final invoice state
  before completing the swap or refunding the HTLC. When lnd reports
  [pending settlement](https://github.com/lightningnetwork/lnd/pull/11555),
  it has released the preimage but the payment can still fail. Loop logs
  an error if lnd cancels the invoice after releasing the preimage.

  A standard Loop In counts only settled HTLCs when calculating how much
  the invoice collected. If lnd cancels the invoice after releasing the
  preimage and the server sweeps the HTLC, Loop records the uncollected
  amount as server cost. If the HTLC is refunded, Loop records the amount
  collected as a negative server cost.

  If the server claims a static address Loop In HTLC and the invoice is
  canceled, the swap fails and the deposits move to the looped-in state.
  Loop stops retrying the timeout sweep.
  [PR #1327](https://github.com/lightninglabs/loop/pull/1327)

* If `loopd` restarts while a static address Loop In is moving deposits to
  their final state, it now skips deposits that already reached that state
  and finishes updating the rest.
  [PR #1327](https://github.com/lightninglabs/loop/pull/1327)

#### Maintenance

* Updated lndclient to v0.22.0-0 and the Go build toolchain to 1.27.5.
  [PR #1199](https://github.com/lightninglabs/loop/pull/1199)

* Swap state machines now log action failures at warning level and include
  the state name. A static address Loop In that fails during initialization
  logs the cause once. Cleanup no longer emits missing-record warnings for
  swaps that were never stored.
  [PR #1320](https://github.com/lightninglabs/loop/pull/1320)

#### Contributors (Alphabetical Order)

- Boris Nagaev
- claravanstaden
- Slyghtning
