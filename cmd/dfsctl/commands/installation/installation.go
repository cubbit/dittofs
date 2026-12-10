// Package installation implements the installation commands for dfsctl:
// the actions on the installation as a whole that no other noun owns, the
// signing key's rotation and the keytab's import among them.
package installation

import (
	"fmt"
	"net/http"
	"os"

	"github.com/cubbit/dittofs/cmd/dfsctl/cmdutil"
	"github.com/spf13/cobra"
)

// New returns the installation command.
func New(env cmdutil.Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "installation",
		Short: "Act on the installation as a whole",
	}
	rotate := &cobra.Command{
		Use:   "rotate-signing-key",
		Short: "Rotate the key access tokens are signed with",
		Long: `Rotate the installation's signing key, the key every node signs and verifies
access tokens with. The rotation is an operation: a new key signs from its
start, and the old one verifies the tokens it signed until they have expired,
about 15 minutes, when the operation ends. The command prints the operation's
ID, or, with --wait, follows it to its end.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := cmdutil.NewClient(env)
			if err != nil {
				return err
			}
			op, err := c.InstallationAction(cmd.Context(), "rotate-signing-key", nil)
			if err != nil {
				return fmt.Errorf("%s: %w", cmd.CommandPath(), err)
			}
			return cmdutil.Follow(cmd, c, op)
		},
	}
	cmdutil.AddWait(rotate)
	cmd.AddCommand(rotate, newImportKeytabCmd(env))
	return cmd
}

func newImportKeytabCmd(env cmdutil.Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "import-keytab",
		Short: "Import the keytab Kerberos tickets are accepted with",
		Long: `Import the keytab --keytab-file names as the installation's keytab, which identity
accepts Kerberos tickets with. The server seals it and refuses a file that is
not a keytab of AES keys alone, or one holding a key for a name of the joined
computer account. The command prints the stored keytab's reference and
version, never its keys.

A keytab already imported is not replaced: the import is refused. dfsctl has
no command that deletes the stored keytab, so delete it through the management
API (DELETE /api/v1/installation/keytab), then import the new one.

Examples:
  # Import a keytab exported by ktpass or kadmin
  dfsctl installation import-keytab --keytab-file /etc/dittofs/dittofs.keytab`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, _ := cmd.Flags().GetString("keytab-file")
			kt, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("%s: %w", cmd.CommandPath(), err)
			}
			defer clear(kt)
			c, _, err := cmdutil.NewClient(env)
			if err != nil {
				return err
			}
			ref, _, err := c.SetKeytab(cmd.Context(), kt, "*")
			if cmdutil.HasStatus(err, http.StatusConflict) {
				return fmt.Errorf("%s: a keytab is already imported; delete it through the API first, then import this one: %w", cmd.CommandPath(), err)
			}
			if err != nil {
				return fmt.Errorf("%s: %w", cmd.CommandPath(), err)
			}
			return cmdutil.PrintOutput(cmd, ref, false, "", cmdutil.Table{{"REF", "VERSION"}, {ref.Ref, fmt.Sprint(ref.Version)}})
		},
	}
	cmd.Flags().String("keytab-file", "", "The keytab file, of AES keys alone")
	_ = cmd.MarkFlagRequired("keytab-file")
	return cmd
}
