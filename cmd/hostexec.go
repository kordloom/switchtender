package cmd

import (
	"fmt"
	"os/user"

	"go.uber.org/zap"

	"github.com/kordloom/switchtender/internal/server"
)

// workerHostExecutionRemedy names the settings that move a worker's unpinned runs into a container.
// A worker is already the separate executor the server's remedy offers, so it names only the flags.
const workerHostExecutionRemedy = "Set --allow-container-ee and --default-image on this worker to " +
	"run them in a container. See docs/threat-model.md."

// checkDefaultImage refuses a fallback image with container execution off. Every run that pins no
// image takes the fallback, and a run with an image is refused when containers are off, so such an
// executor would refuse every run it was handed rather than run any of them.
func checkDefaultImage(allowContainer bool, defaultImage string) error {
	if defaultImage == "" || allowContainer {
		return nil
	}
	return fmt.Errorf("%w: --default-image %q is set without --allow-container-ee, so every run "+
		"would be refused: a run that pins no image takes the default image, and container "+
		"execution is off. Add --allow-container-ee, or drop --default-image to run unpinned runs "+
		"on this host", ErrUsage, defaultImage)
}

// hostExecutionMessage is the startup warning for an executor that runs work on its own host. holds
// names what the executor's account can reach, and remedy says how to move the runs off the host.
func hostExecutionMessage(holds, remedy string) string {
	return "runs execute on this host: a run with no image of its own (bash, python, playbooks, " +
		"and the other built-in tools) runs as this OS user on this machine, with that account's " +
		"access to " + holds + ". " + remedy
}

// warnHostExecution logs one warning when runs with these settings execute on this host as this
// process's OS user, and nothing when every run executes in a container.
func warnHostExecution(log *zap.Logger, allowContainer bool, defaultImage, holds, remedy string) {
	if !server.RunsOnHost(allowContainer, defaultImage) {
		return
	}
	fields := []zap.Field{
		zap.Bool("allow_container_ee", allowContainer),
		zap.String("default_image", defaultImage),
	}
	if u, err := user.Current(); err == nil {
		fields = append(fields, zap.String("os_user", u.Username))
	}
	log.Warn(hostExecutionMessage(holds, remedy), fields...)
}

// workerHolds names what a worker's account can reach. A relay worker opens no database and holds
// its token and delivery keys instead.
func workerHolds(serverURL string) string {
	if serverURL != "" {
		return "the worker token and delivery keys"
	}
	return "the database and keys"
}
