package main

import (
	"github.com/michaelquigley/df/dl"
	"github.com/openziti/zrok/v2/environment"
	"github.com/openziti/zrok/v2/rest_client_zrok/admin"
	"github.com/spf13/cobra"
)

func init() {
	adminDeleteCmd.AddCommand(newAdminDeleteNamespaceCommand().cmd)
}

type adminDeleteNamespaceCommand struct {
	cmd *cobra.Command
}

func newAdminDeleteNamespaceCommand() *adminDeleteNamespaceCommand {
	cmd := &cobra.Command{
		Use:   "namespace <token>",
		Short: "Delete a namespace",
		Long: "Delete a namespace with its names, access grants and frontend mappings. The delete is refused, naming the\n" +
			"shares, while any share is running on a name in the namespace; end those with 'zrok2 admin delete share' first.\n\n" +
			exitCodesHelp,
		Args: cobra.ExactArgs(1),
	}
	command := &adminDeleteNamespaceCommand{cmd: cmd}
	cmd.Run = command.run
	return command
}

func (cmd *adminDeleteNamespaceCommand) run(_ *cobra.Command, args []string) {
	const action = "error deleting namespace"
	namespaceToken := args[0]

	env, err := environment.LoadRoot()
	if err != nil {
		exitWithAdminFailure(action, err)
	}
	zrok, err := env.Client()
	if err != nil {
		exitWithAdminFailure(action, err)
	}
	auth, err := getAdminAuth()
	if err != nil {
		exitWithAdminFailure(action, err)
	}

	req := admin.NewDeleteNamespaceParams()
	req.Body = admin.DeleteNamespaceBody{NamespaceToken: namespaceToken}
	if _, err := zrok.Admin.DeleteNamespace(req, auth); err != nil {
		exitWithAdminFailure(action, err)
	}
	dl.Infof("deleted namespace '%s'", namespaceToken)
}
