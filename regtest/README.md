# Local regtest setup

To help with development of apps that use the Loop daemon (`loopd`) for
liquidity management, it is often useful to test it in controlled environments
such as on the Bitcoin `regtest` network.

Lightning Labs provides a stripped down version of the Loop server that works
only for `regtest` and is only published in compiled, binary form (currently as
a Docker image).

The `docker-compose.yml` shows an example setup and is accompanied by a quick
start script that should make getting started very easy.

## Requirements

To get this quick start demo environment operational, you need to have the
following tools installed on your system:
 - Docker
 - Docker Compose: the `docker compose` plugin, or the older standalone
   `docker-compose`
 - `jq`
 - `git`

## Starting the environment

Simply download the Loop repository and run the `start` command of the helper
script. This will boot up the `docker-compose` environment, mine some `regtest`
coins, connect and create channels between the two `lnd` nodes and hook up the
Loop client and servers to each other.

```shell
$ git clone https://github.com/lightninglabs/loop
$ cd loop/regtest
$ ./regtest.sh start
```

The first `start` pulls the Loop server image, `lightninglabs/loopserver`, and
later ones keep using that copy. To update the server to its latest release,
pull the image again before starting:

```shell
$ docker pull lightninglabs/loopserver:latest
```

## Looping out

Looping out is the process of moving funds from your channel (off-chain) balance
into your on-chain wallet through what is called a submarine swap. We use the
`--fast` option here, otherwise the server would wait 30 minutes before
proceeding to allow for batched swaps.

```shell
$ ./regtest.sh loop out --amt 500000 --fast
Send off-chain:                            500000 sat
Receive on-chain:                          492688 sat
Estimated total fee:                         7312 sat

Fast swap requested.

CONTINUE SWAP? (y/n): y
Swap initiated
ID:             f96b2e40fd75a63eba61a6ee1e0b17788d77804c0454beb5fbbe4a42a8a06245
HTLC address:   bcrt1qwgzsmag0579twr4d8hgfvarqxn27mdmdgfh7wc2hdlupsfqtxwyq5zltqn

Run `loop monitor` to monitor progress.
```

The swap has been initiated now. Let's observe how it works:

```shell
$ ./regtest.sh loop monitor
Note: offchain cost may report as 0 after loopd restart during swap
2021-03-19T17:01:39Z LOOP_OUT INITIATED 0.005 BTC - bcrt1qwgzsmag0579twr4d8hgfvarqxn27mdmdgfh7wc2hdlupsfqtxwyq5zltqn
```

Leave the command running, it will update with every new event. Open a second
terminal window in the same folder/location and mine one block:

```shell
$ ./regtest.sh mine 1
```

You should see your previous window with the `monitor` command update:

```shell
2021-03-19T17:01:39Z LOOP_OUT INITIATED 0.005 BTC - bcrt1qwgzsmag0579twr4d8hgfvarqxn27mdmdgfh7wc2hdlupsfqtxwyq5zltqn
2021-03-19T17:04:37Z LOOP_OUT PREIMAGE_REVEALED 0.005 BTC - bcrt1qwgzsmag0579twr4d8hgfvarqxn27mdmdgfh7wc2hdlupsfqtxwyq5zltqn
```

As soon as the `PREIMAGE_REVEALED` message appears, you know the HTLC was
published to the chain. Finish the process by mining yet another block (in the
second terminal window):

```shell
$ ./regtest.sh mine 1
```

Your `monitor` window should now show the completion of the swap:

```shell
2021-03-19T17:01:39Z LOOP_OUT INITIATED 0.005 BTC - bcrt1qwgzsmag0579twr4d8hgfvarqxn27mdmdgfh7wc2hdlupsfqtxwyq5zltqn
2021-03-19T17:04:37Z LOOP_OUT PREIMAGE_REVEALED 0.005 BTC - bcrt1qwgzsmag0579twr4d8hgfvarqxn27mdmdgfh7wc2hdlupsfqtxwyq5zltqn
2021-03-19T17:06:25Z LOOP_OUT SUCCESS 0.005 BTC - bcrt1qwgzsmag0579twr4d8hgfvarqxn27mdmdgfh7wc2hdlupsfqtxwyq5zltqn (cost: server 50, onchain 6687, offchain 0)
```

Congratulations, you just did a loop out!

# Loop in

Looping in is very similar but does the opposite: swap your on-chain balance for
off-chain (channel) balance:

```shell
$ ./regtest.sh loop in --amt 500000
Send on-chain:                             500000 sat
Receive off-chain:                         492279 sat
Estimated total fee:                         7721 sat

CONTINUE SWAP? (y/n): y
Swap initiated
ID:           d95167e33e79df292e5ffeda29d34614a5a087c9378ffae003b9a25bb0f1c2e4
HTLC address (P2WSH): bcrt1q4p0pead4tfepm683fff8fl8g3kpx8spjztuquu2sctfzed9rufls2z0g2f

Run `loop monitor` to monitor progress.


$ ./regtest.sh loop monitor
Note: offchain cost may report as 0 after loopd restart during swap
2021-03-19T17:17:13Z LOOP_IN HTLC_PUBLISHED 0.005 BTC - P2WSH: bcrt1q4p0pead4tfepm683fff8fl8g3kpx8spjztuquu2sctfzed9rufls2z0g2f
```

In your second terminal window, go ahead and mine a block:

```shell
$ ./regtest.sh mine 1
```

You should see your previous window with the `monitor` command update:

```shell
2021-03-19T17:17:13Z LOOP_IN HTLC_PUBLISHED 0.005 BTC - P2WSH: bcrt1q4p0pead4tfepm683fff8fl8g3kpx8spjztuquu2sctfzed9rufls2z0g2f
2021-03-19T17:18:38Z LOOP_IN INVOICE_SETTLED 0.005 BTC - P2WSH: bcrt1q4p0pead4tfepm683fff8fl8g3kpx8spjztuquu2sctfzed9rufls2z0g2f (cost: server -499929, onchain 7650, offchain 0)
```

After mining yet another block, the process should complete:

```shell
$ ./regtest.sh mine 1
```

```shell
2021-03-19T17:17:13Z LOOP_IN HTLC_PUBLISHED 0.005 BTC - P2WSH: bcrt1q4p0pead4tfepm683fff8fl8g3kpx8spjztuquu2sctfzed9rufls2z0g2f
2021-03-19T17:18:38Z LOOP_IN INVOICE_SETTLED 0.005 BTC - P2WSH: bcrt1q4p0pead4tfepm683fff8fl8g3kpx8spjztuquu2sctfzed9rufls2z0g2f (cost: server -499929, onchain 7650, offchain 0)
2021-03-19T17:19:21Z LOOP_IN SUCCESS 0.005 BTC - P2WSH: bcrt1q4p0pead4tfepm683fff8fl8g3kpx8spjztuquu2sctfzed9rufls2z0g2f (cost: server 71, onchain 7650, offchain 0)
```

# Static Address Loop In

Static Address Loop In is a new loop-in mode that, like Loop In, allows you to 
swap your on-chain balance for off-chain (channel) balance, but in contrast to 
the legacy loop-in, you can receive the off-chain balance instantly (after funds
were deposited to a static address).
To do so a two-step process is required, the setup and the swap phase.

Static addresses need version v0.2.0 or later of the Loop server image. An
earlier server knows only the client's root address, which the client does not
hand out, and refuses swaps and withdrawals of deposits to the addresses that
it does hand out. Pull the image again to update it, as shown above.

To create a static address, do the following:

```shell
$ ./regtest.sh loop static new --label savings

WARNING: Be aware that loosing your l402.token file in .loop under your home directory will take your ability to spend funds sent to the static address via loop-ins or withdrawals. You will have to wait until the deposit expires and your loop client sweeps the funds back to your lnd wallet. The deposit expiry could be months in the future.

CONTINUE WITH NEW ADDRESS? (y/n): y
{
    "address": "bcrt1pd2fpexktc9w5uaaju5a7zld6sdnqa3shj9qtsfk9k2rhz9g460lsdr5dex",
    "expiry": 4320,
    "label": "savings"
}
```

Every call creates a fresh address. The client builds each address itself from
a key of its own and a public key of the server: swaps and withdrawals need
both to sign, and once a deposit expires, the client can spend it alone. The
server only contributes its half. On the first call, the client sends the
server its public key and receives the server's public key and the expiry. It
combines both public keys and the expiry into its root address. Every address
the client hands out, the first one included, is derived locally from a fresh
key of the client and the server key and expiry of the root address. The label
is optional and only stored locally. `loop static deposit` creates an address
too, and prints the `lncli` command that funds it:

```shell
$ ./regtest.sh loop static deposit --amt 250000 --force

WARNING: Be aware that loosing your l402.token file in .loop under your home directory will take your ability to spend funds sent to the static address via loop-ins or withdrawals. You will have to wait until the deposit expires and your loop client sweeps the funds back to your lnd wallet. The deposit expiry could be months in the future.
To fund this address from lnd, run:
  lncli --network='regtest' sendcoins --addr='bcrt1pncmgyj2g4szlc8ta9966tjflc2khkez6e96nwfmjwknumzwpwa3szer9g7' --amt=250000 --min_confs=1
{
    "address": "bcrt1pncmgyj2g4szlc8ta9966tjflc2khkez6e96nwfmjwknumzwpwa3szer9g7",
    "expiry": 4320,
    "label": ""
}
```

`loop static listaddresses` lists all addresses, including the root address,
which `loop static summary` shows as `legacy_root_address`.

You can send funds to any of the addresses across different transactions. Each
transaction output to a static address is considered a deposit that can be
used individually or in combination with other deposits, also of other
addresses, to be swapped for an off-chain payment. Let's fund both addresses
and confirm the deposits:

```shell
$ ./regtest.sh lndclient sendcoins --addr bcrt1pd2fpexktc9w5uaaju5a7zld6sdnqa3shj9qtsfk9k2rhz9g460lsdr5dex --amt 250000 --min_confs 0 -f
{
    "txid": "0d379aeff141a23836eed0f0a3cc04da640a63e2f0eb411977421f7903f100ed"
}
$ ./regtest.sh lndclient sendcoins --addr bcrt1pncmgyj2g4szlc8ta9966tjflc2khkez6e96nwfmjwknumzwpwa3szer9g7 --amt 250000 --min_confs 0 -f
{
    "txid": "673f723e0b21e64f29b3ed54a688d9953c44de87e10afe09bd6acc3436f977d5"
}
$ ./regtest.sh mine 6
```

Let's list the deposits in the loop client. Each one names its address:

```shell
$ ./regtest.sh loop static listdeposits --filter deposited
{
    "filtered_deposits": [
        {
            "id": "93280396cd23ef34e6a30870dcd7e739f1f1e1377ea629e9531eca13ea8a0a5e",
            "state": "DEPOSITED",
            "outpoint": "673f723e0b21e64f29b3ed54a688d9953c44de87e10afe09bd6acc3436f977d5:1",
            "value": "250000",
            "confirmation_height": "183",
            "blocks_until_expiry": "4315",
            "swap_hash": "",
            "cost_onchain": "0",
            "cost_onchain_status": "ONCHAIN_COST_STATUS_PENDING",
            "static_address": "bcrt1pncmgyj2g4szlc8ta9966tjflc2khkez6e96nwfmjwknumzwpwa3szer9g7",
            "address_label": "",
            "funding_tx_label": "external"
        },
        {
            "id": "e828c5998e457b9474a5b27a3c3391e69533a3a58b65ff11a1ebe56dfafe2dbc",
            "state": "DEPOSITED",
            "outpoint": "0d379aeff141a23836eed0f0a3cc04da640a63e2f0eb411977421f7903f100ed:0",
            "value": "250000",
            "confirmation_height": "183",
            "blocks_until_expiry": "4315",
            "swap_hash": "",
            "cost_onchain": "0",
            "cost_onchain_status": "ONCHAIN_COST_STATUS_PENDING",
            "static_address": "bcrt1pd2fpexktc9w5uaaju5a7zld6sdnqa3shj9qtsfk9k2rhz9g460lsdr5dex",
            "address_label": "savings",
            "funding_tx_label": "external"
        }
    ]
}
```

These deposits can now be instantly swapped. Let's swap 400000 sat of the
two deposits. The remaining 100000 sat go to a fresh change address:

```shell
$ ./regtest.sh loop static in --utxo 0d379aeff141a23836eed0f0a3cc04da640a63e2f0eb411977421f7903f100ed:0 --utxo 673f723e0b21e64f29b3ed54a688d9953c44de87e10afe09bd6acc3436f977d5:1 --amt 400000 --fast
Previously deposited on-chain:             400000 sat
Receive off-chain:                         399500 sat
Estimated total fee:                          500 sat

CONTINUE SWAP? (y/n): y
{
    "swap_hash": "d0f4802679e8932d29772bd30c655aa66ab2755cdd720b45fc46a8ebc41d92f0",
    "state": "SignHtlcTx",
    "amount": "500000",
    "htlc_cltv": 1188,
    "quoted_swap_fee_satoshis": "500",
    "max_swap_fee_satoshis": "500",
    "initiation_height": 188,
    "protocol_version": "V0",
    "label": "",
    "initiator": "loop-cli",
    "payment_timeout_seconds": 60,
    "used_deposits": [
        ...
    ],
    "swap_amount": "400000",
    "change": "100000",
    "fast": true
}
```

`--fast` asks the server to publish the on-chain sweep of the deposits sooner,
for a higher fee, so that the change becomes available sooner. It requires a
change output. The Lightning payment does not wait for the sweep:
`loop static listswaps` shows that the swap succeeded at once. The sweep spends
the deposits and pays the change, and the regtest server publishes it at once
even without `--fast`. Once it confirms, the change is a new deposit, which
can be swapped like any other:

```shell
$ ./regtest.sh mine 6
$ ./regtest.sh loop static listdeposits --filter deposited
{
    "filtered_deposits": [
        {
            "id": "...",
            "state": "DEPOSITED",
            "outpoint": "3dd9fe79226a3be83d113a15dcb3979495ab21b9b678a7b29a736ef852dde05a:1",
            "value": "100000",
            ...
            "static_address": "bcrt1pm7ttfam8z06dny9vrjeuwsrnw7prau3vghhkyauy7qh6g2nggwpqm4uanp",
            "address_label": "savings",
            ...
        }
    ]
}
```

To swap all available deposits at once, here just the change, use `--all`
instead of `--utxo`. Without `--amt`, the swap spends them in full and leaves
no change, so `--fast` must be left out too:

```shell
$ ./regtest.sh loop static in --all
```

`loop static withdraw` sends deposits back to the lnd wallet, and with `--amt`
it also returns its change to a fresh change address.

For more information on the static address loop-in feature, see the 
https://docs.lightning.engineering/lightning-network-tools/loop/static-loop-in-addresses

# Using the Loop server in an existing setup

This `docker-compose` is only meant as a demo and quick start help. You can of
course also integrate the Loop server Docker image into your existing `regtest`
environment.

Simply pull the image and run it by pointing it to an existing `lnd` node and
to the RPC interface of a `bitcoind` node of the same `regtest` network:

```shell
$ docker pull lightninglabs/loopserver:latest
$ docker run -d \
    -p 11009:11009 \
    -v /some/dir/to/lnd:/root/.lnd \
    lightninglabs/loopserver:latest \
      daemon \
      --insecure \
      --maxamt=5000000 \
      --lnd.host=some-lnd-node:10009 \
      --lnd.macaroondir=/root/.lnd/data/chain/bitcoin/regtest \
      --lnd.tlspath=/root/.lnd/tls.cert \
      --bitcoin.host=some-bitcoind-node:18443 \
      --bitcoin.user=some-rpc-user \
      --bitcoin.password=some-rpc-password
```

An existing Loop client (`loopd`) can then be pointed to this server with:

```shell
$ loopd \
    --network=regtest \
    --debuglevel=debug \
    --server.host=localhost:11009 \
    --server.notls \
    --lnd.host=some-other-lnd-node:10009 \
    --lnd.macaroonpath=/root/.lnd/data/chain/bitcoin/regtest/admin.macaroon \
    --lnd.tlspath=/root/.lnd/tls.cert
```

`--insecure` makes the server serve plaintext gRPC, which the client accepts
with `--server.notls`. Without it, the server serves TLS with a self-signed
certificate, which is how Aperture connects to it in the `docker-compose`
environment above.

Also make sure you connect the Loop server and Loop client to a different `lnd`
node each since an `lnd` node cannot pay itself. Obviously there also need to be
some channels with enough liquidity between the server's and client's `lnd`
nodes (direct or indirect doesn't matter).
