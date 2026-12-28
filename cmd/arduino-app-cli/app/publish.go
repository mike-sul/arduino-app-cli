// This file is part of arduino-app-cli.
//
// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package app

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/arduino/arduino-app-cli/cmd/arduino-app-cli/completion"
	"github.com/arduino/arduino-app-cli/cmd/arduino-app-cli/internal/servicelocator"
	"github.com/arduino/arduino-app-cli/cmd/feedback"
	"github.com/arduino/arduino-app-cli/internal/orchestrator"
	"github.com/arduino/arduino-app-cli/internal/orchestrator/config"
	"github.com/arduino/arduino-app-cli/internal/platform"
)

func newPublishCmd(cfg config.Configuration) *cobra.Command {
	var target string

	cmd := &cobra.Command{
		Use:   "publish app_path registry/[repo/]name:tag",
		Short: "Publish an Arduino App to a container registry as a compose app",
		Long: `Publish an Arduino App to a container registry as a compose app.

A compose app is the app folder, its python environment and a docker-compose.yml
with the images pinned by digest. A device needs docker, composectl and the Arduino
router to run it, and not this tool. The name in the reference is the name of the app
on the device.

The sketch of an app is flashed each time the app starts, with the openocd of the
device. It is supported for the ventunoq only.

An app with a secret, a third-party brick or a model that is not part of a container
image cannot be published.

To update an app on a device, stop it before installing the new version. The
containers run the app from its folder, so a running app would see the files
change and keep running the old code.`,
		Example: "  arduino-app-cli app publish user:my-app registry.example.com/apps/my-app:v1",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			appToPublish, err := Load(args[0])
			if err != nil {
				feedback.Fatal(err.Error(), feedback.ErrBadArgument)
			}
			// First: creating it is what fills the asset dir the indexes are read from.
			provisioner := servicelocator.GetProvisioner()
			out, _, getResult := feedback.OutputStreams()

			// The publishing library prints its progress to the standard output, which is
			// for the result alone.
			stdout := os.Stdout                   // nolint:forbidigo
			os.Stdout = os.Stderr                 // nolint:forbidigo
			defer func() { os.Stdout = stdout }() // nolint:forbidigo

			result, err := orchestrator.PublishApp(
				cmd.Context(),
				servicelocator.GetDockerClient(),
				provisioner,
				appToPublish,
				orchestrator.PublishAppRequest{Target: target, Ref: args[1]},
				cfg,
				func(message orchestrator.StreamMessage) {
					if message.GetType() == orchestrator.InfoType {
						fmt.Fprintln(out, "[INFO]", message.GetData())
					}
				},
			)
			if err != nil {
				if errors.Is(err, orchestrator.ErrBadRequest) {
					feedback.Fatal(err.Error(), feedback.ErrBadArgument)
				}
				feedback.Fatal(fmt.Sprintf("[ERROR] %s", err), feedback.ErrGeneric)
			}
			feedback.PrintResult(publishAppResult{PublishAppResult: result, Output: getResult()})
			return nil
		},
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			if len(args) != 0 {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			return completion.ApplicationNames(cfg)(cmd, args, toComplete)
		},
	}

	cmd.Flags().StringVar(&target, "target", "", fmt.Sprintf("Board the app is published for (%s). Defaults to the board running the command", strings.Join(platform.SupportedBoards(), ", ")))

	return cmd
}

type publishAppResult struct {
	orchestrator.PublishAppResult
	Output *feedback.OutputStreamsResult `json:"output,omitempty"`
}

func (r publishAppResult) String() string {
	return fmt.Sprintf("✓ App %s published as %s", r.Name, r.URI)
}

func (r publishAppResult) Data() any {
	return r
}
