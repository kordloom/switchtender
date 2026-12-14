package server

import (
	"context"
)

// HostExecutionRemedy names the two settings that move a run with no image of its own into a
// container, for the startup warning and the doctor finding alike.
const HostExecutionRemedy = "Set --allow-container-ee and --default-image to run them in a " +
	"container, or send them through a queue to a worker on another machine. See " +
	"docs/threat-model.md."

// RunsOnHost reports whether an executor with these settings runs work on its own host as its own
// OS user: true unless container execution is allowed and a default image catches every run that
// pins none. A default image with container execution off is refused at startup, and it is
// reported here as host execution rather than as isolation, since nothing there runs in a container.
func RunsOnHost(allowContainer bool, defaultImage string) bool {
	return !allowContainer || defaultImage == ""
}

// runExecutionState is how this server executes runs that pin no image of their own.
type runExecutionState struct {
	// allowContainer is the value of --allow-container-ee.
	allowContainer bool
	// defaultImage is the value of --default-image.
	defaultImage string
}

// WithRunExecution tells the doctor whether container execution is allowed and which fallback image
// applies, so it can warn when runs execute on the server host as the server's own OS user.
func WithRunExecution(allowContainer bool, defaultImage string) Option {
	return func(srv *Server) {
		srv.runExecution = &runExecutionState{allowContainer: allowContainer, defaultImage: defaultImage}
	}
}

// runExecutionCheck is the doctor check that warns when runs execute on the server host. Nil state,
// a server nobody told, finds nothing.
func runExecutionCheck(re *runExecutionState) doctorCheck {
	return func(context.Context) (doctorCheckResult, error) {
		if re == nil || !RunsOnHost(re.allowContainer, re.defaultImage) {
			return doctorCheckResult{}, nil
		}
		return doctorCheckResult{Findings: []doctorFinding{{
			Severity: "warning", ObjectType: "install", ObjectID: "run-execution",
			ObjectName: "run execution",
			Problem: "Runs execute on the server host. A run with no image of its own (bash, python, " +
				"playbooks, and the other built-in tools) runs as the server's OS user on this " +
				"machine, with that account's access to the database and keys, so anyone who can " +
				"start one without a hold can do what that account can. " + HostExecutionRemedy,
			FixPath: "/ui/docs/threat-model",
		}}}, nil
	}
}
