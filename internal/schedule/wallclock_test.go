package schedule

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robfig/cron/v3"
)

// TestCronFiresMatchAMinuteByMinuteReadingOfTheWallClock checks every cron fire across every change
// of the clocks in 2026 and 2027, in the zones whose changes are unusual, against a reading of the
// wall clock taken one minute at a time.
//
// The cron library's own reading of a zone misplaced fires near a change it did not expect, and the
// corrections layered over it were each tested at hand-picked dates in Chicago, London, and Sydney.
// In Pacific/Chatham a 03:45 job fired over and over on the night the clocks went back, and in
// Australia/Lord_Howe a nightly 22:00 lost a day. Neither was near a date anyone picked. The minute
// by minute reading asks no library about the zone, so it can be wrong only in ways that differ
// from the code under test. Run over every zone in the database, this found nothing more.
func TestCronFiresMatchAMinuteByMinuteReadingOfTheWallClock(t *testing.T) {
	t.Parallel()
	specs := []string{"*/15 * * * *", "30 * * * *", "0 * * * *"}
	for h := range 24 {
		for _, m := range []int{0, 30, 45} {
			specs = append(specs, fmt.Sprintf("%d %d * * *", m, h))
		}
	}
	tests := []struct {
		Zone string
	}{
		{Zone: "America/Chicago"},     // Test 0: An ordinary hour forward and back at 02:00.
		{Zone: "Europe/London"},       // Test 1: Changes at 01:00 UTC.
		{Zone: "Australia/Sydney"},    // Test 2: Southern hemisphere, the changes reversed.
		{Zone: "Australia/Lord_Howe"}, // Test 3: A half-hour change.
		{Zone: "Pacific/Chatham"},     // Test 4: A 45-minute offset, changing at 02:45 and 03:45.
		{Zone: "Africa/Cairo"},        // Test 5: Changes at midnight, so the date itself moves.
		{Zone: "America/Havana"},      // Test 6: Changes at midnight going forward, 01:00 going back.
		{Zone: "America/Santiago"},    // Test 7: Changes at 24:00, the end of the day.
		{Zone: "Antarctica/Troll"},    // Test 8: A two-hour change.
		{Zone: "Asia/Gaza"},           // Test 9: Changes set year by year at odd dates.
		{Zone: "Pacific/Norfolk"},     // Test 10: An hour change at 02:00 standard time.
		{Zone: "Europe/Dublin"},       // Test 11: Negative daylight saving in the zone database.
	}
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	to := time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	settings := []string{SpringForwardJump, SpringForwardLater, SpringForwardSkip}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			loc := schZone(t, test.Zone)
			periods := zonePeriods(loc, from, to)
			if len(periods) < 2 {
				t.Fatalf("%s changes its clocks in 2026 and 2027 in the zone database, and no "+
					"change was found", test.Zone)
			}
			for _, p := range periods[1:] {
				change := time.Unix(p.start, 0)
				if p.start > to {
					break
				}
				start, end := change.Add(-30*time.Hour), change.Add(30*time.Hour)
				for _, spec := range specs {
					wants := oracleFires(spec, loc, start, end)
					for _, setting := range settings {
						sc := &Schedule{Cron: spec, Timezone: test.Zone, SpringForward: setting}
						got := cronFiresBetween(t, sc, start, end)
						if !slices.EqualFunc(got, wants[setting], func(a, b time.Time) bool {
							return a.Equal(b)
						}) {
							t.Errorf("%s %q under %s around %v:\n got %s\nwant %s", test.Zone,
								spec, setting, change.In(loc), listFires(got, loc),
								listFires(wants[setting], loc))
						}
					}
				}
			}
		})
	}
}

// cronFiresBetween drives NextFire the way the tick loop does, from start up to end, and returns
// the instants it fires at.
func cronFiresBetween(t *testing.T, sc *Schedule, start, end time.Time) []time.Time {
	t.Helper()
	var out []time.Time
	for at := start; len(out) < 400; {
		next, err := sc.NextFire(at)
		if err != nil {
			t.Fatalf("NextFire(%q in %s) error = %v", sc.Cron, sc.Timezone, err)
		}
		if next.After(end) {
			break
		}
		out = append(out, next)
		at = next
	}
	return out
}

// oracleFires scans every minute from start to end and returns, for each spring-forward setting,
// the instants spec fires at, judged only by wall clock readings: every instant whose reading the
// expression names, each reading the clocks jumped over placed by the setting, and then any fire
// showing the same minute as the fire before it dropped, since that is one minute shown twice.
func oracleFires(spec string, loc *time.Location, start, end time.Time) map[string][]time.Time {
	shadow, err := cron.ParseStandard("CRON_TZ=UTC " + spec)
	if err != nil {
		panic(err)
	}
	matches := func(w time.Time) bool { return shadow.Next(w.Add(-time.Second)).Equal(w) }
	wallOf := func(t time.Time) time.Time {
		l := t.In(loc)
		return time.Date(l.Year(), l.Month(), l.Day(), l.Hour(), l.Minute(), 0, 0, time.UTC)
	}
	sets := map[string]map[int64]bool{SpringForwardJump: {}, SpringForwardLater: {}, SpringForwardSkip: {}}
	var prev time.Time
	var prevOff int
	for t := start.Add(-3 * time.Hour); !t.After(end.Add(3 * time.Hour)); t = t.Add(time.Minute) {
		w := wallOf(t)
		_, off := t.In(loc).Zone()
		if !prev.IsZero() && w.Sub(prev) > time.Minute {
			for s := prev.Add(time.Minute); s.Before(w); s = s.Add(time.Minute) {
				if !matches(s) {
					continue
				}
				sets[SpringForwardJump][t.Unix()] = true
				sets[SpringForwardLater][s.Unix()-int64(prevOff)] = true
			}
		}
		if matches(w) {
			for _, set := range sets {
				set[t.Unix()] = true
			}
		}
		prev, prevOff = w, off
	}
	result := map[string][]time.Time{}
	for setting, set := range sets {
		var all []time.Time
		for u := range set {
			all = append(all, time.Unix(u, 0))
		}
		slices.SortFunc(all, func(a, b time.Time) int { return a.Compare(b) })
		var out []time.Time
		last := wallOf(start)
		for _, at := range all {
			if !at.After(start) {
				continue
			}
			if at.After(end) {
				break
			}
			if wallOf(at).Equal(last) {
				continue
			}
			out = append(out, at)
			last = wallOf(at)
		}
		result[setting] = out
	}
	return result
}

// listFires renders instants in loc for a failure message, trimming a long list to its ends.
func listFires(ts []time.Time, loc *time.Location) string {
	var b []string
	for _, x := range ts {
		b = append(b, x.In(loc).Format("01-02 15:04:05.999 -0700"))
	}
	if len(b) > 10 {
		return fmt.Sprintf("%d fires: %s ... %s", len(b), strings.Join(b[:4], ", "),
			strings.Join(b[len(b)-4:], ", "))
	}
	return strings.Join(b, ", ")
}
