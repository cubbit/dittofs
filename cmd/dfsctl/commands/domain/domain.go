// Package domain implements the domain commands for dfsctl: the
// installation's actions on its directory and its domain join, each an
// operation, and the keytab Kerberos tickets are accepted with.
package domain

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"

	"github.com/cubbit/dittofs/cmd/dfsctl/cmdutil"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/node/apiv1/client"
	"github.com/spf13/cobra"
)

// New returns the domain command.
func New(env cmdutil.Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "domain",
		Short: "Resolve principals, test the directory, join or leave the domain, and set the keytab",
		Long: `Act on the installation's directory, its domain join and its keytab.

Each command but the keytab's starts an operation and prints it; with --wait
it follows the operation to its end, and 'dfsctl operation wait <id>' resumes
an interrupted wait.

Examples:
  # Find a directory user's SID
  dfsctl domain resolve 'CORP\bob' --wait

  # Join the domain as an administrator (prompts for the password)
  dfsctl domain join --user administrator@corp.example.com --wait

  # Join with a computer account an administrator created
  dfsctl domain join --offline --account FILESRV --password-file machine.txt

  # Leave the domain, disabling the computer account (prompts for the password)
  dfsctl domain leave --user administrator@corp.example.com --wait

  # Leave without asking a domain controller
  dfsctl domain leave --offline

  # Import a keytab exported by ktpass or kadmin
  dfsctl domain import-keytab --keytab-file /etc/dittofs/dittofs.keytab

  # Replace it: delete the stored keytab, then import the new one
  dfsctl domain delete-keytab --force
  dfsctl domain import-keytab --keytab-file new.keytab`,
	}

	resolve := &cobra.Command{
		Use:   "resolve [DOMAIN\\name]",
		Short: "Resolve a directory principal by name or by SID",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var p apiv1.ResolvePrincipalParams
			p.SID, _ = cmd.Flags().GetString("sid")
			if len(args) == 1 {
				p.Name = args[0]
			}
			if (p.Name == "") == (p.SID == "") {
				return fmt.Errorf("%s: takes a principal's name or --sid, exactly one", cmd.CommandPath())
			}
			return run(cmd, env, "resolve-principal", p)
		},
	}
	resolve.Flags().String("sid", "", "The principal's SID, in place of its name")

	test := &cobra.Command{
		Use:   "test",
		Short: "Test the installation's directory",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd, env, "test-directory", nil)
		},
	}

	join := &cobra.Command{
		Use:   "join",
		Short: "Join the installation to the domain",
		Long: `Join the installation to the directory's domain.

Online, the default, creates the computer account as the administrator --user
names, whose password is read from --password-file or a prompt. With --offline
the join takes a computer account an administrator created, and the password
read is that account's. The password is sent once, with no idempotency key, so
the server keeps no record of the request.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			offline, _ := cmd.Flags().GetBool("offline")
			var body apiv1.JoinDomain
			body.Spec.Mode = apiv1.JoinOnline
			if offline {
				body.Spec.Mode = apiv1.JoinOffline
			}
			body.Spec.Account, _ = cmd.Flags().GetString("account")
			body.Spec.OU, _ = cmd.Flags().GetString("ou")
			body.Spec.DNSHostName, _ = cmd.Flags().GetString("dns-host-name")
			body.Spec.Takeover, _ = cmd.Flags().GetBool("takeover")
			body.Credential.User, _ = cmd.Flags().GetString("user")
			// Before the password's prompt, which the server's own refusal
			// of the same would come after.
			switch {
			case offline && body.Credential.User != "":
				return fmt.Errorf("%s: --user names an online join's administrator; an offline join takes only the computer account's password", cmd.CommandPath())
			case !offline && body.Credential.User == "":
				return fmt.Errorf("%s: an online join takes the administrator's name; pass --user, or --offline", cmd.CommandPath())
			}
			label := "administrator's password"
			if offline {
				label = "computer account's password"
			}
			pw, err := cmdutil.NewSecrets(env).Read(cmd, "password-file", label)
			if err != nil {
				return err
			}
			body.Credential.Password = pw
			return run(cmd, env, "join-domain", body, client.WithoutIdempotencyKey())
		},
	}
	join.Flags().Bool("offline", false, "Take a computer account an administrator created")
	join.Flags().String("user", "", "The administrator an online join creates the computer account as")
	join.Flags().String("password-file", "", "File holding the password (prompts without it)")
	join.Flags().String("account", "", "The computer account's name (defaults to the installation's)")
	join.Flags().String("ou", "", "The organisational unit of an online join's computer account")
	join.Flags().String("dns-host-name", "", "The DNS host name of an online join's computer account")
	join.Flags().Bool("takeover", false, "Replace a join the installation holds, and online an account of that name it did not create")

	leave := &cobra.Command{
		Use:   "leave",
		Short: "Leave the domain",
		Long: `Leave the directory's domain: the installation stops acting as its
computer account at once.

Online, the default, then disables the computer account, or deletes it with
--delete, as the administrator --user names, whose password is read from
--password-file or a prompt. The password is sent once, with no idempotency
key, so the server keeps no record of the request. With --offline no domain
controller is asked and the account is left as it is, for an administrator to
disable or delete; it takes no credential and no --delete.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			offline, _ := cmd.Flags().GetBool("offline")
			var body apiv1.LeaveDomain
			body.Spec.Mode = apiv1.JoinOnline
			if offline {
				body.Spec.Mode = apiv1.JoinOffline
			}
			body.Spec.Delete, _ = cmd.Flags().GetBool("delete")
			body.Credential.User, _ = cmd.Flags().GetString("user")
			pwFile, _ := cmd.Flags().GetString("password-file")
			// Before the password's prompt, which the server's own refusal
			// of the same would come after.
			switch {
			case offline && (body.Credential.User != "" || pwFile != ""):
				return fmt.Errorf("%s: --user and --password-file name an online leave's administrator; an offline leave takes no credential", cmd.CommandPath())
			case !offline && body.Credential.User == "":
				return fmt.Errorf("%s: an online leave takes the administrator's name; pass --user, or --offline", cmd.CommandPath())
			}
			if !offline {
				pw, err := cmdutil.NewSecrets(env).Read(cmd, "password-file", "administrator's password")
				if err != nil {
					return err
				}
				body.Credential.Password = pw
			}
			return run(cmd, env, "leave-domain", body, client.WithoutIdempotencyKey())
		},
	}
	leave.Flags().Bool("offline", false, "Ask no domain controller, leaving the computer account as it is")
	leave.Flags().Bool("delete", false, "Delete the computer account rather than disable it")
	leave.Flags().String("user", "", "The administrator an online leave disables or deletes the computer account as")
	leave.Flags().String("password-file", "", "File holding the administrator's password (prompts without it)")

	rotate := &cobra.Command{
		Use:   "rotate-machine-password",
		Short: "Rotate the computer account's password",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd, env, "rotate-machine-password", nil)
		},
	}

	for _, c := range []*cobra.Command{resolve, test, join, leave, rotate} {
		cmdutil.AddWait(c)
	}
	cmd.AddCommand(resolve, test, join, leave, rotate, newImportKeytabCmd(env), newDeleteKeytabCmd(env))
	return cmd
}

// maxKeytab is the largest keytab file import-keytab reads: far above any
// real keytab, and its base64 form well inside the API's 1 MiB request body.
const maxKeytab = 512 << 10

// readKeytab reads the keytab file path names, refusing one larger than
// maxKeytab before more than maxKeytab+1 bytes of it are read.
func readKeytab(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	kt, err := io.ReadAll(io.LimitReader(f, maxKeytab+1))
	if err == nil && len(kt) > maxKeytab {
		clear(kt)
		err = fmt.Errorf("%s: larger than %d bytes, not a keytab", path, maxKeytab)
	}
	return kt, err
}

func newImportKeytabCmd(env cmdutil.Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "import-keytab",
		Short: "Import the keytab Kerberos tickets are accepted with",
		Long: `Import the keytab --keytab-file names as the installation's keytab, which
identity accepts Kerberos tickets with. The server seals it and refuses a file
that is not a keytab of AES keys alone, or one holding a key for a name of the
joined computer account. The command prints the stored keytab's reference and
version, never its keys.

A keytab already imported is not replaced: the import is refused, so run
'dfsctl domain delete-keytab' first, then import the new one.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, _ := cmd.Flags().GetString("keytab-file")
			kt, err := readKeytab(path)
			if err != nil {
				return fmt.Errorf("%s: %w", cmd.CommandPath(), err)
			}
			// decision: only the file's bytes are cleared. The request body
			// the client encodes, the keytab in base64 inside JSON, and the
			// HTTP transport's buffers stay in memory until they are
			// collected: the client owns them and exposes no way to clear
			// them. The process is short-lived and the keytab's holder ran
			// it. Overturned if dfsctl ever runs long-lived, holding keytabs.
			defer clear(kt)
			c, _, err := cmdutil.NewClient(env)
			if err != nil {
				return err
			}
			ref, _, err := c.SetKeytab(cmd.Context(), kt, "*")
			if cmdutil.HasStatus(err, http.StatusConflict) {
				err = fmt.Errorf("a keytab is already imported; run 'dfsctl domain delete-keytab' first, then import this one: %w", err)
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

func newDeleteKeytabCmd(env cmdutil.Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "delete-keytab",
		Short: "Delete the installation's keytab",
		Long: `Delete the installation's keytab: Kerberos tickets for its names are refused
from then on, and a new keytab can be imported. The delete names the version
the command reads, so a keytab imported since is not deleted.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := cmdutil.NewClient(env)
			if err != nil {
				return err
			}
			s, err := c.Settings(client.ScopeInstallation, "").Get(cmd.Context(), "identity.keytab")
			if cmdutil.HasStatus(err, http.StatusNotFound) {
				return fmt.Errorf("%s: no keytab is imported", cmd.CommandPath())
			}
			if err != nil {
				return fmt.Errorf("%s: %w", cmd.CommandPath(), err)
			}
			// The delete is tagged with the keytab's version, which the
			// setting naming it holds, not with the setting's own tag.
			var ref apiv1.SecretRef
			if err := json.Unmarshal(s.Spec.Value, &ref); err != nil {
				return fmt.Errorf("%s: identity.keytab: %w", cmd.CommandPath(), err)
			}
			force, _ := cmd.Flags().GetBool("force")
			return cmdutil.RunDeleteWithConfirmation(cmd, env, "keytab", ref.Ref, force, func() (*apiv1.Operation, error) {
				return nil, c.DeleteKeytab(cmd.Context(), strconv.Quote(strconv.FormatUint(ref.Version, 10)))
			})
		},
	}
	cmd.Flags().BoolP("force", "f", false, "Delete without asking")
	return cmd
}

// run runs verb on the installation with body and follows the operation it
// starts.
func run(cmd *cobra.Command, env cmdutil.Env, verb string, body any, opts ...client.CallOption) error {
	c, _, err := cmdutil.NewClient(env)
	if err != nil {
		return err
	}
	op, err := c.InstallationAction(cmd.Context(), verb, body, opts...)
	if err != nil {
		return fmt.Errorf("%s: %w", cmd.CommandPath(), err)
	}
	return cmdutil.Follow(cmd, c, op)
}
