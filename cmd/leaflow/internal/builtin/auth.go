// Package builtin holds the commands that belong to no service: signing in,
// choosing a project, inspecting contracts.
//
// They print through the same printer as generated commands, so -o json works
// on `auth status` exactly as it does on `disk list`. A wrapper program should
// not have to special-case them.
package builtin

import (
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/LeaflowNET/leaflow/cmd/leaflow/internal/extension"
	"github.com/LeaflowNET/leaflow/pkg/spec"
)

var (
	ErrCompletionFailed = errors.New("cannot install completion")

	ErrUnsupportedShell = errors.New("unsupported shell")
)

// Commands returns every top-level command.
//
// root is needed because completion is generated from the finished tree, which
// does not exist yet when these are built.
func Commands(ext *extension.Context, root *cobra.Command, version string) []*cobra.Command {
	return []*cobra.Command{
		newLoginCommand(ext),
		newLogoutCommand(ext),
		newAuthCommand(ext),
		newProjectCommand(ext),
		newContextCommand(ext),
		newCheckoutCommand(ext),
		newMCPCommand(ext, version),
		newCompletionInstallCommand(root),
		newUpdateCommand(ext, version),
	}
}

func newLogoutCommand(ext *extension.Context) *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "Sign out and revoke the refresh token",
		Long: `Remove local credentials and ask the realm to revoke the refresh token.

Access tokens already issued stay valid at each service until they expire;
that is bounded by their lifetime and is not something a client can shorten.`,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := ext.Tokens.Logout(cmd.Context()); err != nil {
				return err
			}

			return ext.Printer.Print(map[string]any{
				"logged_out": true,
			})
		},
	}
}

func newAuthCommand(ext *extension.Context) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "auth",
		Short: "Inspect credentials",
	}

	cmd.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Show the current credential state",
		Long: `Show credential state.

This reads only: it does not renew or exchange anything, because a command for
inspecting state should not change it.`,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			status, err := ext.Tokens.Status()
			if err != nil {
				return err
			}

			result := map[string]any{
				"logged_in": status.LoggedIn,
				"context":   ext.Config.CurrentName(),
			}

			if status.FromEnv {
				if status.EnvSource != "" {
					result["source"] = status.EnvSource
				} else {
					result["source"] = "LEAFLOW_TOKEN"
				}
			} else {
				result["source"] = status.Storage
			}

			if status.AuthType != "" {
				result["auth_type"] = status.AuthType
			}

			if status.Account != "" {
				result["account"] = status.Account
			}

			if status.ServiceAccountID != "" {
				result["service_account_id"] = status.ServiceAccountID
			}

			if status.KeyID != "" {
				result["key_id"] = status.KeyID
			}

			if status.LoggedIn && !status.FromEnv && status.AuthType != "service_account" {
				result["offline"] = status.Offline
			}

			if status.Project != "" {
				result["project"] = status.Project
			}

			if !status.AccountExpires.IsZero() {
				result["account_expires"] = status.AccountExpires.Format(time.RFC3339)
			}

			if !status.AccessTokenExpires.IsZero() {
				result["access_token_expires"] = status.AccessTokenExpires.Format(time.RFC3339)
			}

			return ext.Printer.Print(result)
		},
	})

	var printAccountToken bool
	printTokenCmd := &cobra.Command{
		Use:   "print-access-token",
		Short: "Print a usable Bearer token to stdout",
		Long: `Print a fresh Bearer token to stdout without formatting, suitable for curl and scripts:

    curl -H "Authorization: Bearer $(leaflow auth print-access-token)" https://iam.leaflow.cloud/api/v1/project

By default this prints a project-scoped token (exchanging or renewing as needed,
using either a signed-in user session or service account credentials). Pass
--account to print the personal Keycloak account token instead.`,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			kind := spec.AccessToken
			if printAccountToken {
				kind = spec.AccountToken
			}

			token, err := ext.Tokens.Token(cmd.Context(), kind)
			if err != nil {
				return err
			}

			_, err = fmt.Fprintln(cmd.OutOrStdout(), token)
			return err
		},
	}
	printTokenCmd.Flags().BoolVar(&printAccountToken, "account", false,
		"print the personal account token instead of a project-scoped token")
	cmd.AddCommand(printTokenCmd)

	return cmd
}
