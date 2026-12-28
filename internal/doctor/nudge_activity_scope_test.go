package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/citylayout"
)

// The transcript lookup is asked only about recent startup diagnostics that
// would be findings: old and informational ones are reported in their own
// groups, and a failing lookup must not turn them into a warning.
func TestNudgeActivityLookupSkipsOldAndInformationalDiagnostics(t *testing.T) {
	city := t.TempDir()
	write := func(session, contents string) string {
		t.Helper()
		writeNudgeDiagnostic(t, city, session, "startup-nudge-unconfirmed.log")
		path := filepath.Join(citylayout.SessionDiagnosticsDir(city), session, "startup-nudge-unconfirmed.log")
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("recent", "delivery: delivered\n")
	write("informational", "cause: "+noBusyStateIndicatorCause+"\ndelivery: delivered\n")
	old := time.Now().Add(-nudgeUnconfirmedMaxAge - time.Hour)
	if err := os.Chtimes(write("old", "delivery: delivered\n"), old, old); err != nil {
		t.Fatal(err)
	}

	var asked []string
	lookup := func(observations []StartupNudgeObservation) map[string]StartupNudgeActivity {
		results := make(map[string]StartupNudgeActivity)
		for _, o := range observations {
			asked = append(asked, o.SessionName)
			results[o.SessionName] = StartupNudgeActivity{Observed: o.SessionName == "recent"}
		}
		return results
	}
	r := NewNudgeUnconfirmedCheck(WithStartupNudgeActivity(lookup)).Run(&CheckContext{CityPath: city})
	if len(asked) != 1 || asked[0] != "recent" {
		t.Fatalf("lookup asked about %q, want only the recent finding", asked)
	}
	if r.Status != StatusOK {
		t.Fatalf("status = %v (%s), want OK", r.Status, r.Message)
	}
	for _, want := range []string{"1 startup diagnostic(s) superseded", "1 session(s) have unconfirmable deliveries", "1 stale diagnostic(s) ignored"} {
		if !strings.Contains(r.Message, want) {
			t.Errorf("message = %q, want it to contain %q", r.Message, want)
		}
	}
}
