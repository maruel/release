package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const (
	defaultSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	historySHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	foreignSHA = "cccccccccccccccccccccccccccccccccccccccc"
)

// TestMain also serves as the gh executable in the CLI fixture. The fixture
// serves notes even for a SHA that belongs only to a fork.
func TestMain(m *testing.M) {
	if os.Getenv("RELEASE_TEST_GH") != "1" {
		os.Exit(m.Run())
	}
	args := os.Args[1:]
	switch {
	case slices.Contains(args, "view") && slices.Contains(args, "repo"):
		fmt.Println(`{"url":"https://github.com/example/product","defaultBranchRef":{"name":"trunk"},"latestRelease":null}`)
	case slices.Contains(args, "graphql"):
		switch {
		case slices.Contains(args, "prefix=refs/tags/") && slices.Contains(args, "sha="+historySHA):
			fmt.Println("BEHIND")
		default:
			fmt.Println("DIVERGED")
		}
	case slices.Contains(args, "repos/example/product/commits/trunk"):
		fmt.Println(defaultSHA)
	case slices.Contains(args, "repos/example/product/contents/RELEASE_NOTES.md?ref="+defaultSHA),
		slices.Contains(args, "repos/example/product/contents/RELEASE_NOTES.md?ref="+historySHA),
		slices.Contains(args, "repos/example/product/contents/RELEASE_NOTES.md?ref="+foreignSHA):
		fmt.Println("# Pending product release notes\n\n- First release.")
	default:
		fmt.Fprintln(os.Stderr, "unexpected gh call:", args)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestRun(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	name := "gh"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	// Copy instead of hard-linking: GOTMPDIR and the test's temp directory
	// can live on different volumes.
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, name), data, 0o755); err != nil { // #nosec G703 -- The destination is the test's temp directory and the fixed gh executable name.
		t.Fatal(err)
	}
	t.Setenv("RELEASE_TEST_GH", "1")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Chdir(t.TempDir())
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "https://github.com/example/product"}} {
		if out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %s: %s: %v", args, out, err)
		}
	}
	t.Run("valid", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args []string
			sha  string
		}{
			{"first release on remote default", []string{"preview", "v1.0.0"}, defaultSHA},
			{"ancestor of a published tag", []string{"preview", "v1.0.0-rc.1", "--commit", historySHA}, historySHA},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var b strings.Builder
				if err := run(t.Context(), tc.args, &b); err != nil {
					t.Fatal(err)
				}
				want := fmt.Sprintf(`Release     https://github.com/example/product %[1]s
Commit      %[2]s
Previous    no published stable release
Downloads   unknown (no stable release baseline)

GitHub release body

- First release.

Planned command (start is not implemented yet)
  release start %[1]s --commit %[2]s
`, tc.args[1], tc.sha)
				if got := b.String(); got != want {
					t.Fatalf("got %q, want %q", got, want)
				}
			})
		}
	})
	t.Run("error", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{"empty version", []string{"preview", ""}, "expected a full semantic version"},
			{"build metadata", []string{"preview", "v1.0.0+local"}, "expected a full semantic version"},
			{"commit from a fork", []string{"preview", "v1.0.0", "--commit", foreignSHA}, "outside the history"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var b strings.Builder
				err := run(t.Context(), tc.args, &b)
				if err == nil || !strings.Contains(err.Error(), tc.want) || b.Len() != 0 {
					t.Fatalf("output %q, error %v, want %q", b.String(), err, tc.want)
				}
			})
		}
	})
}
