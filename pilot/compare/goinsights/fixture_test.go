package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// makeFixture builds the layout pilot/fixture.sh leaves (without running okdiskctl: only the
// directories and the marker matter to the checks) under a symlink-free temp directory.
func makeFixture(t *testing.T) (parent, root string) {
	t.Helper()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root = parent + "/root"
	for _, d := range []string{root, root + "/state"} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(root+fixtureMarker, []byte(fixtureMagic), 0o600); err != nil {
		t.Fatal(err)
	}
	return parent, root
}

func TestFixtureAcceptsPilotFixture(t *testing.T) {
	_, root := makeFixture(t)
	if err := newFixture(root).check(); err != nil {
		t.Fatal(err)
	}
}

func TestFixtureRefusals(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, parent, root string) string // returns the --fixture value
		want  string
	}{
		{"relative", func(t *testing.T, _, root string) string { return root[1:] }, "absolute"},
		{"trailing slash", func(t *testing.T, _, root string) string { return root + "/" }, "canonical"},
		{"dot dot", func(t *testing.T, _, root string) string { return root + "/state/.." }, "canonical"},
		{"plain state dir as root", func(t *testing.T, _, root string) string { return root + "/state" }, "state"},
		{"missing marker", func(t *testing.T, _, root string) string {
			must(t, os.Remove(root+fixtureMarker))
			return root
		}, "missing marker"},
		{"bad marker", func(t *testing.T, _, root string) string {
			must(t, os.WriteFile(root+fixtureMarker, []byte("okdisk-insights-pilot-fixture 2\n"), 0o600))
			return root
		}, "bad marker"},
		{"marker with extra bytes", func(t *testing.T, _, root string) string {
			must(t, os.WriteFile(root+fixtureMarker, []byte(fixtureMagic+"x"), 0o600))
			return root
		}, "bad marker"},
		{"symlinked marker", func(t *testing.T, parent, root string) string {
			must(t, os.Rename(root+fixtureMarker, parent+"/m"))
			must(t, os.Symlink(parent+"/m", root+fixtureMarker))
			return root
		}, "missing marker"},
		{"marker is a directory", func(t *testing.T, _, root string) string {
			must(t, os.Remove(root+fixtureMarker))
			must(t, os.Mkdir(root+fixtureMarker, 0o700))
			return root
		}, "bad marker"},
		{"symlinked state", func(t *testing.T, parent, root string) string {
			must(t, os.Rename(root+"/state", parent+"/realstate"))
			must(t, os.Symlink(parent+"/realstate", root+"/state"))
			return root
		}, "fixture state"},
		{"symlinked root", func(t *testing.T, parent, root string) string {
			must(t, os.Symlink(root, parent+"/link"))
			return parent + "/link"
		}, "symlink"},
		{"symlink in a parent component", func(t *testing.T, parent, root string) string {
			must(t, os.Symlink(parent, parent+"/up"))
			return parent + "/up/root"
		}, "symlink"},
		{"group-writable root", func(t *testing.T, _, root string) string {
			must(t, os.Chmod(root, 0o770))
			return root
		}, "private"},
		{"other-writable state", func(t *testing.T, _, root string) string {
			must(t, os.Chmod(root+"/state", 0o702))
			return root
		}, "private"},
		{"state is a file", func(t *testing.T, _, root string) string {
			must(t, os.Remove(root+"/state"))
			must(t, os.WriteFile(root+"/state", nil, 0o600))
			return root
		}, "private"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			parent, root := makeFixture(t)
			arg := c.setup(t, parent, root)
			err := newFixture(arg).check()
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("check(%s) = %v, want an error containing %q", arg, err, c.want)
			}
		})
	}
}

// Like the C pilot, a fixture swapped after startup is refused on the next request.
func TestFixtureReplacedAfterStartup(t *testing.T) {
	parent, root := makeFixture(t)
	fx := newFixture(root)
	must(t, fx.check())
	must(t, os.Rename(root+"/state", parent+"/old-state"))
	must(t, os.Mkdir(root+"/state", 0o700))
	if err := fx.check(); err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("swapped state: %v", err)
	}
	_, root2 := makeFixture(t)
	fx2 := newFixture(root2)
	must(t, fx2.check())
	must(t, os.Remove(root2+fixtureMarker))
	if err := fx2.check(); err == nil {
		t.Fatal("marker removed after startup was not refused")
	}
}

func TestParseArgs(t *testing.T) {
	parent, root := makeFixture(t)
	ok := []string{"--fixture", root, "--cli", "/bin/true", "--service-dir", parent + "/svc"}
	if _, err := parseArgs(ok); err != nil {
		t.Fatalf("valid arguments refused: %v", err)
	}
	must(t, os.Mkdir(parent+"/existing", 0o700))
	bad := map[string][]string{
		"--state is not accepted":   {"--state", root + "/state", "--cli", "/bin/true", "--service-dir", parent + "/svc"},
		"missing --fixture":         {"--cli", "/bin/true", "--service-dir", parent + "/svc"},
		"relative --cli":            {"--fixture", root, "--cli", "true", "--service-dir", parent + "/svc"},
		"positional argument":       append(append([]string{}, ok...), "extra"),
		"service dir exists":        {"--fixture", root, "--cli", "/bin/true", "--service-dir", parent + "/existing"},
		"service dir inside root":   {"--fixture", root, "--cli", "/bin/true", "--service-dir", root + "/svc"},
		"service dir is the root's": {"--fixture", root, "--cli", "/bin/true", "--service-dir", root + "/state/svc"},
		"service dir not clean":     {"--fixture", root, "--cli", "/bin/true", "--service-dir", parent + "/x/../svc"},
		"duplicate --fixture":       {"--fixture", parent, "--fixture", root, "--cli", "/bin/true", "--service-dir", parent + "/svc"},
	}
	must(t, os.Symlink(root, parent+"/rootlink"))
	bad["service dir inside root via symlink"] = []string{"--fixture", root, "--cli", "/bin/true", "--service-dir", parent + "/rootlink/svc"}
	for name, args := range bad {
		if _, err := parseArgs(args); err == nil {
			t.Errorf("%s: accepted %v", name, args)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
