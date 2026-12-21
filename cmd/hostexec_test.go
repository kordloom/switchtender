package cmd

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/kordloom/switchtender/internal/server"
)

// TestCheckDefaultImage pins that a fallback image with container execution off is refused, since
// every run would then be refused, and that every other combination starts.
func TestCheckDefaultImage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		Want           error
		DefaultImage   string
		AllowContainer bool
	}{{ // Test 0: Nothing set, the default install, starts.
		Want: nil,
	}, { // Test 1: Containers allowed with no fallback image starts.
		AllowContainer: true,
	}, { // Test 2: Both set, every unpinned run in a container, starts.
		AllowContainer: true, DefaultImage: "ghcr.io/example/ee:1",
	}, { // Test 3: A fallback image with containers off would refuse every run.
		DefaultImage: "ghcr.io/example/ee:1", Want: ErrUsage,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			err := checkDefaultImage(test.AllowContainer, test.DefaultImage)
			if !errors.Is(err, test.Want) || (test.Want == nil && err != nil) {
				t.Fatalf("checkDefaultImage() = %v, want %v", err, test.Want)
			}
			if err != nil {
				for _, w := range []string{"--default-image", "--allow-container-ee", "refused"} {
					if !strings.Contains(err.Error(), w) {
						t.Errorf("error %q does not say %q", err, w)
					}
				}
			}
		})
	}
}

// TestServeWarnsOfDefaultImageWithoutContainers pins that serve starts with a fallback image and
// container execution off, and says what that means. The image is pinned onto runs that a worker
// then executes, so refusing to start took down a server that only hands work out.
func TestServeWarnsOfDefaultImageWithoutContainers(t *testing.T) {
	// Not parallel: the checks read package-level flag variables.
	tests := []struct {
		DefaultImage   string
		AllowContainer bool
		WantWarn       bool
	}{{ // Test 0: A fallback image with containers off.
		DefaultImage: "ghcr.io/example/ee:1", WantWarn: true,
	}, { // Test 1: Both flags set.
		DefaultImage: "ghcr.io/example/ee:1", AllowContainer: true,
	}, { // Test 2: Neither flag set.
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			setBool(t, &serveAllowContainerEE, test.AllowContainer)
			setString(t, &serveDefaultImage, test.DefaultImage)
			if err := checkServeChoices(); err != nil {
				t.Fatalf("checkServeChoices() = %v, want nil", err)
			}
			core, logs := observer.New(zap.DebugLevel)
			warnServeExecution(zap.New(core))
			got := logs.FilterMessage(defaultImageMessage).Len() == 1
			if diff := cmp.Diff(test.WantWarn, got); diff != "" {
				t.Errorf("warning mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestWarnHostExecution pins the startup warning: one warning naming the OS user's reach, the two
// flags, and the threat model whenever runs execute on the host, and silence when every run
// executes in a container.
func TestWarnHostExecution(t *testing.T) {
	t.Parallel()
	tests := []struct {
		DefaultImage   string
		Holds          string
		Remedy         string
		WantWords      []string
		AllowContainer bool
		WantWarn       bool
	}{{ // Test 0: The default install runs everything on the host.
		Holds: "the database and keys", Remedy: server.HostExecutionRemedy, WantWarn: true,
		WantWords: []string{"this OS user", "the database and keys", "bash", "playbooks",
			"--allow-container-ee", "--default-image", "worker on another machine",
			"docs/threat-model.md"},
	}, { // Test 1: Containers allowed with no fallback image still leave unpinned runs on the host.
		AllowContainer: true, Holds: "the database and keys", Remedy: server.HostExecutionRemedy,
		WantWarn: true, WantWords: []string{"this OS user", "--default-image"},
	}, { // Test 2: A relay worker names what it holds and only its own flags.
		Holds: workerHolds("https://switchtender.example.com"), Remedy: workerHostExecutionRemedy,
		WantWarn: true, WantWords: []string{"the worker token and delivery keys",
			"on this worker", "--allow-container-ee", "--default-image", "docs/threat-model.md"},
	}, { // Test 3: Negative control: both flags set, every run in a container, no warning.
		AllowContainer: true, DefaultImage: "ghcr.io/example/ee:1", Holds: "the database and keys",
		Remedy: server.HostExecutionRemedy,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			core, logs := observer.New(zap.DebugLevel)
			warnHostExecution(zap.New(core), test.AllowContainer, test.DefaultImage, test.Holds,
				test.Remedy)
			entries := logs.All()
			if !test.WantWarn {
				if diff := cmp.Diff(0, len(entries)); diff != "" {
					t.Errorf("log entries (-want +got):\n%s", diff)
				}
				return
			}
			if len(entries) != 1 || entries[0].Level != zapcore.WarnLevel {
				t.Fatalf("log entries = %+v, want one warning", entries)
			}
			for _, w := range test.WantWords {
				if !strings.Contains(entries[0].Message, w) {
					t.Errorf("warning %q does not say %q", entries[0].Message, w)
				}
			}
			ctx := entries[0].ContextMap()
			if diff := cmp.Diff(test.AllowContainer, ctx["allow_container_ee"]); diff != "" {
				t.Errorf("allow_container_ee field (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(test.DefaultImage, ctx["default_image"]); diff != "" {
				t.Errorf("default_image field (-want +got):\n%s", diff)
			}
		})
	}
}
