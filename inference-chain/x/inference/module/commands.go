package inference

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/client/tx"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference"
	"github.com/productscience/inference/x/inference/types"
	"github.com/spf13/cobra"
)

func GrantMLOpsPermissionsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "grant-ml-ops-permissions <account-key-name> <ml-operational-address>",
		Short: "Grant ML operations permissions and a fee allowance from account key to ML operational key",
		Long: `Grant all ML operations permissions AND a fee allowance from account key to ML operational key.

This single transaction does TWO things:

  1. Grants authz permissions for all ML ops message types — the warm key can
     submit start/finish inference, validations, PoC commits, bootstrap-model
     intents, BLS DKG messages, reward claims, etc. on behalf of the cold account.

  2. Grants a feegrant fee allowance from cold to warm — when the warm key
     signs a transaction, it sets the cold account as the fee_granter so fees
     are deducted from the cold account's balance. The warm key never needs
     to hold tokens.

The default fee allowance is 10 GNK; paid PoC store commits spend it. Re-run
this command to refresh both the authz grants and the fee allowance: an
existing allowance that is low or expires earlier is revoked and granted again
in the same transaction.

The account key retains full control and can revoke either the permissions or
the fee allowance at any time.

Arguments:
  account-key-name         Name of the account key in keyring (cold wallet)
  ml-operational-address   Bech32 address of the ML operational key (warm wallet)

Example:
  inferenced tx inference grant-ml-ops-permissions \
    gonka-account-key \
    gonka1rk52j24xj9ej87jas4zqpvjuhrgpnd7h3feqmm \
    --from gonka-account-key \
    --gas auto --gas-adjustment 1.5 \
    --gas-prices 10ngonka \
    --node http://node2.gonka.ai:8000/chain-rpc/

Note: Chain ID will be auto-detected from the chain if not specified with --chain-id.
      Use --gas-prices 10ngonka (or higher) to set transaction fees.
      This tx bundles ~20 authz grants plus a feegrant allowance, so it is
      larger than typical — passing --gas auto --gas-adjustment 1.5 is the
      easiest way to size it correctly.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			clientCtx, err := client.GetClientTxContext(cmd)
			if err != nil {
				return err
			}

			status, err := clientCtx.Client.Status(cmd.Context())
			if err != nil {
				return fmt.Errorf("failed to query chain status for chain-id: %w", err)
			}

			chainID := status.NodeInfo.Network
			cmd.Printf("Detected chain-id: %s\n", chainID)

			clientCtx = clientCtx.WithChainID(chainID)

			accountKeyName := args[0]
			mlOperationalAddressStr := args[1]

			mlOperationalAddress, err := sdk.AccAddressFromBech32(mlOperationalAddressStr)
			if err != nil {
				return fmt.Errorf("invalid ML operational address: %w", err)
			}

			txFactory, err := tx.NewFactoryCLI(clientCtx, cmd.Flags())
			if err != nil {
				return err
			}

			txFactory = txFactory.WithChainID(clientCtx.ChainID)

			return inference.GrantMLOperationalKeyPermissionsToAccount(
				cmd.Context(),
				clientCtx,
				txFactory,
				accountKeyName,
				mlOperationalAddress,
				nil, // Use default expiration (1 year)
			)
		},
	}

	flags.AddTxFlagsToCmd(cmd)
	return cmd
}

type settlementFileJSON struct {
	EscrowID string `json:"escrow_id"`
	// "version" name is used for compatibility with devshardctl v1
	StateRootAndProtocolVersion string                    `json:"version"`
	StateRoot                   string                    `json:"state_root"`
	Nonce                       uint64                    `json:"nonce"`
	Fees                        uint64                    `json:"fees"`
	RestHash                    string                    `json:"rest_hash"`
	HostStats                   []settlementHostStatsJSON `json:"host_stats"`
	Signatures                  []slotSignatureJSON       `json:"signatures"`
}

type settlementHostStatsJSON struct {
	SlotID               uint32 `json:"slot_id"`
	Missed               uint32 `json:"missed"`
	Invalid              uint32 `json:"invalid"`
	Cost                 uint64 `json:"cost"`
	RequiredValidations  uint32 `json:"required_validations,omitempty"`
	CompletedValidations uint32 `json:"completed_validations,omitempty"`
}

type slotSignatureJSON struct {
	SlotID    uint32 `json:"slot_id"`
	Signature string `json:"signature"`
}

func SettleDevshardEscrowCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "settle-devshard-escrow <settlement-file.json>",
		Short: "Settle a devshard escrow using a settlement JSON file produced by devshardctl",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			clientCtx, err := client.GetClientTxContext(cmd)
			if err != nil {
				return err
			}

			data, err := os.ReadFile(args[0])
			if err != nil {
				return fmt.Errorf("read settlement file: %w", err)
			}

			var sf settlementFileJSON
			if err := json.Unmarshal(data, &sf); err != nil {
				return fmt.Errorf("parse settlement JSON: %w", err)
			}
			if sf.StateRootAndProtocolVersion == "" {
				return fmt.Errorf("settlement JSON missing state_root_and_protocol_version")
			}

			escrowID, err := strconv.ParseUint(sf.EscrowID, 10, 64)
			if err != nil {
				return fmt.Errorf("parse escrow_id: %w", err)
			}

			stateRoot, err := base64.StdEncoding.DecodeString(sf.StateRoot)
			if err != nil {
				return fmt.Errorf("decode state_root: %w", err)
			}

			restHash, err := base64.StdEncoding.DecodeString(sf.RestHash)
			if err != nil {
				return fmt.Errorf("decode rest_hash: %w", err)
			}

			hostStats := make([]*types.DevshardSettlementHostStats, len(sf.HostStats))
			for i, hs := range sf.HostStats {
				hostStats[i] = &types.DevshardSettlementHostStats{
					SlotId:               hs.SlotID,
					Missed:               hs.Missed,
					Invalid:              hs.Invalid,
					Cost:                 hs.Cost,
					RequiredValidations:  hs.RequiredValidations,
					CompletedValidations: hs.CompletedValidations,
				}
			}

			sigs := make([]*types.DevshardSlotSignature, len(sf.Signatures))
			for i, s := range sf.Signatures {
				sigBytes, err := base64.StdEncoding.DecodeString(s.Signature)
				if err != nil {
					return fmt.Errorf("decode signature for slot %d: %w", s.SlotID, err)
				}
				sigs[i] = &types.DevshardSlotSignature{
					SlotId:    s.SlotID,
					Signature: sigBytes,
				}
			}

			msg := &types.MsgSettleDevshardEscrow{
				Settler:                     clientCtx.GetFromAddress().String(),
				EscrowId:                    escrowID,
				StateRootAndProtocolVersion: sf.StateRootAndProtocolVersion,
				StateRoot:                   stateRoot,
				Nonce:                       sf.Nonce,
				Fees:                        sf.Fees,
				RestHash:                    restHash,
				HostStats:                   hostStats,
				Signatures:                  sigs,
			}

			return tx.GenerateOrBroadcastTxCLI(clientCtx, cmd.Flags(), msg)
		},
	}

	flags.AddTxFlagsToCmd(cmd)
	return cmd
}

func SetClaimRecipientsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "set-claim-recipients <entries-json>",
		Short: "Configure per-epoch claim recipient overrides (cold key only)",
		Long: `Batch-configures recipient overrides for MsgClaimRewards on future epochs.

Pass a JSON array of {epoch, recipient} entries. An empty recipient clears the
override for that epoch.

Example:
  inferenced tx inference set-claim-recipients '[{"epoch":123,"recipient":"gonka1..."}]' --from cold-key`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			clientCtx, err := client.GetClientTxContext(cmd)
			if err != nil {
				return err
			}

			var entries []types.ClaimRecipientEntry
			if err := json.Unmarshal([]byte(args[0]), &entries); err != nil {
				return fmt.Errorf("parse entries JSON: %w", err)
			}

			msg := &types.MsgSetClaimRecipients{
				Creator: clientCtx.GetFromAddress().String(),
				Entries: entries,
			}

			return tx.GenerateOrBroadcastTxCLI(clientCtx, cmd.Flags(), msg)
		},
	}

	flags.AddTxFlagsToCmd(cmd)
	return cmd
}

// PreserveSDKFlagDefaults marks commands migrated from AutoCLI that must keep
// the SDK defaults for offline generation and keyring selection.
const PreserveSDKFlagDefaults = "inference.preserve-sdk-flag-defaults"

func RegisterBridgeKeyLinkCmd() *cobra.Command {
	cmd := &cobra.Command{
		Annotations: map[string]string{PreserveSDKFlagDefaults: "true"},
		Use:         "register-bridge-key-link [eth-pub-key] [gonka-pub-key] [eth-signature] [nonce]",
		Short:       "Link an Ethereum public key to this Gonka account for bridge credits",
		Long: `Link an Ethereum public key to this Gonka account for bridge credits.

Pass the 65-byte Ethereum signature (r || s || v) as 130 hex digits with an
optional 0x prefix, standard Base64, or the path to a raw binary file.`,
		SilenceUsage: true,
		Args:         cobra.ExactArgs(4),
		RunE: func(cmd *cobra.Command, args []string) error {
			clientCtx, err := client.GetClientTxContext(cmd)
			if err != nil {
				return err
			}
			sig, err := parseBridgeSignature(args[2])
			if err != nil {
				return err
			}
			nonce, err := strconv.ParseUint(args[3], 0, 64)
			if err != nil {
				return fmt.Errorf("invalid nonce: %w", err)
			}
			msg := types.NewMsgRegisterBridgeKeyLink(clientCtx.GetFromAddress().String(), args[0], args[1], sig, nonce)
			return tx.GenerateOrBroadcastTxCLI(clientCtx, cmd.Flags(), msg)
		},
	}
	flags.AddTxFlagsToCmd(cmd)
	return cmd
}

func parseBridgeSignature(input string) ([]byte, error) {
	// Keep AutoCLI's file, hex, Base64 precedence. Only strip a wallet
	// prefix for hex decoding, since a Base64 signature can start with 0x.
	sig, err := os.ReadFile(input)
	if err != nil {
		raw := input
		if strings.HasPrefix(raw, "0x") || strings.HasPrefix(raw, "0X") {
			raw = raw[2:]
		}
		sig, err = hex.DecodeString(raw)
		if err != nil {
			sig, err = base64.StdEncoding.DecodeString(input)
		}
	}
	if err != nil || len(sig) != 65 {
		return nil, fmt.Errorf("eth_signature must be 65 bytes (130 hex digits with optional 0x prefix, standard Base64, or a raw binary file)")
	}
	return sig, nil
}
