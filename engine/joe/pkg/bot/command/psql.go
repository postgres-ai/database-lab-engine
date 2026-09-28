/*
2019 © Postgres.ai
*/

package command

import (
	"fmt"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"

	"gitlab.com/postgres-ai/database-lab/v3/joe/pkg/connection"
	"gitlab.com/postgres-ai/database-lab/v3/joe/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/joe/pkg/services/platform"
	"gitlab.com/postgres-ai/database-lab/v3/joe/pkg/transmission"
	"gitlab.com/postgres-ai/database-lab/v3/joe/pkg/util/text"
)

// Transmit transmits to runner a psql command.
func Transmit(cmd *platform.Command, msg *models.Message, msgSvc connection.Messenger, runner transmission.Runner) error {
	transmissionCmd := cmd.Command + " " + cmd.Query
	if err := transmission.ValidateCommand(transmissionCmd); err != nil {
		return err
	}

	output, err := runner.Run(transmissionCmd)
	if err != nil {
		log.Err(err)
		return err
	}

	cmd.Response = output

	cmdPreview, trnd := text.CutText(output, PlanSize, SeparatorPlan)

	msg.AppendText(fmt.Sprintf("*Command output:*\n```%s```", cmdPreview))

	if err = msgSvc.UpdateText(msg); err != nil {
		log.Err("Show command output:", err)
		return err
	}

	fileCmdPermalink, err := msgSvc.AddArtifact("command", output, msg.ChannelID, msg.MessageID)
	if err != nil {
		log.Err("File upload failed:", err)
		return err
	}

	detailsText := ""
	if trnd {
		detailsText = " " + CutText
	}

	msg.AppendText(fmt.Sprintf("<%s|Full command output>%s\n", fileCmdPermalink, detailsText))

	if err = msgSvc.UpdateText(msg); err != nil {
		log.Err("File: ", err)
		return err
	}

	return nil
}
