// Package node implements the node commands for dfsctl: the nodes of the
// installation, as each registered at its last start.
package node

import (
	"fmt"

	"github.com/cubbit/dittofs/cmd/dfsctl/cmdutil"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/spf13/cobra"
)

// table is nodes as a table.
func table(ns ...apiv1.Node) cmdutil.Table {
	t := cmdutil.Table{{"ID", "ADDRESS", "BINARY", "DOMAIN", "LAPSED"}}
	for _, n := range ns {
		t = append(t, []string{n.ID, n.Status.Address, n.Status.Binary, n.Status.Domain, cmdutil.BoolToYesNo(n.Status.Lapsed)})
	}
	return t
}

// New returns the node command. A node has no name, so get takes its ID.
func New(env cmdutil.Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "node",
		Short: "List the installation's nodes",
		Long: `List and read the installation's nodes: the address each serves on, the
binary it runs, its failure domain, and whether a takeover marked it lapsed;
and reload a node's provisioning file.`,
	}
	list := &cobra.Command{
		Use:   "list",
		Short: "List nodes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := cmdutil.NewClient(env)
			if err != nil {
				return err
			}
			all := []apiv1.Node{}
			for n, err := range c.Nodes().List(cmd.Context(), nil) {
				if err != nil {
					return fmt.Errorf("%s: %w", cmd.CommandPath(), err)
				}
				all = append(all, n)
			}
			return cmdutil.PrintOutput(cmd, all, len(all) == 0, "No nodes.", table(all...))
		},
	}
	get := &cobra.Command{
		Use:   "get <id>",
		Short: "Show a node",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := cmdutil.NewClient(env)
			if err != nil {
				return err
			}
			n, err := c.Nodes().Get(cmd.Context(), args[0])
			if err != nil {
				return fmt.Errorf("%s: node %s: %w", cmd.CommandPath(), args[0], err)
			}
			return cmdutil.PrintOutput(cmd, n.Resource, false, "", table(n.Resource))
		},
	}
	reload := &cobra.Command{
		Use:   "reload-provisioning <id>",
		Short: "Reload a node's provisioning file",
		Long: `Reload the provisioning file the node's bootstrap names, as the node
applies it at start: an operation the node runs, which ends succeeded with
the source, revision and hash it applied, or failed naming the refusal, the
records left as they were. The command prints the operation's ID, or, with
--wait, follows it to its end.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := cmdutil.NewClient(env)
			if err != nil {
				return err
			}
			res, err := c.Nodes().Action(cmd.Context(), args[0], "reload-provisioning", nil, "")
			if err != nil {
				return fmt.Errorf("%s: node %s: %w", cmd.CommandPath(), args[0], err)
			}
			if res.Operation == nil {
				return fmt.Errorf("%s: node %s: the reload started no operation", cmd.CommandPath(), args[0])
			}
			return cmdutil.Follow(cmd, c, res.Operation)
		},
	}
	cmdutil.AddWait(reload)
	cmd.AddCommand(list, get, reload)
	return cmd
}
