package main

import (
	"fmt"
	"os"
	"time"

	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/openziti/zrok/v2/environment"
	"github.com/openziti/zrok/v2/rest_client_zrok/admin"
	"github.com/spf13/cobra"
)

func init() {
	adminListCmd.AddCommand(newAdminListNamesCommand().cmd)
}

type adminListNamesCommand struct {
	cmd *cobra.Command
}

func newAdminListNamesCommand() *adminListNamesCommand {
	cmd := &cobra.Command{
		Use:   "names <namespaceToken> [<accountEmail>]",
		Short: "List names in a namespace",
		Long:  "List the names in a namespace with their owners and the shares holding them\n\n" + exitCodesHelp,
		Args:  cobra.RangeArgs(1, 2),
	}
	command := &adminListNamesCommand{cmd: cmd}
	cmd.Run = command.run
	return command
}

func (cmd *adminListNamesCommand) run(_ *cobra.Command, args []string) {
	const action = "error listing names"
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

	req := admin.NewListNamesParams().WithNamespaceToken(args[0])
	if len(args) == 2 {
		req.SetEmail(&args[1])
	}
	resp, err := zrok.Admin.ListNames(req, auth)
	if err != nil {
		exitWithAdminFailure(action, err)
	}

	fmt.Println()
	t := table.NewWriter()
	t.SetOutputMirror(os.Stdout)
	t.SetStyle(table.StyleRounded)
	t.AppendHeader(table.Row{"Name", "Account", "Share Token", "Reserved", "Created At"})
	for _, name := range resp.Payload {
		created := time.Unix(*name.CreatedAt, 0).Format("2006-01-02 15:04:05")
		t.AppendRow(table.Row{*name.Name, *name.AccountEmail, *name.ShareToken, *name.Reserved, created})
	}
	t.Render()
	fmt.Println()
}
