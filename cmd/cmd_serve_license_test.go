package cmd

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/kordloom/switchtender/internal/license"
)

// logLine is one observed log entry reduced to what logLicense decides.
type logLine struct {
	// Level is the entry's severity.
	Level zapcore.Level
	// Message is the entry's text.
	Message string
}

func TestLogLicense(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	live := &license.License{Claims: license.Claims{
		Tier: "team", Org: "Example Corp", Expires: "2027-12-06T00:00:00Z",
	}}
	lapsed := &license.License{Claims: license.Claims{
		Tier: "team", Org: "Example Corp", Expires: "2026-11-28T04:19:58Z",
	}}
	const community = "licensed: this is the Community build, so the license unlocks nothing " +
		"here: paid features need the paid build"
	const lapsedLine = "licensed: team (Example Corp) lapsed on 2026-11-28T04:19:58Z, so paid " +
		"features are off and everything Community keeps working"
	tests := []struct {
		License   *license.License
		WantLines []logLine
		Paid      bool
	}{{ // Test 0: No license logs nothing.
		License: nil, Paid: true, WantLines: nil,
	}, { // Test 1: A live license on the paid build is one info line.
		License: live, Paid: true, WantLines: []logLine{
			{Level: zap.InfoLevel, Message: "licensed: team (Example Corp), expires 2027-12-06T00:00:00Z"},
		},
	}, { // Test 2: A lapsed license warns that paid features are off.
		License: lapsed, Paid: true, WantLines: []logLine{
			{Level: zap.WarnLevel, Message: lapsedLine},
		},
	}, { // Test 3: A live license on the Community build adds the build warning.
		License: live, Paid: false, WantLines: []logLine{
			{Level: zap.InfoLevel, Message: "licensed: team (Example Corp), expires 2027-12-06T00:00:00Z"},
			{Level: zap.WarnLevel, Message: community},
		},
	}, { // Test 4: A lapsed license on the Community build warns twice.
		License: lapsed, Paid: false, WantLines: []logLine{
			{Level: zap.WarnLevel, Message: lapsedLine},
			{Level: zap.WarnLevel, Message: community},
		},
	}, { // Test 5: An unreadable expiry counts as lapsed.
		License: &license.License{Claims: license.Claims{Tier: "pro", Org: "X", Expires: "soon"}},
		Paid:    true,
		WantLines: []logLine{{Level: zap.WarnLevel, Message: "licensed: pro (X) lapsed on soon, so " +
			"paid features are off and everything Community keeps working"}},
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			core, logs := observer.New(zap.DebugLevel)
			logLicense(zap.New(core), test.License, test.Paid, now)
			var got []logLine
			for _, e := range logs.All() {
				got = append(got, logLine{Level: e.Level, Message: e.Message})
			}
			if diff := cmp.Diff(test.WantLines, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
