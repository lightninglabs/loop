package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"strconv"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/lightninglabs/loop/labels"
	"github.com/lightninglabs/loop/looprpc"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/urfave/cli/v3"
)

var (
	lastHopFlag = &cli.StringFlag{
		Name:  "last_hop",
		Usage: "the pubkey of the last hop to use for this swap",
	}

	confTargetFlag = &cli.Uint64Flag{
		Name: "conf_target",
		Usage: "the target number of blocks the static deposit " +
			"funding transaction should confirm within",
	}

	labelFlag = &cli.StringFlag{
		Name: "label",
		Usage: fmt.Sprintf("an optional label for this swap, "+
			"limited to %v characters. The label may not start "+
			"with our reserved prefix: %v.",
			labels.MaxLength, labels.Reserved),
	}
	routeHintsFlag = &cli.StringFlag{
		Name: "route_hints",
		Usage: "a JSON array of route hints that can each be " +
			"individually used to assist in reaching the invoice's " +
			"destination",
	}
	privateFlag = &cli.BoolFlag{
		Name: "private",
		Usage: "generates and passes routehints. Should be used if " +
			"the connected node is only reachable via private " +
			"channels",
	}

	forceFlag = &cli.BoolFlag{
		Name: "force, f",
		Usage: "Assumes yes during confirmation. Using this option " +
			"will result in an immediate swap",
	}

	loopInCommand = &cli.Command{
		Name:      "in",
		Usage:     "perform an on-chain to off-chain swap (loop in)",
		ArgsUsage: "amt",
		Description: `
        Fund a fresh static address from the connected lnd wallet, then loop in
        that deposit. The wallet pays the deposit amount and its mining fee.
        The Lightning payment is the deposit amount less the Loop service fee.
        Use --conf_target to set the funding transaction's confirmation target.

        Use --external for instructions on funding a deposit independently.
        Use loop static in to swap existing deposits.
        `,
		Flags: []cli.Flag{
			&cli.Uint64Flag{
				Name: "amt",
				Usage: "the amount in satoshis to loop in. " +
					"To check for the minimum and " +
					"maximum amounts to loop " +
					"in please consult \"loop terms\"",
			},
			&cli.BoolFlag{
				Name:  "external",
				Usage: "show how to fund a static address from an external wallet",
			},
			confTargetFlag,
			lastHopFlag,
			labelFlag,
			forceFlag,
			verboseFlag,
			routeHintsFlag,
			privateFlag,
		},
		Action: loopIn,
	}
)

func loopIn(ctx context.Context, cmd *cli.Command) error {
	external := cmd.Bool("external")
	var amount string
	switch {
	case cmd.IsSet("amt") && cmd.NArg() == 0:
		amount = strconv.FormatUint(cmd.Uint64("amt"), 10)
	case !cmd.IsSet("amt") && cmd.NArg() == 1:
		amount = cmd.Args().First()
	case external && cmd.NArg() == 0:
		// External funding instructions also work without an amount.
	default:
		return showCommandHelp(ctx, cmd)
	}

	var amt btcutil.Amount
	if amount != "" {
		var err error
		amt, err = parseAmt(amount)
		if err != nil {
			return err
		}
		if amt == 0 || amt > btcutil.MaxSatoshi {
			return fmt.Errorf("amount must be between 1 and %d sat",
				int64(btcutil.MaxSatoshi))
		}
	}

	if external {
		send := "the swap amount"
		if amount != "" {
			send = fmt.Sprintf("%d satoshis", amt)
		}
		fmt.Println("Run `loop static new` to create a receive address.")
		fmt.Printf("Send %s to that address from your external wallet.\n", send)
		fmt.Println("Find the deposit outpoint with `loop static listunspent`.")
		fmt.Println("Swap it with `loop static in --utxo TXID:INDEX`, adding any swap options to that command.")
		return nil
	}

	label := cmd.String(labelFlag.Name)
	if err := labels.Validate(label); err != nil {
		return err
	}

	quoteReq, err := loopInQuoteRequest(cmd, int64(amt), nil)
	if err != nil {
		return err
	}

	client, cleanup, err := getClient(cmd)
	if err != nil {
		return err
	}
	defer cleanup()

	quote, err := client.GetLoopInQuote(ctx, quoteReq)
	if err != nil {
		return err
	}
	if err := validateWalletFundedQuote(quoteReq, quote); err != nil {
		return err
	}

	if !(cmd.Bool("force") || cmd.Bool("f")) {
		// Combine the static address recovery notice and quote into one
		// confirmation before a wallet payment is submitted.
		err := displayNewAddressWarningTo(os.Stdin, os.Stdout, true)
		if err != nil {
			return err
		}
		err = displayInDetails(quoteReq, quote, cmd.Bool("verbose"))
		if err != nil {
			return err
		}
	}

	swap, err := client.LoopIn(ctx, &looprpc.LoopInRequest{
		Amt:            int64(amt),
		MaxSwapFee:     quote.SwapFeeSat,
		MaxMinerFee:    quote.HtlcPublishFeeSat,
		HtlcConfTarget: quoteReq.ConfTarget,
		LastHop:        quoteReq.LoopInLastHop,
		Label:          label,
		Initiator:      defaultInitiator,
		RouteHints:     quoteReq.LoopInRouteHints,
		Private:        quoteReq.Private,
	})
	if err != nil {
		return err
	}
	fmt.Printf("Swap initiated\nID:           %x\n", swap.IdBytes)
	fmt.Println("Run `loop monitor` to monitor progress.")
	return nil
}

// loopInQuoteRequest quotes a single new wallet deposit when no existing
// deposit outpoints were specified.
func loopInQuoteRequest(cmd *cli.Command, amt int64,
	outpoints []string) (*looprpc.QuoteRequest, error) {

	target := cmd.Uint64(confTargetFlag.Name)
	if target > math.MaxInt32 {
		return nil, fmt.Errorf("conf_target exceeds maximum int32 value")
	}
	hints, err := validateRouteHints(cmd)
	if err != nil {
		return nil, err
	}

	req := &looprpc.QuoteRequest{
		Amt:              amt,
		ConfTarget:       int32(target),
		Private:          cmd.Bool(privateFlag.Name),
		LoopInRouteHints: hints,
		DepositOutpoints: outpoints,
	}

	if cmd.IsSet(lastHopFlag.Name) {
		vertex, err := route.NewVertexFromStr(cmd.String(lastHopFlag.Name))
		if err != nil {
			return nil, err
		}
		req.LoopInLastHop = vertex[:]
	}

	return req, nil
}
