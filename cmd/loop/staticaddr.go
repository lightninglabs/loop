package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strings"

	"github.com/lightninglabs/loop/labels"
	"github.com/lightninglabs/loop/looprpc"
	"github.com/lightninglabs/loop/staticaddr/loopin"
	"github.com/lightninglabs/loop/swapserverrpc"
	"github.com/lightningnetwork/lnd"
	"github.com/lightningnetwork/lnd/input"
	lndlabels "github.com/lightningnetwork/lnd/labels"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/urfave/cli/v3"
	"golang.org/x/term"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	staticAddressAmountFlagName      = "amt"
	staticAddressConfTargetFlagName  = "conf_target"
	staticAddressSatPerVbyteFlagName = "sat_per_vbyte"
	staticAddressUtxoFlagName        = "utxo"
	includeDepositsFlagName          = "include-deposits"
)

func init() {
	commands = append(commands, staticAddressCommands)
}

var staticAddressCommands = &cli.Command{
	Name:    "static",
	Aliases: []string{"s"},
	Usage:   "perform on-chain to off-chain swaps using static addresses.",
	Commands: []*cli.Command{
		newStaticAddressCommand,
		depositStaticAddressCommand,
		updateStaticAddressLabelCommand,
		listUnspentCommand,
		listAddressesCommand,
		listDepositsCommand,
		listWithdrawalsCommand,
		listStaticAddressSwapsCommand,
		withdrawalCommand,
		summaryCommand,
		staticAddressLoopInCommand,
		openChannelCommand,
	},
}

// newStaticAddressCommand creates a static address and lets operators
// optionally set a local label at creation time.
var newStaticAddressCommand = &cli.Command{
	Name:    "new",
	Aliases: []string{"n"},
	Usage:   "Create a new static loop in address.",
	Description: `
	Creates a fresh static loop in address every time. --label sets local
	address metadata, not the funding transaction label. On a fresh installation,
	loopd creates the static-address root lazily when the first address is
	requested; startup alone does not create an address. Funds sent to the address
	will be locked by a 2:2 multisig between us and the loop server, or a timeout
	path that we can sweep once it opens up. The funds can either be cooperatively
	spent with a signature from the server or looped in.
	`,
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:  labelFlag.Name,
			Usage: "an optional local label for this static address",
		},
	},
	Action: newStaticAddress,
}

var depositStaticAddressCommand = &cli.Command{
	Name:  "deposit",
	Usage: "Create an address and print an lncli command to fund it.",
	Description: `
	Creates a new static loop in address and prints an lncli sendcoins command
	for manual funding. No wallet transaction is created or broadcast. If no
	amount is specified, replace AMOUNT_SAT in the printed command.
	`,
	Flags: []cli.Flag{
		&cli.Int64Flag{
			Name: staticAddressAmountFlagName,
			Usage: "the number of bitcoin denominated in satoshis " +
				"to send to the new static address",
		},
		&cli.BoolFlag{
			Name: "sweepall",
			Usage: "if set, then the amount field should be " +
				"unset. This indicates that the wallet will " +
				"attempt to sweep all outputs within the " +
				"wallet or all funds in selected utxos (when " +
				"supplied) to the new static address",
		},
		&cli.Int64Flag{
			Name: staticAddressConfTargetFlagName,
			Usage: "(optional) the number of blocks that the " +
				"funding transaction should confirm in, will " +
				"be used for fee estimation",
		},
		&cli.Uint64Flag{
			Name: staticAddressSatPerVbyteFlagName,
			Usage: "(optional) a manual fee expressed in " +
				"sat/vbyte that should be used when crafting " +
				"the funding transaction",
		},
		&cli.Uint64Flag{
			Name: "min_confs",
			Usage: "(optional) the minimum number of confirmations " +
				"each one of your outputs used for the funding " +
				"transaction must satisfy",
			Value: defaultUtxoMinConf,
		},
		&cli.BoolFlag{
			Name:    "force",
			Aliases: []string{"f"},
			Usage: "skip the new-address warning acknowledgement; " +
				"only print the funding command",
		},
		staticAddressCoinSelectionStrategyFlag,
		&cli.StringSliceFlag{
			Name: staticAddressUtxoFlagName,
			Usage: "a utxo specified as outpoint(tx:idx) which " +
				"will be used as input for the funding " +
				"transaction. This flag can be repeatedly used " +
				"to specify multiple utxos as inputs. The " +
				"selected utxos can either be entirely spent " +
				"by specifying the sweepall flag or a specified " +
				"amount can be spent in the utxos through " +
				"the amt flag",
		},
		staticAddressFundingLabelFlag,
	},
	Action: depositStaticAddress,
}

var (
	staticAddressCoinSelectionStrategyFlag = &cli.StringFlag{
		Name: "coin_selection_strategy",
		Usage: "(optional) the strategy to use for selecting coins. " +
			"Possible values are 'largest', 'random', or " +
			"'global-config'. If either 'largest' or 'random' is " +
			"specified, it will override the globally configured " +
			"strategy in lnd.conf",
		Value: "global-config",
	}

	staticAddressFundingLabelFlag = &cli.StringFlag{
		Name:  labelFlag.Name,
		Usage: "(optional) a label for the funding transaction",
	}
)

// newStaticAddress requests a new static address while keeping the label as
// local operator metadata.
func newStaticAddress(ctx context.Context, cmd *cli.Command) error {
	if cmd.NArg() > 0 {
		return showCommandHelp(ctx, cmd)
	}

	label := cmd.String(labelFlag.Name)
	if err := labels.Validate(label); err != nil {
		return err
	}

	err := displayNewAddressWarning()
	if err != nil {
		return err
	}

	client, cleanup, err := getClient(cmd)
	if err != nil {
		return err
	}
	defer cleanup()

	resp, err := client.NewStaticAddress(
		ctx, &looprpc.NewStaticAddressRequest{
			Label: label,
		},
	)
	if err != nil {
		return err
	}

	printRespJSON(resp)

	return nil
}

// updateStaticAddressLabelCommand updates local metadata for an existing static
// address so operators can relabel it without affecting the address script or
// Loop server protocol state.
var updateStaticAddressLabelCommand = &cli.Command{
	Name:      "updatelabel",
	Usage:     "Update the label for a static address.",
	ArgsUsage: "<static_address> <label> | <static_address> --clear",
	Description: "Updates the local label for a static address. Use --clear to " +
		"remove the label without relying on shell-specific empty-string " +
		"arguments.",
	Flags: []cli.Flag{
		&cli.BoolFlag{
			Name:  "clear",
			Usage: "clear the static address label",
		},
	},
	Action: updateStaticAddressLabel,
}

// updateStaticAddressLabel updates the local label for a static address while
// leaving the underlying address and swap protocol data unchanged.
func updateStaticAddressLabel(ctx context.Context, cmd *cli.Command) error {
	clearLabel := cmd.Bool("clear")
	staticAddress := cmd.Args().Get(0)
	label := ""

	switch cmd.NArg() {
	case 1:
		if !clearLabel {
			return errors.New("label is required; use --clear to remove it")
		}
	case 2:
		if clearLabel {
			return errors.New("cannot specify both label and --clear")
		}

		label = cmd.Args().Get(1)
		if label == "" {
			return errors.New("empty label argument requires --clear")
		}
	default:
		return showCommandHelp(ctx, cmd)
	}

	if err := labels.Validate(label); err != nil {
		return err
	}

	client, cleanup, err := getClient(cmd)
	if err != nil {
		return err
	}
	defer cleanup()

	resp, err := client.UpdateStaticAddressLabel(
		ctx, &looprpc.UpdateStaticAddressLabelRequest{
			StaticAddress: staticAddress,
			Label:         label,
		},
	)
	if err != nil {
		return err
	}

	printRespJSON(resp)

	return nil
}

func depositStaticAddress(ctx context.Context, cmd *cli.Command) error {
	if cmd.NArg() > 0 {
		return showCommandHelp(ctx, cmd)
	}

	client, cleanup, err := getClient(cmd)
	if err != nil {
		return err
	}
	defer cleanup()

	resp, err := executeStaticAddressDeposit(
		ctx, cmd, client, os.Stdin, os.Stderr,
		term.IsTerminal(int(os.Stdin.Fd())),
	)
	if err != nil {
		return err
	}
	printRespJSON(resp)
	return nil
}

// executeStaticAddressDeposit creates an address and prints a funding command.
// Only address creation is submitted to loopd; the user runs lncli separately.
func executeStaticAddressDeposit(ctx context.Context, cmd *cli.Command,
	client looprpc.SwapClientClient, input io.Reader, output io.Writer,
	interactive bool) (*looprpc.NewStaticAddressResponse, error) {

	args, err := staticAddressDepositArgs(cmd)
	if err != nil {
		return nil, err
	}
	force := cmd.Bool("force")
	if !force && !interactive {
		return nil, errors.New("new address confirmation requires an " +
			"interactive terminal; use --force to print the funding " +
			"command non-interactively")
	}
	if err := displayNewAddressWarningTo(input, output, force); err != nil {
		return nil, err
	}

	resp, err := client.NewStaticAddress(ctx, &looprpc.NewStaticAddressRequest{})
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(output, "To fund this address from lnd, run:\n"+
		"  lncli --network=%s sendcoins --addr=%s %s\n",
		shellQuoteStaticAddressArg(strings.ToLower(cmd.String("network"))),
		shellQuoteStaticAddressArg(resp.GetAddress()), strings.Join(args, " "))
	if !cmd.IsSet(staticAddressAmountFlagName) && !cmd.Bool("sweepall") {
		fmt.Fprintln(output, "Replace AMOUNT_SAT with the amount to "+
			"deposit in satoshis.")
	}
	return resp, nil
}

// staticAddressDepositArgs validates options before deriving an address, then
// renders the matching lncli sendcoins flags without sending a wallet request.
func staticAddressDepositArgs(cmd *cli.Command) ([]string, error) {
	args := []string{"--amt=AMOUNT_SAT"}
	if cmd.IsSet(staticAddressAmountFlagName) {
		amount := cmd.Int64(staticAddressAmountFlagName)
		if amount <= 0 {
			return nil, errors.New("amount must be positive")
		}
		if cmd.Bool("sweepall") {
			return nil, errors.New("amount cannot be set if " +
				"attempting to sweep all coins out of the wallet")
		}
		args[0] = fmt.Sprintf("--amt=%d", amount)
	} else if cmd.Bool("sweepall") {
		args[0] = "--sweepall"
	}

	if _, err := checkNotBothSet(
		cmd, staticAddressSatPerVbyteFlagName,
		staticAddressConfTargetFlagName,
	); err != nil {
		return nil, err
	}
	if cmd.Uint64(staticAddressSatPerVbyteFlagName) > math.MaxInt64 {
		return nil, errors.New("sat_per_vbyte exceeds maximum int64 value")
	}
	confTarget := cmd.Int64(staticAddressConfTargetFlagName)
	if confTarget < 0 || confTarget > math.MaxInt32 {
		return nil, errors.New("conf_target must be between 0 and MaxInt32")
	}
	minConfs := cmd.Uint64("min_confs")
	if minConfs > math.MaxInt32 {
		return nil, errors.New("min_confs exceeds maximum int32 value")
	}
	if cmd.IsSet(staticAddressConfTargetFlagName) {
		args = append(args, fmt.Sprintf("--conf_target=%d", confTarget))
	}
	if cmd.IsSet(staticAddressSatPerVbyteFlagName) {
		feeRate := cmd.Uint64(staticAddressSatPerVbyteFlagName)
		args = append(args, fmt.Sprintf("--sat_per_vbyte=%d", feeRate))
	}
	args = append(args, fmt.Sprintf("--min_confs=%d", minConfs))

	strategy := cmd.String(staticAddressCoinSelectionStrategyFlag.Name)
	switch strategy {
	case "global-config", "largest", "random":
		if cmd.IsSet(staticAddressCoinSelectionStrategyFlag.Name) {
			args = append(args, "--coin_selection_strategy="+strategy)
		}
	default:
		return nil, fmt.Errorf("unknown coin selection strategy %s", strategy)
	}
	utxos := cmd.StringSlice(staticAddressUtxoFlagName)
	if len(utxos) > 0 {
		if _, err := lnd.UtxosToOutpoints(utxos); err != nil {
			return nil, fmt.Errorf("unable to decode utxos: %w", err)
		}
	}
	for _, utxo := range utxos {
		args = append(args, "--utxo="+shellQuoteStaticAddressArg(utxo))
	}
	if cmd.IsSet(staticAddressFundingLabelFlag.Name) {
		label := cmd.String(staticAddressFundingLabelFlag.Name)
		if _, err := lndlabels.ValidateAPI(label); err != nil {
			return nil, fmt.Errorf("invalid funding label: %w", err)
		}
		args = append(args, "--label="+shellQuoteStaticAddressArg(label))
	}
	return args, nil
}

// shellQuoteStaticAddressArg preserves literal values in a POSIX shell,
// including apostrophes, command substitutions and newlines in wallet labels.
func shellQuoteStaticAddressArg(arg string) string {
	return "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
}

var listUnspentCommand = &cli.Command{
	Name:    "listunspent",
	Aliases: []string{"l"},
	Usage:   "List unspent static address outputs.",
	Description: `
	List all unspent static address outputs. 
	`,
	Flags: []cli.Flag{
		&cli.IntFlag{
			Name: "min_confs",
			Usage: "The minimum amount of confirmations an " +
				"output should have to be listed.",
		},
		&cli.IntFlag{
			Name: "max_confs",
			Usage: "The maximum number of confirmations an " +
				"output could have to be listed.",
		},
	},
	Action: listUnspent,
}

func listUnspent(ctx context.Context, cmd *cli.Command) error {
	if cmd.NArg() > 0 {
		return showCommandHelp(ctx, cmd)
	}

	client, cleanup, err := getClient(cmd)
	if err != nil {
		return err
	}
	defer cleanup()

	resp, err := client.ListUnspentDeposits(
		ctx, &looprpc.ListUnspentDepositsRequest{
			MinConfs: int32(cmd.Int("min_confs")),
			MaxConfs: int32(cmd.Int("max_confs")),
		})
	if err != nil {
		return err
	}

	printRespJSON(resp)

	return nil
}

var withdrawalCommand = &cli.Command{
	Name:    "withdraw",
	Aliases: []string{"w"},
	Usage:   "Withdraw from static address deposits.",
	Description: `
	Withdraws from all or selected static address deposits by sweeping them
	to the internal wallet or an external address.
	`,
	Flags: []cli.Flag{
		&cli.StringSliceFlag{
			Name: staticAddressUtxoFlagName,
			Usage: "specify utxos as outpoints(tx:idx) which will" +
				"be withdrawn.",
		},
		&cli.BoolFlag{
			Name:  "all",
			Usage: "withdraws all static address deposits.",
		},
		&cli.StringFlag{
			Name: "dest_addr",
			Usage: "the optional address that the withdrawn " +
				"funds should be sent to, if let blank the " +
				"funds will go to lnd's wallet",
		},
		&cli.Uint64Flag{
			Name: staticAddressSatPerVbyteFlagName,
			Usage: "(optional) a manual fee expressed in " +
				"sat/vbyte that should be used when crafting " +
				"the transaction",
		},
		&cli.Uint64Flag{
			Name:    staticAddressAmountFlagName,
			Aliases: []string{"amount"},
			Usage: "the number of satoshis that should be " +
				"withdrawn from the selected deposits. The " +
				"change is sent back to the static address",
		},
	},
	Action: withdraw,
}

func withdraw(ctx context.Context, cmd *cli.Command) error {
	if cmd.NArg() > 0 {
		return showCommandHelp(ctx, cmd)
	}

	client, cleanup, err := getClient(cmd)
	if err != nil {
		return err
	}
	defer cleanup()

	var (
		isAllSelected  = cmd.IsSet("all")
		isUtxoSelected = cmd.IsSet(staticAddressUtxoFlagName)
		outpoints      []*lnrpc.OutPoint
		destAddr       string
	)

	switch {
	case isAllSelected == isUtxoSelected:
		return errors.New("must select either all or some utxos")

	case isAllSelected:
	case isUtxoSelected:
		utxos := cmd.StringSlice(staticAddressUtxoFlagName)
		outpoints, err = lnd.UtxosToOutpoints(utxos)
		if err != nil {
			return err
		}

	default:
		return fmt.Errorf("unknown withdrawal request")
	}

	if cmd.IsSet("dest_addr") {
		destAddr = cmd.String("dest_addr")
	}

	resp, err := client.WithdrawDeposits(ctx,
		&looprpc.WithdrawDepositsRequest{
			Outpoints:   outpoints,
			All:         isAllSelected,
			DestAddr:    destAddr,
			SatPerVbyte: int64(cmd.Uint64(staticAddressSatPerVbyteFlagName)),
			Amount:      int64(cmd.Uint64(staticAddressAmountFlagName)),
		})
	if err != nil {
		return err
	}

	printRespJSON(resp)

	return nil
}

var depositStateFilterFlag = &cli.StringFlag{
	Name: "filter",
	Usage: "specify a filter to only display deposits in " +
		"the specified state. Leaving out the filter " +
		"returns all deposits.\nThe state can be one " +
		"of the following: \n" +
		"deposited\nwithdrawing\nwithdrawn\n" +
		"looping_in\nlooped_in\n" +
		"opening_channel\nchannel_published\n" +
		"publish_expired_deposit\n" +
		"sweep_htlc_timeout\nhtlc_timeout_swept\n" +
		"wait_for_expiry_sweep\nexpired",
}

var listDepositsCommand = &cli.Command{
	Name: "listdeposits",
	Usage: "Displays static address deposits. A filter can be applied to " +
		"only show deposits in a specific state.",
	Flags:  []cli.Flag{depositStateFilterFlag},
	Action: listDeposits,
}

// depositStateFilter translates CLI state names into their RPC equivalents.
func depositStateFilter(cmd *cli.Command) (looprpc.DepositState, error) {
	filter := cmd.String(depositStateFilterFlag.Name)
	switch filter {
	case "":
		return looprpc.DepositState_UNKNOWN_STATE, nil

	case "deposited":
		return looprpc.DepositState_DEPOSITED, nil

	case "withdrawing":
		return looprpc.DepositState_WITHDRAWING, nil

	case "withdrawn":
		return looprpc.DepositState_WITHDRAWN, nil

	case "looping_in":
		return looprpc.DepositState_LOOPING_IN, nil

	case "looped_in":
		return looprpc.DepositState_LOOPED_IN, nil

	case "opening_channel":
		return looprpc.DepositState_OPENING_CHANNEL, nil

	case "channel_published":
		return looprpc.DepositState_CHANNEL_PUBLISHED, nil

	case "publish_expired_deposit":
		return looprpc.DepositState_PUBLISH_EXPIRED, nil

	case "sweep_htlc_timeout":
		return looprpc.DepositState_SWEEP_HTLC_TIMEOUT, nil

	case "htlc_timeout_swept":
		return looprpc.DepositState_HTLC_TIMEOUT_SWEPT, nil

	case "wait_for_expiry_sweep":
		return looprpc.DepositState_WAIT_FOR_EXPIRY_SWEEP, nil

	case "expired":
		return looprpc.DepositState_EXPIRED, nil

	default:
		return 0, fmt.Errorf("unknown deposit state %q", filter)
	}
}

func listDeposits(ctx context.Context, cmd *cli.Command) error {
	if cmd.NArg() > 0 {
		return showCommandHelp(ctx, cmd)
	}

	filterState, err := depositStateFilter(cmd)
	if err != nil {
		return err
	}

	client, cleanup, err := getClient(cmd)
	if err != nil {
		return err
	}
	defer cleanup()

	resp, err := client.ListStaticAddressDeposits(
		ctx, &looprpc.ListStaticAddressDepositsRequest{
			StateFilter: filterState,
		},
	)
	if err != nil {
		return err
	}

	printRespJSON(resp)

	return nil
}

var listAddressesCommand = &cli.Command{
	Name:  "listaddresses",
	Usage: "List all saved static addresses, including unfunded addresses.",

	DisableSliceFlagSeparator: true,
	Flags: []cli.Flag{
		&cli.StringSliceFlag{
			Name: labelFlag.Name,
			Usage: "match an exact, case-sensitive address label. " +
				"Repeat to match any label. Commas are literal " +
				"and an empty label matches unlabeled addresses",
		},
		&cli.BoolFlag{
			Name: includeDepositsFlagName,
			Usage: "include visible deposits for each address, " +
				"optionally limited by --filter. With --filter, " +
				"addresses with no matching deposits are left " +
				"out",
		},
		depositStateFilterFlag,
	},
	Action: listAddresses,
}

func listAddresses(ctx context.Context, cmd *cli.Command) error {
	if cmd.NArg() > 0 {
		return showCommandHelp(ctx, cmd)
	}

	includeDeposits := cmd.Bool(includeDepositsFlagName)
	if cmd.IsSet(depositStateFilterFlag.Name) && !includeDeposits {
		return errors.New("--filter requires --include-deposits")
	}
	state, err := depositStateFilter(cmd)
	if err != nil {
		return err
	}

	client, cleanup, err := getClient(cmd)
	if err != nil {
		return err
	}
	defer cleanup()

	req := &looprpc.ListStaticAddressesRequest{
		Labels:          cmd.StringSlice(labelFlag.Name),
		IncludeDeposits: includeDeposits,
		StateFilter:     state,
	}
	var addresses []*looprpc.StaticAddressInfo
	for {
		page, err := client.ListStaticAddresses(ctx, req)
		if err != nil {
			return err
		}
		addresses = append(addresses, page.Addresses...)
		if page.NextAfterId == 0 {
			break
		}
		if page.NextAfterId <= req.AfterId {
			return fmt.Errorf("invalid next address ID %d after %d",
				page.NextAfterId, req.AfterId)
		}
		req.AfterId = page.NextAfterId
	}

	return printStaticAddresses(addresses, includeDeposits)
}

func printStaticAddresses(addresses []*looprpc.StaticAddressInfo,
	includeDeposits bool) error {

	// Keep the RPC JSON representation of enums, amounts and zero-valued
	// metadata. Only emit the deposits field when its contents were queried.
	encodeAddress := func(addr *looprpc.StaticAddressInfo) ([]byte, error) {
		raw, err := lnrpc.ProtoJSONMarshalOpts.Marshal(addr)
		if err != nil || includeDeposits {
			return raw, err
		}
		var fields map[string]jsontext.Value
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
		delete(fields, "deposits")
		return json.Marshal(fields, json.Deterministic(true))
	}
	output := struct {
		Addresses []*looprpc.StaticAddressInfo `json:"addresses"`
	}{Addresses: addresses}
	encoder := jsontext.NewEncoder(os.Stdout, jsontext.WithIndent("    "))
	return json.MarshalEncode(encoder, output,
		json.WithMarshalers(json.MarshalFunc(encodeAddress)))
}

var listWithdrawalsCommand = &cli.Command{
	Name:  "listwithdrawals",
	Usage: "Display a summary of past withdrawals.",
	Description: `
	`,
	Action: listWithdrawals,
}

func listWithdrawals(ctx context.Context, cmd *cli.Command) error {
	if cmd.NArg() > 0 {
		return showCommandHelp(ctx, cmd)
	}

	client, cleanup, err := getClient(cmd)
	if err != nil {
		return err
	}
	defer cleanup()

	resp, err := client.ListStaticAddressWithdrawals(
		ctx, &looprpc.ListStaticAddressWithdrawalRequest{},
	)
	if err != nil {
		return err
	}

	printRespJSON(resp)

	return nil
}

var listStaticAddressSwapsCommand = &cli.Command{
	Name:  "listswaps",
	Usage: "Shows a list of static address swaps.",
	Description: `
	`,
	Action: listStaticAddressSwaps,
}

func listStaticAddressSwaps(ctx context.Context, cmd *cli.Command) error {
	if cmd.NArg() > 0 {
		return showCommandHelp(ctx, cmd)
	}

	client, cleanup, err := getClient(cmd)
	if err != nil {
		return err
	}
	defer cleanup()

	resp, err := client.ListStaticAddressSwaps(
		ctx, &looprpc.ListStaticAddressSwapsRequest{},
	)
	if err != nil {
		return err
	}

	printRespJSON(resp)

	return nil
}

var summaryCommand = &cli.Command{
	Name:    "summary",
	Aliases: []string{"s"},
	Usage:   "Display a summary of static address related information.",
	Description: `
	Displays various static address related information about deposits,
	withdrawals, swaps and channel openings. The legacy_root_address field is
	the legacy/root address, not the current receive address.
	Use "loop static new" to derive a new receive address. The RPC retains the
	deprecated static_address field name for compatibility.
	`,
	Action: summary,
}

func summary(ctx context.Context, cmd *cli.Command) error {
	if cmd.NArg() > 0 {
		return showCommandHelp(ctx, cmd)
	}

	client, cleanup, err := getClient(cmd)
	if err != nil {
		return err
	}
	defer cleanup()

	resp, err := client.GetStaticAddressSummary(
		ctx, &looprpc.StaticAddressSummaryRequest{},
	)
	if err != nil {
		return err
	}

	jsonBytes, err := lnrpc.ProtoJSONMarshalOpts.Marshal(resp)
	if err != nil {
		return err
	}

	// Relabel the root in CLI output without changing the RPC field or
	// protobuf JSON encoding of the other summary fields.
	output := strings.Replace(string(jsonBytes),
		`"static_address":`, `"legacy_root_address":`, 1)
	fmt.Println(string(maybeNormalizeJSON([]byte(output))))

	return nil
}

var staticAddressLoopInCommand = &cli.Command{
	Name:      "in",
	Usage:     "Loop in funds from static address deposits.",
	ArgsUsage: "[amt] [--all | --utxo xxx:xx]",
	Description: `
	Requests a loop-in swap based on static address deposits. After the
	creation of a static address funds can be sent to it. Once the funds are
	confirmed on-chain they can be swapped instantaneously. If deposited
	funds are not needed they can we withdrawn back to the local lnd wallet.
	`,
	Flags: []cli.Flag{
		&cli.StringSliceFlag{
			Name: staticAddressUtxoFlagName,
			Usage: "specify the utxos of deposits as " +
				"outpoints(tx:idx) that should be looped in.",
		},
		&cli.BoolFlag{
			Name:  "all",
			Usage: "loop in all static address deposits.",
		},
		&cli.DurationFlag{
			Name: "payment_timeout",
			Usage: "the maximum time in seconds that the server " +
				"is allowed to take for the swap payment. " +
				"The client can retry the swap with adjusted " +
				"parameters after the payment timed out.",
		},
		&cli.Uint64Flag{
			Name:    staticAddressAmountFlagName,
			Aliases: []string{"amount"},
			Usage: "the number of satoshis that should be " +
				"swapped from the selected deposits. If there" +
				"is change it is sent back to the static " +
				"address.",
		},
		&cli.BoolFlag{
			Name: "fast",
			Usage: "pay a higher fee to receive change sooner " +
				"(requires a change output)",
		},
		&cli.Uint64Flag{
			Name: "max_swap_fee_sat",
			Usage: fmt.Sprintf("the maximum swap fee in satoshis. "+
				"If set, the swap is rejected when the quoted "+
				"fee exceeds this cap. The maximum allowed "+
				"value is %d. On-chain fees for creating "+
				"static deposits are unaffected.",
				maxSwapFeeSatLimit),
		},
		&cli.Uint64Flag{
			Name: "max_swap_fee_ppm",
			Usage: "the maximum swap fee expressed in " +
				"parts per million of the swap amount. " +
				"If set together with --max_swap_fee_sat " +
				"the tighter cap is used.",
		},
		lastHopFlag,
		labelFlag,
		routeHintsFlag,
		privateFlag,
		forceFlag,
		verboseFlag,
	},
	Action: staticAddressLoopIn,
}

func staticAddressLoopIn(ctx context.Context, cmd *cli.Command) error {
	if cmd.NumFlags() == 0 && cmd.NArg() == 0 {
		return showCommandHelp(ctx, cmd)
	}

	var selectedAmount int64
	switch {
	case cmd.NArg() == 1:
		amt, err := parseAmt(cmd.Args().Get(0))
		if err != nil {
			return err
		}
		selectedAmount = int64(amt)

	case cmd.NArg() > 1:
		return fmt.Errorf("only a single positional argument is " +
			"allowed")

	default:
		selectedAmount = int64(cmd.Uint64(staticAddressAmountFlagName))
	}

	if cmd.Bool("fast") && selectedAmount == 0 {
		return loopin.ErrFastRequiresChange
	}

	client, cleanup, err := getClient(cmd)
	if err != nil {
		return err
	}
	defer cleanup()

	var (
		isAllSelected              = cmd.IsSet("all")
		isUtxoSelected             = cmd.IsSet(staticAddressUtxoFlagName)
		autoSelectDepositsForQuote bool
		label                      = cmd.String(labelFlag.Name)
		hints                      []*swapserverrpc.RouteHint
		lastHop                    []byte
		paymentTimeoutSeconds      = uint32(loopin.DefaultPaymentTimeoutSeconds)
	)

	// Validate our label early so that we can fail before getting a quote.
	if err := labels.Validate(label); err != nil {
		return err
	}

	// Private and route hints are mutually exclusive as setting private
	// means we retrieve our own route hints from the connected node.
	hints, err = validateRouteHints(cmd)
	if err != nil {
		return err
	}

	if cmd.IsSet(lastHopFlag.Name) {
		lastHopVertex, err := route.NewVertexFromStr(
			cmd.String(lastHopFlag.Name),
		)
		if err != nil {
			return err
		}

		lastHop = lastHopVertex[:]
	}

	// Get the amount we need to quote for.
	depositList, err := client.ListStaticAddressDeposits(
		ctx, &looprpc.ListStaticAddressDepositsRequest{
			StateFilter:         looprpc.DepositState_DEPOSITED,
			SkipFundingTxLabels: true,
		},
	)
	if err != nil {
		return err
	}

	allDeposits := depositList.FilteredDeposits

	if len(allDeposits) == 0 {
		return errors.New("no deposited outputs available")
	}

	var depositOutpoints []string
	switch {
	case isAllSelected && isUtxoSelected:
		return errors.New("cannot select all and specific utxos")

	case isAllSelected:
		depositOutpoints = depositsToOutpoints(allDeposits)

	case isUtxoSelected:
		depositOutpoints = cmd.StringSlice(staticAddressUtxoFlagName)

	case selectedAmount > 0:
		// If only an amount is selected, we will trigger coin
		// selection.

	default:
		return fmt.Errorf("unknown quote request")
	}

	if containsDuplicates(depositOutpoints) {
		return errors.New("duplicate outpoints detected")
	}

	if len(depositOutpoints) == 0 && selectedAmount > 0 {
		autoSelectDepositsForQuote = true
	}

	quoteReq := &looprpc.QuoteRequest{
		Amt:                selectedAmount,
		LoopInRouteHints:   hints,
		LoopInLastHop:      lastHop,
		Private:            cmd.Bool(privateFlag.Name),
		DepositOutpoints:   depositOutpoints,
		AutoSelectDeposits: autoSelectDepositsForQuote,
		Fast:               cmd.Bool("fast"),
	}
	quote, err := client.GetLoopInQuote(ctx, quoteReq)
	if err != nil {
		return staticLoopInRequestError(err)
	}

	// Resolve the effective swap fee cap. When the user provides
	// --max_swap_fee_sat and/or --max_swap_fee_ppm the tighter of
	// the two is used and checked against the current quote. Without
	// overrides the quoted fee is forwarded as before.
	maxSwapFee, err := resolveMaxSwapFee(
		quoteReq, quote,
		cmd.IsSet("max_swap_fee_sat"), cmd.Uint64("max_swap_fee_sat"),
		cmd.IsSet("max_swap_fee_ppm"), cmd.Uint64("max_swap_fee_ppm"),
	)
	if err != nil {
		return err
	}

	// Warn the user if any selected deposits have fewer than 6
	// confirmations, as the swap payment won't be received immediately
	// for those.
	summary, err := client.GetStaticAddressSummary(
		ctx, &looprpc.StaticAddressSummaryRequest{},
	)
	if err != nil {
		return err
	}

	depositsToCheck := warningDepositOutpoints(
		allDeposits, depositOutpoints, autoSelectDepositsForQuote,
		quoteReq.Amt,
	)
	warning := lowConfDepositWarning(
		allDeposits, depositsToCheck,
		int64(summary.RelativeExpiryBlocks),
	)
	if warning != "" {
		fmt.Println(warning)
	}

	if !(cmd.Bool("force") || cmd.Bool("f")) {
		err = displayInDetails(quoteReq, quote, cmd.Bool("verbose"))
		if err != nil {
			return err
		}
	}

	if cmd.IsSet("payment_timeout") {
		paymentTimeoutSeconds = uint32(cmd.Duration("payment_timeout").Seconds())
	}

	req := &looprpc.StaticAddressLoopInRequest{
		Amount:                quoteReq.Amt,
		Outpoints:             depositOutpoints,
		MaxSwapFeeSatoshis:    int64(maxSwapFee),
		LastHop:               lastHop,
		Label:                 label,
		Initiator:             defaultInitiator,
		RouteHints:            hints,
		Private:               cmd.Bool("private"),
		PaymentTimeoutSeconds: paymentTimeoutSeconds,
		Fast:                  cmd.Bool("fast"),
	}

	resp, err := client.StaticAddressLoopIn(ctx, req)
	if err != nil {
		return staticLoopInRequestError(err)
	}

	printRespJSON(resp)

	return nil
}

// staticLoopInRequestError displays request validation errors directly.
func staticLoopInRequestError(err error) error {
	if s := status.Convert(err); s.Code() == codes.InvalidArgument {
		return errors.New(s.Message())
	}

	return err
}

func containsDuplicates(outpoints []string) bool {
	found := make(map[string]struct{})
	for _, outpoint := range outpoints {
		if _, ok := found[outpoint]; ok {
			return true
		}
		found[outpoint] = struct{}{}
	}

	return false
}

func depositsToOutpoints(deposits []*looprpc.Deposit) []string {
	outpoints := make([]string, 0, len(deposits))
	for _, deposit := range deposits {
		outpoints = append(outpoints, deposit.Outpoint)
	}

	return outpoints
}

var warningSelectionDustLimit = int64(lnwallet.DustLimitForSize(input.P2TRSize))

// warningDepositOutpoints returns the deposit outpoints to check for
// low-confirmation warnings.
func warningDepositOutpoints(allDeposits []*looprpc.Deposit,
	selectedOutpoints []string, autoSelect bool, targetAmount int64) []string {

	if !autoSelect {
		return selectedOutpoints
	}

	return autoSelectedWarningOutpoints(allDeposits, targetAmount)
}

// autoSelectedWarningOutpoints returns the outpoints selected by the same
// ordering used for automatic static loop-in deposit selection.
func autoSelectedWarningOutpoints(allDeposits []*looprpc.Deposit,
	targetAmount int64) []string {

	if targetAmount <= 0 {
		return nil
	}

	// KEEP IN SYNC with staticaddr/loopin.SelectDeposits.
	deposits := filterSwappableWarningDeposits(allDeposits)
	sort.Slice(deposits, func(i, j int) bool {
		iConfirmed := deposits[i].ConfirmationHeight > 0
		jConfirmed := deposits[j].ConfirmationHeight > 0
		if iConfirmed != jConfirmed {
			return iConfirmed
		}

		if deposits[i].Value == deposits[j].Value {
			return deposits[i].BlocksUntilExpiry <
				deposits[j].BlocksUntilExpiry
		}

		return deposits[i].Value > deposits[j].Value
	})

	selectedOutpoints := make([]string, 0, len(deposits))
	var selectedAmount int64
	for _, deposit := range deposits {
		selectedOutpoints = append(selectedOutpoints, deposit.Outpoint)
		selectedAmount += deposit.Value
		if selectedAmount == targetAmount {
			return selectedOutpoints
		}

		if selectedAmount > targetAmount &&
			selectedAmount-targetAmount >= warningSelectionDustLimit {

			return selectedOutpoints
		}
	}

	return nil
}

// filterSwappableWarningDeposits filters deposits for CLI warning selection.
func filterSwappableWarningDeposits(
	allDeposits []*looprpc.Deposit) []*looprpc.Deposit {

	swappable := make([]*looprpc.Deposit, 0, len(allDeposits))
	minBlocksUntilExpiry := int64(
		loopin.DefaultLoopInOnChainCltvDelta + loopin.DepositHtlcDelta,
	)
	for _, deposit := range allDeposits {
		// Unconfirmed deposits remain swappable because their CSV timeout has
		// not started yet. This mirrors loopin.IsSwappable.
		if deposit.ConfirmationHeight > 0 &&
			deposit.BlocksUntilExpiry < minBlocksUntilExpiry {

			continue
		}

		swappable = append(swappable, deposit)
	}

	return swappable
}

// conservativeWarningConfs is the highest default confirmation tier used by
// the server's dynamic confirmation-risk policy.
//
// The CLI does not currently know the server's exact policy, so we use this
// conservative threshold for warnings without promising immediate execution.
const conservativeWarningConfs = 6

// lowConfDepositWarning checks the selected deposits against a conservative
// confirmation threshold and returns a warning string if any are found.
func lowConfDepositWarning(allDeposits []*looprpc.Deposit,
	selectedOutpoints []string, csvExpiry int64) string {

	depositMap := make(map[string]*looprpc.Deposit, len(allDeposits))
	for _, d := range allDeposits {
		depositMap[d.Outpoint] = d
	}

	var lowConfEntries []string
	for _, op := range selectedOutpoints {
		d, ok := depositMap[op]
		if !ok {
			continue
		}

		var confs int64
		switch {
		case d.ConfirmationHeight <= 0:
			confs = 0

		case csvExpiry > 0:
			// For confirmed deposits we can compute
			// confirmations as CSVExpiry - BlocksUntilExpiry + 1.
			confs = csvExpiry - d.BlocksUntilExpiry + 1

		default:
			// Can't determine confirmations without the CSV expiry.
			continue
		}

		if confs >= conservativeWarningConfs {
			continue
		}

		if confs == 0 {
			lowConfEntries = append(
				lowConfEntries,
				fmt.Sprintf("  - %s (unconfirmed)", op),
			)
		} else {
			lowConfEntries = append(
				lowConfEntries,
				fmt.Sprintf(
					"  - %s (%d confirmations)", op,
					confs,
				),
			)
		}
	}

	if len(lowConfEntries) == 0 {
		return ""
	}

	return fmt.Sprintf(
		"\nWARNING: The following deposits are below the "+
			"conservative %d-confirmation threshold:\n%s\n"+
			"The swap payment for these deposits may wait for "+
			"more confirmations depending on the server's "+
			"confirmation-risk policy.\n",
		conservativeWarningConfs,
		strings.Join(lowConfEntries, "\n"),
	)
}

func displayNewAddressWarning() error {
	return displayNewAddressWarningTo(os.Stdin, os.Stdout, false)
}

func displayNewAddressWarningTo(input io.Reader, output io.Writer,
	force bool) error {

	fmt.Fprint(output, "\nWARNING: Be aware that loosing your l402.token file in "+
		".loop under your home directory will take your ability to "+
		"spend funds sent to the static address via loop-ins or "+
		"withdrawals. You will have to wait until the deposit "+
		"expires and your loop client sweeps the funds back to your "+
		"lnd wallet. The deposit expiry could be months in the "+
		"future.\n")
	if force {
		return nil
	}

	fmt.Fprint(output, "\nCONTINUE WITH NEW ADDRESS? (y/n): ")

	var answer string
	_, err := fmt.Fscanln(input, &answer)
	if err != nil {
		return fmt.Errorf("read new address confirmation: %w", err)
	}
	if answer == "y" {
		return nil
	}

	return errors.New("new address creation canceled")
}
