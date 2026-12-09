package main

import (
	"github.com/michaelquigley/df/dl"
	"github.com/openziti/zrok/v2/environment"
	"github.com/openziti/zrok/v2/rest_client_zrok/admin"
	"github.com/spf13/cobra"
)

func init() {
	adminDeleteCmd.AddCommand(newAdminDeleteShareCommand().cmd)
}

type adminDeleteShareCommand struct {
	cmd *cobra.Command
}

func newAdminDeleteShareCommand() *adminDeleteShareCommand {
	cmd := &cobra.Command{
		Use:   "share <shareToken>",
		Short: "Delete any account's share",
		Long: "Delete any account's share, as 'zrok2 delete share' does for the account's own. This does not stop the\n" +
			"account from creating the share again; to keep an account off a closed namespace, remove its grant first.\n\n" +
			exitCodesHelp,
		Args: cobra.ExactArgs(1),
	}
	command := &adminDeleteShareCommand{cmd: cmd}
	cmd.Run = command.run
	return command
}

func (cmd *adminDeleteShareCommand) run(_ *cobra.Command, args []string) {
	const action = "error deleting share"
	shareToken := args[0]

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

	req := admin.NewDeleteShareParams().WithShareToken(shareToken)
	if _, err := zrok.Admin.DeleteShare(req, auth); err != nil {
		exitWithAdminFailure(action, err)
	}
	dl.Infof("deleted share '%s'", shareToken)
}
