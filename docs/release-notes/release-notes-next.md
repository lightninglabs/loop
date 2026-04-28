# Loop Client Release Notes

Previous release: [v0.36.2-beta](release-notes-0.36.2.md)

#### New Features

* Autoloop can wait for more than one confirmation of a Loop Out HTLC before
  it reveals the preimage, like `loop out --htlc_confs` for manual swaps. Set
  it with `loop setparams --loopout_htlc_confs` or the
  `loop_out_htlc_confirmations` liquidity parameter, from 1 to 6
  confirmations. The default stays at 1 confirmation.

* Share asset deposit, reservation and CSV/CLTV HTLC contracts through
  `swapkit`, with transfer, signing, proof and recovery helpers backed by
  `github.com/lightninglabs/tap-sdk` at `cdc9e4898acd`. New on-chain
  asset swaps require tapd v0.8.9 or later. Shared helpers also authenticate
  group issuance evidence and register issuance metadata before verification.

* Add `swapkit.LoopInTimelocks` and `swapkit.LoopOutTimelocks`, which check
  the ordering of deposit, reservation, HTLC and Lightning payment expiries
  against the current tip before a swap flow pays, signs or reveals a preimage.

* The asset Loop In fallback HTLC transaction built by `swapkit/tapsdk` no
  longer fixes its fee when the swap is signed. It is now a zero-fee version 3
  transaction with a pay-to-anchor output, so its publisher sets the fee at
  broadcast time with a child transaction and submits both as one package.

* Add `tapsdk.HTLCRequest` and `tapsdk.ValidateHTLCPackage`, which build and
  validate that zero-fee pay-to-anchor HTLC transaction for either direction:
  from a client deposit for asset Loop In, or from a server reservation for
  asset Loop Out. The validator takes the fee the validating party needs for
  its own later claim or refund and rejects an HTLC that can't pay it.

* Add `tapsdk.ValidateCooperativeSpend`, the funder's check of a cooperative
  spend of its deposit or reservation before it co-signs.

* The `--postgres.password` flag now accepts a `@/path/to/file` syntax that
  reads the password from a file instead of taking it on the command line, so
  the secret is no longer exposed in process listings or shell history. A
  password that begins with a literal `@` is written as `@@password`. A leading
  `~` and environment variables in the path are expanded, and an empty file is
  rejected.
  [Issue #1088](https://github.com/lightninglabs/loop/issues/1088)

#### Breaking Changes

* SwapKit uses btcd v2 and the bounded LND TLV decoder v1.4.1. Downstream
  modules should remove older TLV overrides before decoding asset proofs.

* A `--postgres.password` value beginning with `@` is now read as the path to a
  file holding the password rather than as the password itself. Operators whose
  password starts with a literal `@` must double the prefix, as in
  `@@password`, before upgrading. Left unchanged, such a value either stops
  `loopd` from starting or, if a file happens to exist at the implied path,
  connects using that file's contents.
  [Issue #1088](https://github.com/lightninglabs/loop/issues/1088)

#### Bug Fixes

* Harden the shared `swapkit` adapter against hostile peer input: bind a
  recovery fallback to the authenticated deposit before co-signing, validate
  malformed group and alt-leaf proofs before reuse, verify a caller-provided
  asset witness before declaring it, recognize annex spends, and report a
  reorg during outcome verification as retryable.

* A Loop Out now stores that its preimage is revealed before it hands the
  sweep to the sweep batcher. If the client restarts at that point, it keeps
  sweeping the swap.

#### Maintenance

#### Contributors (Alphabetical Order)
