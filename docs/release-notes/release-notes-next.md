# Loop Client Release Notes

Previous release: [v0.36.1-beta](release-notes-0.36.1.md)

#### New Features

* Experimental clients can quote and purchase an on-chain asset reservation,
  verify its funding proof against the agreed CSV contract, and resume a
  pending purchase after restarting. Buyers can request an exact issuance or
  a fungible asset group and verify both quoted issuances before payment.
  Exact-ID purchases require the issuance in the buyer's local tapd before
  approval. A synced buyer can verify delivery with read-only access.
  A reorg that invalidates a delivered proof withdraws its readiness and
  advertised deadlines. Delivery must precede the execution cutoff, and a
  reservation expires once the cutoff is reached. On mainnet the client
  rejects quotes whose CSV delay, confirmation depth, execution margin or
  usable window falls below a fixed minimum. Probe and prepay prices are
  approved with the quote; each invoice is checked against its own receiving
  RFQ.

* Share asset deposit, reservation and CSV/CLTV HTLC contracts through
  `swapkit`, with transfer, signing, proof and recovery helpers backed by
  `github.com/lightninglabs/tap-sdk` v0.1.1 and Taproot Assets v0.8.9. New on-chain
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

#### Breaking Changes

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

* Harden the shared `swapkit` adapter against hostile peer input: bind a
  recovery fallback to the authenticated deposit before co-signing, validate
  malformed group and alt-leaf proofs before reuse, verify a caller-provided
  asset witness before declaring it, recognize annex spends, and report a
  reorg during outcome verification as retryable.

#### Maintenance

* Log swap state machine action failures at warning level and include the
  state name. A static address loop-in that fails during initiation reports
  the cause once in the daemon log. Cleanup of an unstored swap no longer
  emits missing-record warnings.

* Keep reservation quote and invoice checks in the client library; move
  incoming Lightning receipt validation to its server consumers.

#### Contributors (Alphabetical Order)
