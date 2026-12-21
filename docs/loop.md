## CLI interface - loop

control plane for your loopd.

Usage:

```bash
$ loop [GLOBAL FLAGS] [COMMAND] [COMMAND FLAGS] [ARGUMENTS...]
```

Global flags:

| Name                   | Description                                               | Type   |          Default value          |  Environment variables |
|------------------------|-----------------------------------------------------------|--------|:-------------------------------:|:----------------------:|
| `--rpcserver="…"`      | loopd daemon address host:port                            | string |        `localhost:11010`        |  `LOOPCLI_RPCSERVER`   |
| `--network="…"` (`-n`) | the network loop is running on e.g. mainnet, testnet, etc | string |            `mainnet`            |   `LOOPCLI_NETWORK`    |
| `--loopdir="…"`        | path to loop's base directory                             | string |            `~/.loop`            |   `LOOPCLI_LOOPDIR`    |
| `--tlscertpath="…"`    | path to loop's TLS certificate                            | string |   `~/.loop/mainnet/tls.cert`    |  `LOOPCLI_TLSCERTPATH` |
| `--macaroonpath="…"`   | path to macaroon file                                     | string | `~/.loop/mainnet/loop.macaroon` | `LOOPCLI_MACAROONPATH` |
| `--help` (`-h`)        | show help                                                 | bool   |             `false`             |         *none*         |
| `--version` (`-v`)     | print the version                                         | bool   |             `false`             |         *none*         |

### `asset` command

manage on-chain asset reservations.

Usage:

```bash
$ loop [GLOBAL FLAGS] asset [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description | Type | Default value |
|-----------------|-------------|------|:-------------:|
| `--help` (`-h`) | show help   | bool |    `false`    |

### `asset reservation` subcommand

buy and inspect asset reservations.

Usage:

```bash
$ loop [GLOBAL FLAGS] asset reservation [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description | Type | Default value |
|-----------------|-------------|------|:-------------:|
| `--help` (`-h`) | show help   | bool |    `false`    |

### `asset reservation discoverassets` subcommand

list assets offered for reservation.

Usage:

```bash
$ loop [GLOBAL FLAGS] asset reservation discoverassets [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description | Type | Default value |
|-----------------|-------------|------|:-------------:|
| `--help` (`-h`) | show help   | bool |    `false`    |

### `asset reservation buy` subcommand

quote, approve, and buy a reservation.

Usage:

```bash
$ loop [GLOBAL FLAGS] asset reservation buy [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name                    | Description                                                  | Type   | Default value |
|-------------------------|--------------------------------------------------------------|--------|:-------------:|
| `--asset_id="…"`        | require this exact issuance on chain and on Lightning        | string |
| `--group_key="…"`       | accept a fungible member of this compressed group key        | string |
| `--amt="…"`             | asset amount in indivisible units                            | uint   |      `0`      |
| `--reservation_id="…"`  | resume this purchase ID                                      | string |
| `--yes`                 | approve the displayed terms without a prompt                 | bool   |    `false`    |
| `--skip_probe`          | skip probing and buy without a successful main-payment probe | bool   |    `false`    |
| `--max_routing_fee="…"` | maximum prepay routing fee in satoshis                       | uint   |      `0`      |
| `--help` (`-h`)         | show help                                                    | bool   |    `false`    |

### `asset reservation list` subcommand

list saved purchases.

Usage:

```bash
$ loop [GLOBAL FLAGS] asset reservation list [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description                                                        | Type   | Default value |
|-----------------|--------------------------------------------------------------------|--------|:-------------:|
| `--help` (`-h`) | show help                                                          | bool   |    `false`    |
| `--state="…"`   | filter by one client state (for example Ready)                     | string |
| `--active_only` | exclude Canceled and Expired; include Ready and NeedAdminAttention | bool   |    `false`    |

### `asset reservation get` subcommand

show a reservation by outpoint.

Usage:

```bash
$ loop [GLOBAL FLAGS] asset reservation get [COMMAND FLAGS] txid:vout
```

The following flags are supported:

| Name                   | Description                        | Type   | Default value |
|------------------------|------------------------------------|--------|:-------------:|
| `--reservation_id="…"` | identify a purchase before funding | string |
| `--help` (`-h`)        | show help                          | bool   |    `false`    |

### `out` command

perform an off-chain to on-chain swap (looping out).

Attempts to loop out the target amount into either the backing lnd's 	wallet, or a targeted address.  	The amount is to be specified in satoshis.  	Optionally a BASE58/bech32 encoded bitcoin destination address may be 	specified. If not specified, a new wallet address will be generated.

Usage:

```bash
$ loop [GLOBAL FLAGS] out [COMMAND FLAGS] amt [addr]
```

The following flags are supported:

| Name                         | Description                                                                                                                                                                                                                                                                    | Type     | Default value |
|------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|:-------------:|
| `--addr="…"`                 | the optional address that the looped out funds should be sent to, if let blank the funds will go to lnd's wallet                                                                                                                                                               | string   |
| `--account="…"`              | the name of the account to generate a new address from. You can list the names of valid accounts in your backing lnd instance with "lncli wallet accounts list"                                                                                                                | string   |
| `--account_addr_type="…"`    | the address type of the extended public key specified in account. Currently only pay-to-taproot-pubkey(p2tr) is supported                                                                                                                                                      | string   |    `p2tr`     |
| `--amt="…"`                  | the amount in satoshis to loop out. To check for the minimum and maximum amounts to loop out please consult "loop terms"                                                                                                                                                       | uint     |      `0`      |
| `--htlc_confs="…"`           | the number of confirmations (in blocks) that we require for the htlc extended by the server before we reveal the preimage                                                                                                                                                      | uint     |      `1`      |
| `--conf_target="…"`          | the number of blocks from the swap initiation height that the on-chain HTLC should be swept within                                                                                                                                                                             | uint     |      `9`      |
| `--max_swap_routing_fee="…"` | the max off-chain swap routing fee in satoshis, if not specified, a default max fee will be used                                                                                                                                                                               | int      |      `0`      |
| `--fast`                     | indicate you want to swap immediately, paying potentially a higher fee. If not set the swap server might choose to wait up to 30 minutes before publishing the swap HTLC on-chain, to save on its chain fees. Not setting this flag therefore might result in a lower swap fee | bool     |    `false`    |
| `--payment_timeout="…"`      | the timeout for each individual off-chain payment attempt. If not set, the default timeout of 1 hour will be used. As the payment might be retried, the actual total time may be longer                                                                                        | duration |     `0s`      |
| `--asset_id="…"`             | the asset ID of the asset to loop out, if this is set, the loop daemon will require a connection to a taproot assets daemon                                                                                                                                                    | string   |
| `--asset_edge_node="…"`      | the pubkey of the edge node of the asset to loop out, this is required if the taproot assets daemon has multiple channels of the given asset id with different edge nodes                                                                                                      | string   |
| `--force`                    | Assumes yes during confirmation. Using this option will result in an immediate swap                                                                                                                                                                                            | bool     |    `false`    |
| `--label="…"`                | an optional label for this swap, limited to 500 characters. The label may not start with our reserved prefix: [reserved]                                                                                                                                                       | string   |
| `--verbose` (`-v`)           | show expanded details                                                                                                                                                                                                                                                          | bool     |    `false`    |
| `--channel="…"`              | the comma-separated list of short channel IDs of the channels to loop out                                                                                                                                                                                                      | string   |
| `--help` (`-h`)              | show help                                                                                                                                                                                                                                                                      | bool     |    `false`    |

### `out sweephtlc` subcommand

sweep an HTLC output using a preimage or cooperation.

Supplying any stateless-recovery flag selects stateless recovery mode. Both public keys, the preimage, CLTV expiry, and swap initiation height must then be supplied. In this mode, Loop reconstructs a protocol-11 Loop Out HTLC without querying its swap database. It verifies the reconstructed address against the requested address and the actual on-chain output, then asks lnd to sign using the client public key. If signing fails or the signature does not verify, Loop scans the configured number of keys in key family 99 and retries with the recovered key locator. The cooperative option instead requests a MuSig2 server signature and spends via the Taproot key path. Stateless cooperative recovery also requires the swap invoice payment address. Without stateless-recovery flags, Loop uses its swap database and waits until the HTLC has the swap's stored number of confirmations before it sweeps.

Usage:

```bash
$ loop [GLOBAL FLAGS] out sweephtlc [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name                     | Description                                                                   | Type   | Default value |
|--------------------------|-------------------------------------------------------------------------------|--------|:-------------:|
| `--outpoint="…"`         | htlc outpoint to sweep (format: txid:vout)                                    | string |
| `--htlcaddr="…"`         | htlc address corresponding to the outpoint                                    | string |
| `--feerate="…"`          | fee rate to use in sat/vbyte                                                  | uint   |      `0`      |
| `--destaddr="…"`         | optional destination address; defaults to a new wallet address                | string |
| `--preimage="…"`         | optional preimage hex to override stored swap preimage                        | string |
| `--serverpubkey="…"`     | compressed server HTLC public key; enables stateless recovery mode            | string |
| `--clientpubkey="…"`     | compressed client HTLC public key; enables stateless recovery mode            | string |
| `--cltvexpiry="…"`       | absolute HTLC CLTV expiry for stateless recovery                              | int    |      `0`      |
| `--initiationheight="…"` | block height at which the swap was initiated; required for stateless recovery | int    |      `0`      |
| `--keyscanlimit="…"`     | maximum family-99 keys to scan; zero uses loopd's default                     | uint   |      `0`      |
| `--cooperative`          | request a cooperative MuSig2 key-path sweep                                   | bool   |    `false`    |
| `--paymentaddr="…"`      | swap invoice payment address; required for stateless cooperative recovery     | string |
| `--publish`              | publish the sweep transaction immediately                                     | bool   |    `false`    |
| `--help` (`-h`)          | show help                                                                     | bool   |    `false`    |

### `in` command

perform an on-chain to off-chain swap (loop in).

Send the amount in satoshis specified by the amt argument  		off-chain. 		 		By default the swap client will create and broadcast the  		on-chain htlc. The fee priority of this transaction can  		optionally be set using the conf_target flag.   		The external flag can be set to publish the on chain htlc  		independently. Note that this flag cannot be set with the  		conf_target flag.

Usage:

```bash
$ loop [GLOBAL FLAGS] in [COMMAND FLAGS] amt
```

The following flags are supported:

| Name                | Description                                                                                                              | Type   | Default value |
|---------------------|--------------------------------------------------------------------------------------------------------------------------|--------|:-------------:|
| `--amt="…"`         | the amount in satoshis to loop in. To check for the minimum and maximum amounts to loop in please consult "loop terms"   | uint   |      `0`      |
| `--external`        | expect htlc to be published externally                                                                                   | bool   |    `false`    |
| `--conf_target="…"` | the target number of blocks the on-chain htlc broadcast by the swap client should confirm within                         | uint   |      `0`      |
| `--last_hop="…"`    | the pubkey of the last hop to use for this swap                                                                          | string |
| `--label="…"`       | an optional label for this swap, limited to 500 characters. The label may not start with our reserved prefix: [reserved] | string |
| `--force`           | Assumes yes during confirmation. Using this option will result in an immediate swap                                      | bool   |    `false`    |
| `--verbose` (`-v`)  | show expanded details                                                                                                    | bool   |    `false`    |
| `--route_hints="…"` | a JSON array of route hints that can each be individually used to assist in reaching the invoice's destination           | string |
| `--private`         | generates and passes routehints. Should be used if the connected node is only reachable via private channels             | bool   |    `false`    |
| `--help` (`-h`)     | show help                                                                                                                | bool   |    `false`    |

### `terms` command

Display the current swap terms imposed by the server.

Usage:

```bash
$ loop [GLOBAL FLAGS] terms [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description | Type | Default value |
|-----------------|-------------|------|:-------------:|
| `--help` (`-h`) | show help   | bool |    `false`    |

### `monitor` command

monitor progress of any active swaps.

Allows the user to monitor progress of any active swaps.

Usage:

```bash
$ loop [GLOBAL FLAGS] monitor [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description | Type | Default value |
|-----------------|-------------|------|:-------------:|
| `--help` (`-h`) | show help   | bool |    `false`    |

### `quote` command

get a quote for the cost of a swap.

Usage:

```bash
$ loop [GLOBAL FLAGS] quote [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description | Type | Default value |
|-----------------|-------------|------|:-------------:|
| `--help` (`-h`) | show help   | bool |    `false`    |

### `quote in` subcommand

get a quote for the cost of a loop in swap.

Allows to determine the cost of a swap up front.Either specify an amount or deposit outpoints.

Usage:

```bash
$ loop [GLOBAL FLAGS] quote in [COMMAND FLAGS] amt
```

The following flags are supported:

| Name                     | Description                                                                                                                                                                                                    | Type   | Default value |
|--------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|--------|:-------------:|
| `--last_hop="…"`         | the pubkey of the last hop to use for the quote                                                                                                                                                                | string |
| `--conf_target="…"`      | the target number of blocks the on-chain htlc broadcast by the swap client should confirm within                                                                                                               | uint   |      `0`      |
| `--verbose` (`-v`)       | show expanded details                                                                                                                                                                                          | bool   |    `false`    |
| `--private`              | generates and passes routehints. Should be used if the connected node is only reachable via private channels                                                                                                   | bool   |    `false`    |
| `--route_hints="…"`      | a JSON array of route hints that can each be individually used to assist in reaching the invoice's destination                                                                                                 | string |
| `--deposit_outpoint="…"` | one or more static address deposit outpoints to quote for. Deposit outpoints are not to be used in combination with an amount. Eachadditional outpoint can be added by specifying --deposit_outpoint tx_id:idx | string |     `[]`      |
| `--help` (`-h`)          | show help                                                                                                                                                                                                      | bool   |    `false`    |

### `quote out` subcommand

get a quote for the cost of a loop out swap.

Allows to determine the cost of a swap up front.

Usage:

```bash
$ loop [GLOBAL FLAGS] quote out [COMMAND FLAGS] amt
```

The following flags are supported:

| Name                | Description                                                                                                                                                                                                                                                      | Type | Default value |
|---------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------|:-------------:|
| `--conf_target="…"` | the number of blocks from the swap initiation height that the on-chain HTLC should be swept within in a Loop Out                                                                                                                                                 | uint |      `9`      |
| `--fast`            | Indicate you want to swap immediately, paying potentially a higher fee. If not set the swap server might choose to wait up to 30 minutes before publishing the swap HTLC on-chain, to save on chain fees. Not setting this flag might result in a lower swap fee | bool |    `false`    |
| `--verbose` (`-v`)  | show expanded details                                                                                                                                                                                                                                            | bool |    `false`    |
| `--help` (`-h`)     | show help                                                                                                                                                                                                                                                        | bool |    `false`    |

### `listauth` command

list all L402 tokens.

Shows a list of all L402 tokens that loopd has paid for.

Usage:

```bash
$ loop [GLOBAL FLAGS] listauth [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description | Type | Default value |
|-----------------|-------------|------|:-------------:|
| `--help` (`-h`) | show help   | bool |    `false`    |

### `fetchl402` command

fetches a new L402 authentication token from the server.

Fetches a new L402 authentication token from the server. This token is required to listen to notifications from the server, such as reservation notifications. If a L402 is already present in the store, this command is a no-op.

Usage:

```bash
$ loop [GLOBAL FLAGS] fetchl402 [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description | Type | Default value |
|-----------------|-------------|------|:-------------:|
| `--help` (`-h`) | show help   | bool |    `false`    |

### `listswaps` command

list traditional Loop In and Loop Out swaps.

Lists traditional Loop In and Loop Out swaps that are currently stored in the database. Static address loop-ins are not included; use `loop static listswaps` to view them.

Usage:

```bash
$ loop [GLOBAL FLAGS] listswaps [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name                  | Description                                                               | Type   | Default value |
|-----------------------|---------------------------------------------------------------------------|--------|:-------------:|
| `--loop_out_only`     | only list swaps that are loop out swaps                                   | bool   |    `false`    |
| `--loop_in_only`      | only list swaps that are loop in swaps                                    | bool   |    `false`    |
| `--pending_only`      | only list pending swaps                                                   | bool   |    `false`    |
| `--label="…"`         | only list swaps with the given label                                      | string |
| `--channel="…"`       | the comma-separated list of short channel IDs of the channels to loop out | string |
| `--last_hop="…"`      | the pubkey of the last hop to use for this swap                           | string |
| `--max_swaps="…"`     | Max number of swaps to return after filtering                             | uint   |      `0`      |
| `--start_time_ns="…"` | Unix timestamp in nanoseconds to select swaps initiated after this time   | int    |      `0`      |
| `--help` (`-h`)       | show help                                                                 | bool   |    `false`    |

### `swapinfo` command

show the status of a traditional swap.

Shows the status of a traditional Loop In or Loop Out swap currently stored in the database. Static address loop-ins must be viewed with `loop static listswaps`; there is no generic per-swap static lookup command.

Usage:

```bash
$ loop [GLOBAL FLAGS] swapinfo [COMMAND FLAGS] id
```

The following flags are supported:

| Name            | Description        | Type | Default value |
|-----------------|--------------------|------|:-------------:|
| `--id="…"`      | the ID of the swap | uint |      `0`      |
| `--help` (`-h`) | show help          | bool |    `false`    |

### `getparams` command

show liquidity manager parameters.

Displays the current set of parameters that are set for the liquidity manager.

Usage:

```bash
$ loop [GLOBAL FLAGS] getparams [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description | Type | Default value |
|-----------------|-------------|------|:-------------:|
| `--help` (`-h`) | show help   | bool |    `false`    |

### `setrule` command

set liquidity manager rule for a channel/peer.

Update or remove the liquidity rule for a channel/peer.

Usage:

```bash
$ loop [GLOBAL FLAGS] setrule [COMMAND FLAGS] {shortchanid | peerpubkey}
```

The following flags are supported:

| Name                       | Description                                                                                                            | Type   | Default value |
|----------------------------|------------------------------------------------------------------------------------------------------------------------|--------|:-------------:|
| `--type="…"`               | the type of swap to perform, set to 'out' for acquiring inbound liquidity or 'in' for acquiring outbound liquidity     | string |     `out`     |
| `--incoming_threshold="…"` | the minimum percentage of incoming liquidity to total capacity beneath which to recommend loop out to acquire incoming | int    |      `0`      |
| `--outgoing_threshold="…"` | the minimum percentage of outbound liquidity that we do not want to drop below                                         | int    |      `0`      |
| `--clear`                  | remove the rule currently set for the channel/peer                                                                     | bool   |    `false`    |
| `--help` (`-h`)            | show help                                                                                                              | bool   |    `false`    |

### `suggestswaps` command

show a list of suggested swaps.

Displays a list of suggested swaps that aim to obtain the liquidity balance as specified by the rules set in the liquidity manager.

Usage:

```bash
$ loop [GLOBAL FLAGS] suggestswaps [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description | Type | Default value |
|-----------------|-------------|------|:-------------:|
| `--help` (`-h`) | show help   | bool |    `false`    |

### `setparams` command

update the parameters set for the liquidity manager.

Updates the parameters set for the liquidity manager. Note the parameters are persisted in db to save the trouble of setting them again upon loopd restart. To get the defaultvalues, use `getparams` before any `setparams`.

Usage:

```bash
$ loop [GLOBAL FLAGS] setparams [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name                              | Description                                                                                                                                                                                                                                                                                  | Type     | Default value |
|-----------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|:-------------:|
| `--sweeplimit="…"`                | the limit placed on our estimated sweep fee in sat/vByte                                                                                                                                                                                                                                     | int      |      `0`      |
| `--feepercent="…"`                | the maximum percentage of swap amount to be used across all fee categories                                                                                                                                                                                                                   | float    |      `0`      |
| `--maxswapfee="…"`                | the maximum percentage of swap volume we are willing to pay in server fees                                                                                                                                                                                                                   | float    |      `0`      |
| `--maxroutingfee="…"`             | the maximum percentage of off-chain payment volume that we are willing to pay in routingfees                                                                                                                                                                                                 | float    |      `0`      |
| `--maxprepayfee="…"`              | the maximum percentage of off-chain prepay volume that we are willing to pay in routing fees                                                                                                                                                                                                 | float    |      `0`      |
| `--maxprepay="…"`                 | the maximum no-show (prepay) in satoshis that swap suggestions should be limited to                                                                                                                                                                                                          | uint     |      `0`      |
| `--maxminer="…"`                  | the maximum miner fee in satoshis that swap suggestions should be limited to                                                                                                                                                                                                                 | uint     |      `0`      |
| `--sweepconf="…"`                 | the number of blocks from htlc height that swap suggestion sweeps should target, used to estimate max miner fee                                                                                                                                                                              | int      |      `0`      |
| `--failurebackoff="…"`            | the amount of time, in seconds, that should pass before a channel that previously had a failed swap will be included in suggestions                                                                                                                                                          | uint     |      `0`      |
| `--autoloop`                      | set to true to enable automated dispatch of swaps, limited to the budget set by autobudget                                                                                                                                                                                                   | bool     |    `false`    |
| `--destaddr="…"`                  | custom address to be used as destination for autoloop loop out, set to "default" in order to revert to default behavior                                                                                                                                                                      | string   |
| `--account="…"`                   | the name of the account to generate a new address from. You can list the names of valid accounts in your backing lnd instance with "lncli wallet accounts list"                                                                                                                              | string   |
| `--account_addr_type="…"`         | the address type of the extended public key specified in account. Currently only pay-to-taproot-pubkey(p2tr) is supported                                                                                                                                                                    | string   |    `p2tr`     |
| `--autobudget="…"`                | the maximum amount of fees in satoshis that automatically dispatched loop out swaps may spend                                                                                                                                                                                                | uint     |      `0`      |
| `--autobudgetrefreshperiod="…"`   | the time period over which the automated loop budget is refreshed                                                                                                                                                                                                                            | duration |     `0s`      |
| `--autoinflight="…"`              | the maximum number of automatically dispatched swaps that we allow to be in flight                                                                                                                                                                                                           | uint     |      `0`      |
| `--minamt="…"`                    | the minimum amount in satoshis that the autoloop client will dispatch per-swap                                                                                                                                                                                                               | uint     |      `0`      |
| `--maxamt="…"`                    | the maximum amount in satoshis that the autoloop client will dispatch per-swap                                                                                                                                                                                                               | uint     |      `0`      |
| `--htlc_conf="…"`                 | the confirmation target for loop in on-chain htlcs                                                                                                                                                                                                                                           | int      |      `0`      |
| `--loopout_htlc_confs="…"`        | the number of confirmations (in blocks) that autoloop requires for the htlc of a loop out before it reveals the preimage, at most 6                                                                                                                                                          | int      |      `1`      |
| `--loopinsource="…"`              | the loop-in source to use for autoloop rules: wallet or static-address. Static-address requires loopd --experimental                                                                                                                                                                         | string   |
| `--easyautoloop`                  | set to true to enable easy autoloop, which will automatically dispatch swaps in order to meet the target local balance                                                                                                                                                                       | bool     |    `false`    |
| `--localbalancesat="…"`           | the target size of total local balance in satoshis, used by easy autoloop                                                                                                                                                                                                                    | uint     |      `0`      |
| `--easyautoloop_excludepeer="…"`  | list of peer pubkeys (hex) to exclude from easy autoloop channel selection; repeat --easyautoloop_excludepeer for multiple peers                                                                                                                                                             | string   |     `[]`      |
| `--easyatutoloop_includeallpeers` | include all peers back into easy autoloop by clearing the exclusion list. It cannot be combined with --easyautoloop_excludepeer                                                                                                                                                              | bool     |    `false`    |
| `--asset_easyautoloop`            | set to true to enable asset easy autoloop, which will automatically dispatch asset swaps in order to meet the target local balance                                                                                                                                                           | bool     |    `false`    |
| `--asset_id="…"`                  | If set to a valid asset ID, the easyautoloop and localbalancesat flags will be set for the specified asset                                                                                                                                                                                   | string   |
| `--asset_localbalance="…"`        | the target size of total local balance in asset units, used by asset easy autoloop                                                                                                                                                                                                           | uint     |      `0`      |
| `--fast`                          | if set new swaps are expected to be published immediately, paying a potentially higher fee. If not set the swap server might choose to wait up to 30 minutes before publishing swap HTLCs on-chain, to save on chain fees. Not setting this flag therefore might result in a lower swap fees | bool     |    `false`    |
| `--help` (`-h`)                   | show help                                                                                                                                                                                                                                                                                    | bool     |    `false`    |

### `getinfo` command

show general information about the loop daemon.

Displays general information about the daemon like current version, connection parameters and basic swap information.

Usage:

```bash
$ loop [GLOBAL FLAGS] getinfo [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description | Type | Default value |
|-----------------|-------------|------|:-------------:|
| `--help` (`-h`) | show help   | bool |    `false`    |

### `abandonswap` command

abandon a swap with a given swap hash.

This command overrides the database and abandons a swap with a given swap hash.  !!! This command might potentially lead to loss of funds if it is applied to swaps that are still waiting for pending user funds. Before executing this command make sure that no funds are locked by the swap.

Usage:

```bash
$ loop [GLOBAL FLAGS] abandonswap [COMMAND FLAGS] ID
```

The following flags are supported:

| Name                       | Description                                                                                                        | Type | Default value |
|----------------------------|--------------------------------------------------------------------------------------------------------------------|------|:-------------:|
| `--i_know_what_i_am_doing` | Specify this flag if you made sure that you read and understood the following consequence of applying this command | bool |    `false`    |
| `--help` (`-h`)            | show help                                                                                                          | bool |    `false`    |

### `reservations` command (aliases: `r`)

manage reservations.

With loopd running, you can use this command to manage your 		reservations. Reservations are 2-of-2 multisig utxos that 		the loop server can open to clients. The reservations are used 		to enable instant swaps.

Usage:

```bash
$ loop [GLOBAL FLAGS] reservations [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description | Type | Default value |
|-----------------|-------------|------|:-------------:|
| `--help` (`-h`) | show help   | bool |    `false`    |

### `reservations list` subcommand (aliases: `l`)

list all reservations.

List all reservations.

Usage:

```bash
$ loop [GLOBAL FLAGS] reservations list [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description | Type | Default value |
|-----------------|-------------|------|:-------------:|
| `--help` (`-h`) | show help   | bool |    `false`    |

### `instantout` command

perform an instant off-chain to on-chain swap (looping out).

Attempts to instantly loop out into the backing lnd's wallet. The amount 	will be chosen via the cli.

Usage:

```bash
$ loop [GLOBAL FLAGS] instantout [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description                                                                                                      | Type   | Default value |
|-----------------|------------------------------------------------------------------------------------------------------------------|--------|:-------------:|
| `--channel="…"` | the comma-separated list of short channel IDs of the channels to loop out                                        | string |
| `--addr="…"`    | the optional address that the looped out funds should be sent to, if let blank the funds will go to lnd's wallet | string |
| `--help` (`-h`) | show help                                                                                                        | bool   |    `false`    |

### `listinstantouts` command

list all instant out swaps.

List all instant out swaps.

Usage:

```bash
$ loop [GLOBAL FLAGS] listinstantouts [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description | Type | Default value |
|-----------------|-------------|------|:-------------:|
| `--help` (`-h`) | show help   | bool |    `false`    |

### `stop` command

stop the loop daemon.

Requests loopd to perform a graceful shutdown.

Usage:

```bash
$ loop [GLOBAL FLAGS] stop [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description                       | Type | Default value |
|-----------------|-----------------------------------|------|:-------------:|
| `--wait`        | wait until loopd fully shuts down | bool |    `false`    |
| `--help` (`-h`) | show help                         | bool |    `false`    |

### `static` command (aliases: `s`)

perform on-chain to off-chain swaps using static addresses.

Usage:

```bash
$ loop [GLOBAL FLAGS] static [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description | Type | Default value |
|-----------------|-------------|------|:-------------:|
| `--help` (`-h`) | show help   | bool |    `false`    |

### `static new` subcommand (aliases: `n`)

Create a new static loop in address.

Creates a fresh static loop in address every time. --label sets local 	address metadata, not the funding transaction label. On a fresh installation, 	loopd creates the static-address root lazily when the first address is 	requested; startup alone does not create an address. Funds sent to the address 	will be locked by a 2:2 multisig between us and the loop server, or a timeout 	path that we can sweep once it opens up. The funds can either be cooperatively 	spent with a signature from the server or looped in.

Usage:

```bash
$ loop [GLOBAL FLAGS] static new [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description                                     | Type   | Default value |
|-----------------|-------------------------------------------------|--------|:-------------:|
| `--label="…"`   | an optional local label for this static address | string |
| `--help` (`-h`) | show help                                       | bool   |    `false`    |

### `static deposit` subcommand

Create an address and print an lncli command to fund it.

Creates a new static loop in address and prints an lncli sendcoins command 	for manual funding. No wallet transaction is created or broadcast. If no 	amount is specified, replace AMOUNT_SAT in the printed command.

Usage:

```bash
$ loop [GLOBAL FLAGS] static deposit [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name                            | Description                                                                                                                                                                                                                                                                                                              | Type   |  Default value  |
|---------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|--------|:---------------:|
| `--amt="…"`                     | the number of bitcoin denominated in satoshis to send to the new static address                                                                                                                                                                                                                                          | int    |       `0`       |
| `--sweepall`                    | if set, then the amount field should be unset. This indicates that the wallet will attempt to sweep all outputs within the wallet or all funds in selected utxos (when supplied) to the new static address                                                                                                               | bool   |     `false`     |
| `--conf_target="…"`             | (optional) the number of blocks that the funding transaction should confirm in, will be used for fee estimation                                                                                                                                                                                                          | int    |       `0`       |
| `--sat_per_vbyte="…"`           | (optional) a manual fee expressed in sat/vbyte that should be used when crafting the funding transaction                                                                                                                                                                                                                 | uint   |       `0`       |
| `--min_confs="…"`               | (optional) the minimum number of confirmations each one of your outputs used for the funding transaction must satisfy                                                                                                                                                                                                    | uint   |       `1`       |
| `--force` (`-f`)                | skip the new-address warning acknowledgement; only print the funding command                                                                                                                                                                                                                                             | bool   |     `false`     |
| `--coin_selection_strategy="…"` | (optional) the strategy to use for selecting coins. Possible values are 'largest', 'random', or 'global-config'. If either 'largest' or 'random' is specified, it will override the globally configured strategy in lnd.conf                                                                                             | string | `global-config` |
| `--utxo="…"`                    | a utxo specified as outpoint(tx:idx) which will be used as input for the funding transaction. This flag can be repeatedly used to specify multiple utxos as inputs. The selected utxos can either be entirely spent by specifying the sweepall flag or a specified amount can be spent in the utxos through the amt flag | string |      `[]`       |
| `--label="…"`                   | (optional) a label for the funding transaction                                                                                                                                                                                                                                                                           | string |
| `--help` (`-h`)                 | show help                                                                                                                                                                                                                                                                                                                | bool   |     `false`     |

### `static updatelabel` subcommand

Update the label for a static address.

Updates the local label for a static address. Use --clear to remove the label without relying on shell-specific empty-string arguments.

Usage:

```bash
$ loop [GLOBAL FLAGS] static updatelabel [COMMAND FLAGS] <static_address> <label> | <static_address> --clear
```

The following flags are supported:

| Name            | Description                    | Type | Default value |
|-----------------|--------------------------------|------|:-------------:|
| `--clear`       | clear the static address label | bool |    `false`    |
| `--help` (`-h`) | show help                      | bool |    `false`    |

### `static listunspent` subcommand (aliases: `l`)

List unspent static address outputs.

List all unspent static address outputs.

Usage:

```bash
$ loop [GLOBAL FLAGS] static listunspent [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name              | Description                                                            | Type | Default value |
|-------------------|------------------------------------------------------------------------|------|:-------------:|
| `--min_confs="…"` | The minimum amount of confirmations an output should have to be listed | int  |      `0`      |
| `--max_confs="…"` | The maximum number of confirmations an output could have to be listed  | int  |      `0`      |
| `--help` (`-h`)   | show help                                                              | bool |    `false`    |

### `static listaddresses` subcommand

List all saved static addresses, including unfunded addresses.

Usage:

```bash
$ loop [GLOBAL FLAGS] static listaddresses [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name                 | Description                                                                                                                                                                                                                                                                                                                               | Type   | Default value |
|----------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|--------|:-------------:|
| `--label="…"`        | match an exact, case-sensitive address label. Repeat to match any label. Commas are literal and an empty label matches unlabeled addresses                                                                                                                                                                                                | string |     `[]`      |
| `--include-deposits` | include visible deposits for each address, optionally limited by --filter. With --filter, addresses with no matching deposits are left out                                                                                                                                                                                                | bool   |    `false`    |
| `--filter="…"`       | specify a filter to only display deposits in the specified state. Leaving out the filter returns all deposits. The state can be one of the following:  deposited withdrawing withdrawn looping_in looped_in opening_channel channel_published publish_expired_deposit sweep_htlc_timeout htlc_timeout_swept wait_for_expiry_sweep expired | string |
| `--help` (`-h`)      | show help                                                                                                                                                                                                                                                                                                                                 | bool   |    `false`    |

### `static listdeposits` subcommand

Displays static address deposits. A filter can be applied to only show deposits in a specific state.

Usage:

```bash
$ loop [GLOBAL FLAGS] static listdeposits [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description                                                                                                                                                                                                                                                                                                                               | Type   | Default value |
|-----------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|--------|:-------------:|
| `--filter="…"`  | specify a filter to only display deposits in the specified state. Leaving out the filter returns all deposits. The state can be one of the following:  deposited withdrawing withdrawn looping_in looped_in opening_channel channel_published publish_expired_deposit sweep_htlc_timeout htlc_timeout_swept wait_for_expiry_sweep expired | string |
| `--help` (`-h`) | show help                                                                                                                                                                                                                                                                                                                                 | bool   |    `false`    |

### `static listwithdrawals` subcommand

Display a summary of past withdrawals.

Usage:

```bash
$ loop [GLOBAL FLAGS] static listwithdrawals [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description | Type | Default value |
|-----------------|-------------|------|:-------------:|
| `--help` (`-h`) | show help   | bool |    `false`    |

### `static listswaps` subcommand

Shows a list of static address swaps.

Usage:

```bash
$ loop [GLOBAL FLAGS] static listswaps [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description | Type | Default value |
|-----------------|-------------|------|:-------------:|
| `--help` (`-h`) | show help   | bool |    `false`    |

### `static withdraw` subcommand (aliases: `w`)

Withdraw from static address deposits.

Withdraws from all or selected static address deposits by sweeping them 	to the internal wallet or an external address.

Usage:

```bash
$ loop [GLOBAL FLAGS] static withdraw [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name                     | Description                                                                                                               | Type   | Default value |
|--------------------------|---------------------------------------------------------------------------------------------------------------------------|--------|:-------------:|
| `--utxo="…"`             | specify utxos as outpoints(tx:idx) which willbe withdrawn                                                                 | string |     `[]`      |
| `--all`                  | withdraws all static address deposits                                                                                     | bool   |    `false`    |
| `--dest_addr="…"`        | the optional address that the withdrawn funds should be sent to, if let blank the funds will go to lnd's wallet           | string |
| `--sat_per_vbyte="…"`    | (optional) a manual fee expressed in sat/vbyte that should be used when crafting the transaction                          | uint   |      `0`      |
| `--amt="…"` (`--amount`) | the number of satoshis that should be withdrawn from the selected deposits. The change is sent back to the static address | uint   |      `0`      |
| `--help` (`-h`)          | show help                                                                                                                 | bool   |    `false`    |

### `static summary` subcommand (aliases: `s`)

Display a summary of static address related information.

Displays various static address related information about deposits, 	withdrawals, swaps and channel openings. The legacy_root_address field is 	the legacy/root address, not the current receive address. 	Use "loop static new" to derive a new receive address. The RPC retains the 	deprecated static_address field name for compatibility.

Usage:

```bash
$ loop [GLOBAL FLAGS] static summary [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name            | Description | Type | Default value |
|-----------------|-------------|------|:-------------:|
| `--help` (`-h`) | show help   | bool |    `false`    |

### `static in` subcommand

Loop in funds from static address deposits.

Requests a loop-in swap based on static address deposits. After the 	creation of a static address funds can be sent to it. Once the funds are 	confirmed on-chain they can be swapped instantaneously. If deposited 	funds are not needed they can we withdrawn back to the local lnd wallet.

Usage:

```bash
$ loop [GLOBAL FLAGS] static in [COMMAND FLAGS] [amt] [--all | --utxo xxx:xx]
```

The following flags are supported:

| Name                     | Description                                                                                                                                                                                           | Type     | Default value |
|--------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|:-------------:|
| `--utxo="…"`             | specify the utxos of deposits as outpoints(tx:idx) that should be looped in                                                                                                                           | string   |     `[]`      |
| `--all`                  | loop in all static address deposits                                                                                                                                                                   | bool     |    `false`    |
| `--payment_timeout="…"`  | the maximum time in seconds that the server is allowed to take for the swap payment. The client can retry the swap with adjusted parameters after the payment timed out                               | duration |     `0s`      |
| `--amt="…"` (`--amount`) | the number of satoshis that should be swapped from the selected deposits. If thereis change it is sent back to the static address                                                                     | uint     |      `0`      |
| `--fast`                 | pay a higher fee to receive change sooner (requires a change output)                                                                                                                                  | bool     |    `false`    |
| `--max_swap_fee_sat="…"` | the maximum swap fee in satoshis. If set, the swap is rejected when the quoted fee exceeds this cap. The maximum allowed value is 10000000. On-chain fees for creating static deposits are unaffected | uint     |      `0`      |
| `--max_swap_fee_ppm="…"` | the maximum swap fee expressed in parts per million of the swap amount. If set together with --max_swap_fee_sat the tighter cap is used                                                               | uint     |      `0`      |
| `--last_hop="…"`         | the pubkey of the last hop to use for this swap                                                                                                                                                       | string   |
| `--label="…"`            | an optional label for this swap, limited to 500 characters. The label may not start with our reserved prefix: [reserved]                                                                              | string   |
| `--route_hints="…"`      | a JSON array of route hints that can each be individually used to assist in reaching the invoice's destination                                                                                        | string   |
| `--private`              | generates and passes routehints. Should be used if the connected node is only reachable via private channels                                                                                          | bool     |    `false`    |
| `--force`                | Assumes yes during confirmation. Using this option will result in an immediate swap                                                                                                                   | bool     |    `false`    |
| `--verbose` (`-v`)       | show expanded details                                                                                                                                                                                 | bool     |    `false`    |
| `--help` (`-h`)          | show help                                                                                                                                                                                             | bool     |    `false`    |

### `static openchannel` subcommand

Open a channel to an existing peer.

Attempt to open a new channel to an existing peer with the key  	node-key.  	The channel will be initialized with local-amt satoshis locally and 	push-amt satoshis for the remote node. Note that the push-amt is 	deducted from the specified local-amt which implies that the local-amt 	must be greater than the push-amt. Also note that specifying push-amt 	means you give that amount to the remote node as part of the channel 	opening. Once the channel is open, a channelPoint (txid:vout) of the 	funding output is returned.  	If the remote peer supports the option upfront shutdown feature bit 	(query listpeers to see their supported feature bits), an address to 	enforce payout of funds on cooperative close can optionally be provided. 	Note that if you set this value, you will not be able to cooperatively 	close out to another address.  	One can also specify a short string memo to record some useful 	information about the channel using the --memo argument. This is stored 	locally only, and is purely for reference. It has no bearing on the 	channel's operation. Max allowed length is 500 characters.

Usage:

```bash
$ loop [GLOBAL FLAGS] static openchannel [COMMAND FLAGS] [ARGUMENTS...]
```

The following flags are supported:

| Name                                    | Description                                                                                                                                                                                                                                                                                                           | Type   | Default value |
|-----------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|--------|:-------------:|
| `--node_key="…"`                        | the identity public key of the target node/peer serialized in compressed format                                                                                                                                                                                                                                       | string |
| `--local_amt="…"`                       | the number of satoshis the wallet should commit to the channel                                                                                                                                                                                                                                                        | int    |      `0`      |
| `--base_fee_msat="…"`                   | the base fee in milli-satoshis that will be charged for each forwarded HTLC, regardless of payment size                                                                                                                                                                                                               | uint   |      `0`      |
| `--fee_rate_ppm="…"`                    | the fee rate ppm (parts per million) that will be charged proportionally based on the value of each forwarded HTLC, the lowest possible rate is 0 with a granularity of 0.000001 (millionths)                                                                                                                         | uint   |      `0`      |
| `--push_amt="…"`                        | the number of satoshis to give the remote side as part of the initial commitment state, this is equivalent to first opening a channel and sending the remote party funds, but done all in one step                                                                                                                    | int    |      `0`      |
| `--sat_per_vbyte="…"`                   | (optional) a manual fee expressed in sat/vbyte that should be used when crafting the transaction                                                                                                                                                                                                                      | uint   |      `0`      |
| `--private`                             | make the channel private, such that it won't be announced to the greater network, and nodes other than the two channel endpoints must be explicitly told about it to be able to route through it                                                                                                                      | bool   |    `false`    |
| `--min_htlc_msat="…"`                   | (optional) the minimum value we will require for incoming HTLCs on the channel                                                                                                                                                                                                                                        | int    |      `0`      |
| `--remote_csv_delay="…"`                | (optional) the number of blocks we will require our channel counterparty to wait before accessing its funds in case of unilateral close. If this is not set, we will scale the value according to the channel size                                                                                                    | uint   |      `0`      |
| `--max_local_csv="…"`                   | (optional) the maximum number of blocks that we will allow the remote peer to require we wait before accessing our funds in the case of a unilateral close                                                                                                                                                            | uint   |      `0`      |
| `--close_address="…"`                   | (optional) an address to enforce payout of our funds to on cooperative close. Note that if this value is set on channel open, you will *not* be able to cooperatively close to a different address                                                                                                                    | string |
| `--remote_max_value_in_flight_msat="…"` | (optional) the maximum value in msat that can be pending within the channel at any given time                                                                                                                                                                                                                         | uint   |      `0`      |
| `--channel_type="…"`                    | (optional) channel type to propose to the peer ("anchors" by default, "simple-taproot", "taproot"). Public anchor channels require an on-chain reserve in the funding node's lnd wallet                                                                                                                               | string |
| `--zero_conf`                           | (optional) whether a zero-conf channel open should be attempted                                                                                                                                                                                                                                                       | bool   |    `false`    |
| `--scid_alias`                          | (optional) whether a scid-alias channel type should be negotiated                                                                                                                                                                                                                                                     | bool   |    `false`    |
| `--remote_reserve_sats="…"`             | (optional) the minimum number of satoshis we require the remote node to keep as a direct payment. If not specified, a default of 1% of the channel capacity will be used                                                                                                                                              | uint   |      `0`      |
| `--memo="…"`                            | (optional) a note-to-self containing some useful information about the channel. This is stored locally only, and is purely for reference. It has no bearing on the channel's operation. Max allowed length is 500 characters                                                                                          | string |
| `--fundmax`                             | if set, the wallet will attempt to commit the maximum possible local amount to the channel. This must not be set at the same time as local_amt                                                                                                                                                                        | bool   |    `false`    |
| `--utxo="…"`                            | a utxo specified as outpoint(tx:idx) which will be used to fund a channel. This flag can be repeatedly used to fund a channel with a selection of utxos. The selected funds can either be entirely spent by specifying the fundmax flag or partially by selecting a fraction of the sum of the outpoints in local_amt | string |     `[]`      |
| `--help` (`-h`)                         | show help                                                                                                                                                                                                                                                                                                             | bool   |    `false`    |

