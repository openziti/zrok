package main

import (
	"github.com/michaelquigley/df/dl"
	"github.com/openziti/zrok/v2/environment"
	"github.com/openziti/zrok/v2/rest_client_zrok/admin"
	"github.com/spf13/cobra"
)

func init() {
	adminDeleteCmd.AddCommand(newAdminDeleteNameCommand().cmd)
}

type adminDeleteNameCommand struct {
	cmd *cobra.Command
}

func newAdminDeleteNameCommand() *adminDeleteNameCommand {
	cmd := &cobra.Command{
		Use:   "name <namespaceToken> <name>",
		Short: "Delete a name in a namespace",
		Long:  "Delete any account's name in a namespace once no running share holds it\n\n" + exitCodesHelp,
		Args:  cobra.ExactArgs(2),
	}
	command := &adminDeleteNameCommand{cmd: cmd}
	cmd.Run = command.run
	return command
}

func (cmd *adminDeleteNameCommand) run(_ *cobra.Command, args []string) {
	const action = "error deleting name"
	namespaceToken := args[0]
	name := args[1]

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

	req := admin.NewDeleteNameParams().WithNamespaceToken(namespaceToken).WithName(name)
	if _, err := zrok.Admin.DeleteName(req, auth); err != nil {
		exitWithAdminFailure(action, err)
	}
	dl.Infof("deleted name '%s' in namespace '%s'", name, namespaceToken)
}
