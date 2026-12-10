package scripts_test

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// privateGotmpdirPattern is the shape of a runner's private GOTMPDIR:
// gc-gotmp-<creator PID>-<mktemp suffix>.
var privateGotmpdirPattern = regexp.MustCompile(`^gc-gotmp-[0-9]+-[A-Za-z0-9]+$`)

// assertPrivateGotmpdir checks that the product ran with a private GOTMPDIR
// directly under base, and that the runner removed it on the way out.
func assertPrivateGotmpdir(t *testing.T, got, base string) {
	t.Helper()
	if filepath.Dir(got) != base || !privateGotmpdirPattern.MatchString(filepath.Base(got)) {
		t.Fatalf("product GOTMPDIR = %q, want a private gc-gotmp-<pid>-<random> dir directly under %s", got, base)
	}
	if _, err := os.Stat(got); !os.IsNotExist(err) {
		t.Fatalf("private GOTMPDIR %s survived the run (stat err=%v): go's WORK dirs leak with it", got, err)
	}
}
