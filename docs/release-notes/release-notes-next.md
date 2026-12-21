# Loop Client Release Notes

Previous release: [v0.36.2-beta](release-notes-0.36.2.md)

#### New Features

* Use `loop asset reservation discoverassets` to list the server's
  reservation assets before requesting a quote.

* Autoloop can wait for more than one confirmation of a Loop Out HTLC before
  it reveals the preimage, like `loop out --htlc_confs` for manual swaps. Set
  it with `loop setparams --loopout_htlc_confs` or the
  `loop_out_htlc_confirmations` liquidity parameter, from 1 to 6
  confirmations. The default stays at 1 confirmation.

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

#### Breaking Changes

* SwapKit uses btcd v2 and the bounded LND TLV decoder v1.4.1. Downstream
  modules should remove older TLV overrides before decoding asset proofs.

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

* Keep reservation quote and invoice checks in the client library; move
  incoming Lightning receipt validation to its server consumers.

#### Contributors (Alphabetical Order)
