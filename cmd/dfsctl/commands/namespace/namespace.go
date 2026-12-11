// Package namespace implements the namespace commands for dfsctl: the
// namespaces shares keep their content in, each on a remote store.
package namespace

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/cubbit/dittofs/cmd/dfsctl/cmdutil"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/spf13/cobra"
)

// encryptsKey is the namespace's bound encrypts setting, which --encrypts
// sets.
const encryptsKey = "encrypts"

// table is namespaces as a table.
func table(ns ...apiv1.Namespace) cmdutil.Table {
	t := cmdutil.Table{{"ID", "STORE", "SETTINGS"}}
	for _, n := range ns {
		t = append(t, []string{n.ID, n.Spec.Store, strings.Join(slices.Sorted(maps.Keys(n.Spec.Settings)), ",")})
	}
	return t
}

// New returns the namespace command. A namespace has no name, so each
// command takes its ID. A namespace's spec is fixed at its creation.
func New(env cmdutil.Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "namespace",
		Short: "Manage namespaces",
		Long: `Create, list, read and delete namespaces.

A namespace is created on a remote store with its bound settings, such as its
prefix and whether it encrypts, which are fixed from then on.

Examples:
  # Create a namespace on a store whose chain does not encrypt
  dfsctl namespace create --store 0b5c1a7e-2f4d-4c8e-9a1b-3c5d7e9f1a2b --setting remote.prefix=builds/ --encrypts=false

  # Create one on a store whose remote.transforms hold aes-gcm
  dfsctl namespace create --store 0b5c1a7e-2f4d-4c8e-9a1b-3c5d7e9f1a2b --setting remote.prefix=vault/ --encrypts

  # List the namespaces
  dfsctl namespace list`,
	}
	create := &cobra.Command{
		Use:   "create",
		Short: "Create a namespace on a remote store",
		Long: `Create a namespace on the remote store --store names, with its settings, each
--setting key=value, a value that is JSON taken as it is and any other as a
string.

--encrypts states whether the namespace encrypts, which is required and must
match whether the store's remote.transforms hold an encrypt-stage transform,
such as aes-gcm. It never changes after the namespace is created.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			store, _ := cmd.Flags().GetString("store")
			pairs, _ := cmd.Flags().GetStringArray("setting")
			settings, err := cmdutil.Settings(pairs)
			if err != nil {
				return fmt.Errorf("%s: %w", cmd.CommandPath(), err)
			}
			if cmd.Flags().Changed("encrypts") {
				if _, dup := settings[encryptsKey]; dup {
					return fmt.Errorf("%s: --setting %s is not taken: state it with --encrypts alone", cmd.CommandPath(), encryptsKey)
				}
				enc, _ := cmd.Flags().GetBool("encrypts")
				settings[encryptsKey] = json.RawMessage(strconv.FormatBool(enc))
			}
			c, _, err := cmdutil.NewClient(env)
			if err != nil {
				return err
			}
			n, err := c.Namespaces().Create(cmd.Context(), apiv1.NamespaceSpec{Store: store, Settings: settings})
			if err != nil {
				return fmt.Errorf("%s: %w", cmd.CommandPath(), err)
			}
			return cmdutil.PrintOutput(cmd, n.Resource, false, "", table(n.Resource))
		},
	}
	create.Flags().String("store", "", "The ID of the remote store the namespace is created on")
	create.Flags().StringArray("setting", nil, "A setting of the namespace, key=value (repeatable)")
	create.Flags().Bool("encrypts", false, "Whether the namespace encrypts, as its store's chain does (required; fixed at creation)")
	_ = create.MarkFlagRequired("store")
	_ = create.MarkFlagRequired("encrypts")

	list := &cobra.Command{
		Use:   "list",
		Short: "List namespaces",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := cmdutil.NewClient(env)
			if err != nil {
				return err
			}
			all := []apiv1.Namespace{}
			for n, err := range c.Namespaces().List(cmd.Context(), nil) {
				if err != nil {
					return fmt.Errorf("%s: %w", cmd.CommandPath(), err)
				}
				all = append(all, n)
			}
			return cmdutil.PrintOutput(cmd, all, len(all) == 0, "No namespaces.", table(all...))
		},
	}

	get := &cobra.Command{
		Use:   "get <id>",
		Short: "Show a namespace",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := cmdutil.NewClient(env)
			if err != nil {
				return err
			}
			n, err := c.Namespaces().Get(cmd.Context(), args[0])
			if err != nil {
				return fmt.Errorf("%s: namespace %s: %w", cmd.CommandPath(), args[0], err)
			}
			return cmdutil.PrintOutput(cmd, n.Resource, false, "", table(n.Resource))
		},
	}

	del := &cobra.Command{
		Use:   "delete <id>",
		Short: "Delete a namespace no share names",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := cmdutil.NewClient(env)
			if err != nil {
				return err
			}
			n, err := c.Namespaces().Get(cmd.Context(), args[0])
			if err != nil {
				return fmt.Errorf("%s: namespace %s: %w", cmd.CommandPath(), args[0], err)
			}
			force, _ := cmd.Flags().GetBool("force")
			return cmdutil.RunDeleteWithConfirmation(cmd, env, "namespace", args[0], force, func() (*apiv1.Operation, error) {
				op, err := c.Namespaces().Delete(cmd.Context(), args[0], n.ETag)
				if err != nil {
					return nil, fmt.Errorf("%s: namespace %s: %w", cmd.CommandPath(), args[0], err)
				}
				return op, cmdutil.Follow(cmd, c, op)
			})
		},
	}
	cmdutil.AddWait(del)
	del.Flags().BoolP("force", "f", false, "Delete without asking for confirmation")

	cmd.AddCommand(create, list, get, del)
	return cmd
}
