# Loop Client Release Notes

Previous release: [v0.36.2-beta](release-notes-0.36.2.md)

#### New Features

* Autoloop can wait for more than one confirmation of a Loop Out HTLC before
  it reveals the preimage, like `loop out --htlc_confs` for manual swaps. Set
  it with `loop setparams --loopout_htlc_confs` or the
  `loop_out_htlc_confirmations` liquidity parameter, from 1 to 6
  confirmations. The default stays at 1 confirmation.

#### Breaking Changes

#### Bug Fixes

#### Maintenance

#### Contributors (Alphabetical Order)
