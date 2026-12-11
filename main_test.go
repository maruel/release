package main

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	api        = "repos/example/product"
	repoURL    = "https://github.com/example/product"
	body       = "- Public note."
	notes      = "# Pending release notes\n\n" + body + "\n\n## Documentation updates\n- Private guide edits."
	defaultSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	historySHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	foreignSHA = "cccccccccccccccccccccccccccccccccccccccc"
)

// TestMain also serves as the gh executable for the CLI tests.
func TestMain(m *testing.M) {
	if os.Getenv("RELEASE_TEST_GH") == "1" {
		os.Exit(runGHStep(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// Each fake gh process consumes exactly one expected API call. A mismatch is
// recorded on disk so a lost-response test cannot accidentally swallow it.
type ghStep struct {
	Args   []string `json:"args"`
	JSON   string   `json:"json,omitempty"`
	Output string   `json:"output,omitempty"`
	Fail   bool     `json:"fail,omitzero"`
}

func runGHStep(args []string) int {
	root, err := os.OpenRoot(os.Getenv("RELEASE_TEST_DIR"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = root.Close() }()
	const path = "steps.json"
	data, err := root.ReadFile(path)
	var steps []ghStep
	if err != nil || json.Unmarshal(data, &steps) != nil || len(steps) == 0 {
		fmt.Fprintln(os.Stderr, "unexpected additional gh call:", args)
		_ = root.WriteFile(path, []byte("unexpected gh call"), 0o600)
		return 1
	}
	step := &steps[0]
	for _, arg := range step.Args {
		if !slices.Contains(args, arg) {
			fmt.Fprintf(os.Stderr, "missing %q from %q\n", arg, args)
			return 1
		}
	}
	upload := len(args) > 1 && args[0] == "release" && args[1] == "upload"
	if (slices.Contains(args, "--method") || upload) && !slices.Equal(step.Args, args) {
		fmt.Fprintln(os.Stderr, "unexpected mutation:", args)
		return 1
	}
	if upload {
		for _, name := range args[slices.Index(args, "--")+2:] {
			if _, err := os.Stat(name); err != nil { // #nosec G703 -- The exact upload argument list was matched against the test fixture above.
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		}
	}
	if step.JSON != "" {
		payload, err := io.ReadAll(os.Stdin)
		var got, want map[string]any
		if err != nil || json.Unmarshal(payload, &got) != nil || json.Unmarshal([]byte(step.JSON), &want) != nil || !reflect.DeepEqual(got, want) {
			fmt.Fprintf(os.Stderr, "gh request JSON %s, want %s\n", payload, step.JSON)
			return 1
		}
	}
	rest, err := json.Marshal(steps[1:])
	if err != nil || root.WriteFile(path, rest, 0o600) != nil {
		return 1
	}
	fmt.Print(step.Output)
	if step.Fail {
		return 1
	}
	return 0
}

func repoStep(latest string) ghStep {
	return ghStep{Args: []string{"repo", "view", "--", repoURL}, Output: `{"url":"` + repoURL + `","defaultBranchRef":{"name":"trunk"},"latestRelease":` + latest + `}`}
}

// recentRunsStep answers the unfiltered run listing of workflow with runs, newest first.
func recentRunsStep(workflow string, runs ...string) ghStep {
	return ghStep{Args: []string{api + "/actions/workflows/" + workflow + "/runs?per_page=100"}, Output: "[" + strings.Join(runs, ",") + "]"}
}

// pushRunsStep answers the filtered push run listing of workflow for sha on branch.
func pushRunsStep(workflow, branch, sha string, runs ...string) ghStep {
	query := "event=push&branch=" + url.QueryEscape(branch) + "&head_sha=" + sha + "&per_page=100"
	return ghStep{Args: []string{api + "/actions/workflows/" + workflow + "/runs?" + query}, Output: "[" + strings.Join(runs, ",") + "]"}
}

// workflowRun is one run as the projected listing reports it.
func workflowRun(event, branch, sha, status, conclusion string) string {
	return fmt.Sprintf(`{"event":%q,"head_branch":%q,"head_sha":%q,"status":%q,"conclusion":%q,"html_url":"https://github.com/example/product/actions/runs/3"}`, event, branch, sha, status, conclusion)
}

func tipStep(sha string) ghStep {
	return ghStep{Args: []string{api + "/commits/refs%2Fheads%2Ftrunk"}, Output: sha}
}

func versionStep(version, response string) ghStep {
	return ghStep{Args: []string{"graphql", "version=" + version, "ref=refs/tags/" + version}, Output: response}
}

func releasesStep(tags ...string) ghStep {
	return ghStep{Args: []string{"--paginate", api + "/releases?per_page=100", ".[] | select(.draft == false) | .tag_name"}, Output: strings.Join(tags, "\n")}
}

func tagsStep(tags ...string) ghStep {
	return ghStep{Args: []string{"--paginate", api + "/tags?per_page=100", ".[].name"}, Output: strings.Join(tags, "\n")}
}

func compareStep(tag, sha, status string) ghStep {
	return ghStep{Args: []string{api + "/compare/" + tag + "..." + sha + "?per_page=1", "--jq", ".status"}, Output: status}
}

func notesStep(sha, content string) ghStep {
	return ghStep{Args: []string{api + "/contents/RELEASE_NOTES.md?ref=" + sha}, Output: content}
}

func runWithGH(t *testing.T, args []string, steps ...ghStep) (string, error) {
	dir := t.TempDir()
	t.Setenv("RELEASE_TEST_DIR", dir)
	path := filepath.Join(dir, "steps.json")
	data, err := json.Marshal(steps)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = run(t.Context(), args, &out)
	left, readErr := os.ReadFile(path)
	if readErr != nil || string(left) != "[]" {
		t.Fatalf("unconsumed calls %s, %v; command returned %v", left, readErr, err)
	}
	return out.String(), err
}

//nolint:paralleltest // Subtests share the process working directory, PATH and the fake gh environment.
func TestRun(t *testing.T) {
	t.Run("check working copy offline", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		check := func() error { return run(t.Context(), []string{"check"}, io.Discard) }
		const title = "# Pending release notes\r\n"
		t.Run("valid", func(t *testing.T) {
			t.Chdir(t.TempDir())
			for _, src := range []string{title, title + "\r\n- A pending change.\r\n"} {
				if err := os.WriteFile(notesFile, []byte(src), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := check(); err != nil {
					t.Fatal(err)
				}
			}
		})
		t.Run("error", func(t *testing.T) {
			t.Chdir(t.TempDir())
			if err := check(); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("missing file: %v", err)
			}
			for _, tc := range []struct{ src, diagnostic string }{
				{title + "\r\n## Fixes\r\n\r\n## Features\r\n- New.", "RELEASE_NOTES.md:3: add release notes to empty section \"Fixes\""},
				{title + "\n- Change.\n\n##\n", "RELEASE_NOTES.md:5: give each heading a name"},
				{title + "\n- Change.\n\n##Documentation updates\n", "RELEASE_NOTES.md:5: use '## Documentation updates' for the documentation queue"},
				{title + "\n\n<!-- TODO -->", "RELEASE_NOTES.md:4: remove placeholder content to leave the pending title alone, or add public release notes"},
				{title + "\n- Change.\n\xff", "RELEASE_NOTES.md:4: write release notes as UTF-8 text without NUL bytes"},
			} {
				if err := os.WriteFile(notesFile, []byte(tc.src), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := check(); err == nil || err.Error() != tc.diagnostic {
					t.Fatalf("got %v, want %s", err, tc.diagnostic)
				}
			}
		})
	})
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
	t.Run("prepare", func(t *testing.T) {
		const version = "v1.2.3"
		f := newPublicationFixture(t)
		calls := f.candidateSteps("null")
		calls = slices.Insert(calls, 1, tipStep(f.parent))
		calls = append(calls,
			ghStep{Args: []string{api + "/contents/go.mod?ref=" + f.parent}, Output: "module github.com/example/product"},
			recentRunsStep("check.yml", workflowRun("push", "trunk", f.parent, "completed", "success")),
		)
		out, err := runWithGH(t, []string{"prepare", version, "--commit", f.parent, "--require-ci", "check.yml"}, calls...)
		if err != nil {
			t.Fatal(err)
		}
		child := strings.TrimSpace(out)
		if !fullSHA.MatchString(child) || commitGit(t, ".", "rev-parse", child+"^") != f.parent || f.tip(t) != f.parent {
			t.Fatalf("prepare returned %q, remote tip %s, reviewed parent %s", out, f.tip(t), f.parent)
		}
		if got := commitGit(t, ".", "show", child+":RELEASE_NOTES.md"); got != "# Pending release notes" {
			t.Fatalf("cleanup contains %q", got)
		}
	})
	t.Run("publish-module", testPublishModule)
	t.Run("publish-assets", testPublishAssets)
	const firstNotes = "# Pending product release notes\n\n- First release."
	const version = "v1.0.0"
	const runURL = repoURL + "/actions/runs/254"
	repo := repoStep("null")
	candidate := []ghStep{repo, tipStep(historySHA), notesStep(historySHA, notes)}
	free := versionStep(version, "{}")
	pinned := slices.Insert(slices.Clone(candidate), 2, free)
	dispatch := ghStep{Args: []string{"api", "--hostname", "github.com", "--method", "POST", "-H", "X-GitHub-Api-Version: 2026-03-10", api + "/actions/workflows/release-start.yml/dispatches", "-f", "ref=trunk", "-f", "inputs[version]=" + version, "-f", "inputs[commit]=" + historySHA, "--jq", ".html_url // empty"}, Output: runURL}
	start := []string{"start", version, "--commit", historySHA}
	t.Run("short lived backport branch", func(t *testing.T) {
		const branchName = "fix/owner's-timeout"
		const branchVersion = "v1.0.1"
		const base = "v1.0.0"
		const latest = "v1.1.0"
		args := []string{"start", branchVersion, "--branch", branchName}
		branchTip := ghStep{Args: []string{api + "/commits/refs%2Fheads%2Ffix%2Fowner%27s-timeout"}, Output: historySHA}
		calls := []ghStep{repoStep(`{"tagName":"v1.1.0"}`), branchTip, versionStep(branchVersion, "{}"), notesStep(historySHA, notes), releasesStep(base, latest)}
		probe := func(newer, prior string, extra ...ghStep) []ghStep {
			return append(append(slices.Clone(calls), compareStep(latest, historySHA, newer), compareStep(base, historySHA, prior)), extra...)
		}
		t.Run("valid", func(t *testing.T) {
			send := dispatch
			send.Args = slices.Clone(send.Args)
			send.Args[slices.Index(send.Args, "inputs[version]="+version)] = "inputs[version]=" + branchVersion
			send.Args = slices.Insert(send.Args, len(send.Args)-2, "-f", "inputs[branch]="+branchName)
			got, err := runWithGH(t, args, probe("diverged", "ahead", send)...)
			if err != nil || got != runURL+"\n" {
				t.Fatalf("dispatch returned %q, %v", got, err)
			}
			got, err = runWithGH(t, append([]string{"preview"}, args[1:]...), probe("behind", "ahead", ghStep{Args: []string{"release", "view", "--", base}, Output: "[]"})...)
			want := fmt.Sprintf(`Release     %s %s
Commit      %s
Branch      %s
Previous    %s (previous release on this branch)
Compare     %s/compare/%s...%s

GitHub release body

%s

[Full Changelog](%s/compare/%s...%s)

Queued documentation updates

- Private guide edits.

Start command
  release start %s --commit %s --branch 'fix/owner'\''s-timeout'
`, repoURL, branchVersion, historySHA, branchName, base, repoURL, base, historySHA, body, repoURL, base, branchVersion, branchVersion, historySHA)
			if err != nil || got != want {
				t.Fatalf("preview returned %q, %v; want %q", got, err, want)
			}
			// The most recent prerelease supplies the changelog while the last
			// stable patch still has to be present in the reviewed history.
			rc := "v1.0.1-rc.1"
			prerelease := append(slices.Clone(calls[:4]), releasesStep(base, rc, latest), compareStep(latest, historySHA, "diverged"), compareStep(rc, historySHA, "ahead"), compareStep(base, historySHA, "ahead"), ghStep{Args: []string{"release", "view", "--", rc}, Output: "[]"})
			got, err = runWithGH(t, append([]string{"preview"}, args[1:]...), prerelease...)
			want = strings.ReplaceAll(want, base, rc)
			if err != nil || got != want {
				t.Fatalf("preview with prerelease base returned %q, %v; want %q", got, err, want)
			}
		})
		t.Run("error", func(t *testing.T) {
			for _, tc := range []struct{ newer, prior, want string }{
				{"ahead", "ahead", "already contains v1.1.0"},
				{"diverged", "diverged", "must include"},
			} {
				if _, err := runWithGH(t, args, probe(tc.newer, tc.prior)...); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("got %v, want %s", err, tc.want)
				}
			}
			const future = "v1.20.1"
			forward := []string{"start", future, "--branch", branchName}
			if _, err := runWithGH(t, forward, calls[0], branchTip, versionStep(future, "{}"), calls[3], calls[4], compareStep("v1.1.0", historySHA, "diverged"), compareStep("v1.0.0", historySHA, "ahead")); err == nil || !strings.Contains(err.Error(), "must include v1.1.0") {
				t.Fatalf("forward release from stale branch: %v", err)
			}

			if _, err := runWithGH(t, args[:2], calls[0], tipStep(historySHA), calls[2], calls[3], calls[4], compareStep(base, historySHA, "ahead")); err == nil || !strings.Contains(err.Error(), "select the branch") {
				t.Fatalf("implicit default backport: %v", err)
			}
			if _, err := runWithGH(t, append(slices.Clone(args), "--commit", foreignSHA), calls[0], branchTip); err == nil || !strings.Contains(err.Error(), branchName) {
				t.Fatalf("stale branch SHA: %v", err)
			}
			if _, err := runWithGH(t, forward[:2], calls[0], tipStep(historySHA), versionStep(future, "{}"), calls[3], calls[4], compareStep(latest, historySHA, "diverged"), compareStep(base, historySHA, "ahead")); err == nil || !strings.Contains(err.Error(), "must include "+latest) {
				t.Fatalf("default branch missing latest hotfix: %v", err)
			}
			for _, tc := range []struct{ tag, want string }{
				{"v0.9.0", "no published stable release"},
				{"v1.0.2", "already has a newer patch"},
			} {
				steps := append(slices.Clone(calls[:4]), releasesStep(tc.tag, latest), compareStep(latest, historySHA, "diverged"), compareStep(tc.tag, historySHA, "diverged"))
				if _, err := runWithGH(t, args, steps...); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("got %v, want %s", err, tc.want)
				}
			}
		})
	})

	t.Run("check-ci", func(t *testing.T) {
		args := []string{"check-ci", version, "--commit", historySHA, "--require-ci", "test.yml"}
		module := ghStep{Args: []string{api + "/contents/go.mod?ref=" + historySHA}, Output: "module github.com/example/product"}
		run := func(status, conclusion string) string {
			return workflowRun("push", "trunk", historySHA, status, conclusion)
		}
		ci := recentRunsStep("test.yml", run("completed", "success"))
		queued := recentRunsStep("test.yml", run("queued", ""))
		// Runs of the same commit from another event or branch never count.
		decoys := recentRunsStep("test.yml", workflowRun("workflow_dispatch", "trunk", historySHA, "completed", "success"), workflowRun("push", "fix", historySHA, "completed", "success"))
		missing := []ghStep{decoys, pushRunsStep("test.yml", "trunk", historySHA)}
		t.Run("valid", func(t *testing.T) {
			t.Run("completed", func(t *testing.T) {
				out, err := runWithGH(t, args, append(slices.Clone(candidate), module, ci)...)
				if err != nil || out != "" {
					t.Fatalf("got %q, %v", out, err)
				}
			})
			t.Run("older than the recent runs", func(t *testing.T) {
				older := pushRunsStep("test.yml", "trunk", historySHA, run("completed", "success"))
				out, err := runWithGH(t, args, append(slices.Clone(candidate), module, decoys, older)...)
				if err != nil || out != "" {
					t.Fatalf("got %q, %v", out, err)
				}
			})
			t.Run("newly pushed workflow appears", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					steps := append(slices.Clone(candidate), module)
					steps = append(append(steps, missing...), queued, ci)
					got, err := runWithGH(t, args, steps...)
					if err != nil || got != "" {
						t.Fatalf("got %q, %v", got, err)
					}
				})
			})
		})
		t.Run("error", func(t *testing.T) {
			for _, tc := range []struct {
				name     string
				polls    []ghStep
				duration time.Duration
				want     string
			}{
				{"missing after one minute", slices.Repeat(missing, 6), time.Minute, "no test.yml push CI run for " + historySHA + " on trunk within a minute; push the commit to trunk or check " + repoURL + "/actions/workflows/test.yml"},
				{"queued for one hour after discovery", append(slices.Clone(missing), slices.Repeat([]ghStep{queued}, 360)...), 10*time.Second + time.Hour, "test.yml push CI at " + historySHA + " still queued after an hour: https://github.com/example/product/actions/runs/3"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						since := time.Now()
						steps := append(slices.Clone(candidate), module)
						out, err := runWithGH(t, args, append(steps, tc.polls...)...)
						if err == nil || err.Error() != tc.want || out != "" || time.Since(since) != tc.duration {
							t.Fatalf("got %q, %v after %v", out, err, time.Since(since))
						}
					})
				})
			}
		})
	})
	t.Run("valid", func(t *testing.T) {
		t.Run("dispatch remote default branch tip", func(t *testing.T) {
			commit := tipStep(historySHA)
			got, err := runWithGH(t, []string{"start", version}, repo, commit, free, notesStep(historySHA, notes), dispatch)
			if err != nil || got != runURL+"\n" {
				t.Fatalf("got %q, %v; want %q", got, err, runURL)
			}
		})
		t.Run("dispatch reviewed candidate", func(t *testing.T) {
			got, err := runWithGH(t, start, append(slices.Clone(pinned), dispatch)...)
			if err != nil || got != runURL+"\n" {
				t.Fatalf("got %q, %v; want %q", got, err, runURL)
			}
		})
		t.Run("changelog in public body before the documentation queue", func(t *testing.T) {
			const tag = "v0.3.0"
			queue := strings.Repeat("- Update the installation guide.\n", 8)
			steps := []ghStep{repoStep(`{"tagName":"v0.3.0"}`), tipStep(historySHA), free, notesStep(historySHA, "# Pending release notes\n\n"+body+"\n\n## Documentation updates\n"+queue),
				releasesStep("v2.0.0", tag, "v0.2.0", "v0.10.0", "nightly"),
				compareStep("v0.10.0", historySHA, "diverged"), compareStep(tag, historySHA, "ahead"),
				{Args: []string{"release", "view", "--", tag}, Output: "[]"}}
			got, err := runWithGH(t, []string{"preview", version}, steps...)
			_, rest, ok := strings.Cut(got, "\nGitHub release body\n\n")
			public, rest, queued := strings.Cut(rest, "\n\nQueued documentation updates\n\n")
			docs, _, _ := strings.Cut(rest, "\nStart command\n")
			want := body + "\n\n[Full Changelog](" + repoURL + "/compare/v0.3.0...v1.0.0)"
			if err != nil || !ok || !queued || public != want || docs != queue {
				t.Fatalf("got %q, %v; want public body %q", got, err, want)
			}
		})
		t.Run("preview a module with a pinned tool", func(t *testing.T) {
			if err := os.WriteFile("go.mod", []byte("module example.com/product\n\ntool (\n github.com/maruel/release\n)\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove("go.mod") })
			got, err := runWithGH(t, []string{"preview", version}, append(slices.Clone(pinned), releasesStep())...)
			if err != nil || !strings.HasSuffix(got, "\nStart command\n  go tool release start "+version+" --commit "+historySHA+"\n") {
				t.Fatalf("got %q, %v", got, err)
			}
		})
		const breakingNotes = "# Pending release notes\n\n- Public note.\n\n## Breaking changes\n- Drop the legacy config.\n\n## Documentation updates\n- Private guide edits."
		for _, tc := range []struct {
			name    string
			notes   string
			latest  string
			tags    []string
			version string
		}{
			{"propose the next patch", notes, "v1.0.0", []string{"v1.0.0", "v0.9.0", "v1.1.0-rc.1", "nightly"}, "v1.0.1"},
			{"propose the next minor on a v0 baseline", breakingNotes, "v0.1.6", []string{"v0.1.6", "v0.1.5"}, "v0.2.0"},
			{"propose the next major above v0", breakingNotes, "v1.2.3", []string{"v1.2.3", "v1.2.2"}, "v2.0.0"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				steps := []ghStep{repoStep(`{"tagName":"` + tc.latest + `"}`), tipStep(historySHA), notesStep(historySHA, tc.notes),
					tagsStep(tc.tags...), versionStep(tc.version, "{}"), releasesStep(tc.latest), compareStep(tc.latest, historySHA, "ahead"),
					{Args: []string{"release", "view", "--", tc.latest}, Output: "[]"}}
				got, err := runWithGH(t, []string{"preview"}, steps...)
				if err != nil {
					t.Fatal(err)
				}
				if head := "Release     " + repoURL + " " + tc.version + "\nCommit      " + historySHA + "\n"; !strings.HasPrefix(got, head) {
					t.Fatalf("got %q, want header %q", got, head)
				}
				if want := "\nStart command\n  release start " + tc.version + " --commit " + historySHA + "\n"; !strings.HasSuffix(got, want) {
					t.Fatalf("got %q, want start command %q", got, want)
				}
			})
		}
		for _, tc := range []struct {
			name  string
			args  []string
			sha   string
			steps []ghStep
		}{
			{"first release on remote default", []string{"preview", version}, defaultSHA, []ghStep{repo, tipStep(defaultSHA), free, notesStep(defaultSHA, firstNotes), releasesStep()}},
			{"explicit default-branch tip", []string{"preview", "v1.0.0-rc.1", "--commit", historySHA}, historySHA, []ghStep{repo, tipStep(historySHA), versionStep("v1.0.0-rc.1", "{}"), notesStep(historySHA, firstNotes), releasesStep()}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := runWithGH(t, tc.args, tc.steps...)
				if err != nil {
					t.Fatal(err)
				}
				want := fmt.Sprintf(`Release     https://github.com/example/product %[1]s
Commit      %[2]s
Previous    no published stable release
Downloads   unknown (no stable release baseline)

GitHub release body

- First release.

Start command
  release start %[1]s --commit %[2]s
`, tc.args[1], tc.sha)
				if got != want {
					t.Fatalf("got %q, want %q", got, want)
				}
			})
		}
	})
	t.Run("error", func(t *testing.T) {
		failedDispatch := dispatch
		failedDispatch.Fail = true
		noURL := dispatch
		noURL.Output = ""
		for _, tc := range []struct {
			name  string
			args  []string
			steps []ghStep
			want  string
		}{
			{"invalid branch", []string{"start", version, "--branch", "fix..bug"}, nil, "literal short Git branch"},
			{"empty CI workflow", []string{"publish-module", version, "--commit", historySHA, "--require-ci", ""}, nil, "workflow filename"},
			{"missing check-ci workflow", []string{"check-ci", version, "--commit", historySHA}, nil, "requires --require-ci"},
			{"missing asset directory", []string{"publish-assets", version, "--commit", historySHA, "--require-ci", "check.yml"}, nil, "usage:"},
			{"missing asset CI workflow", []string{"publish-assets", version, "--commit", historySHA, "--assets", "."}, nil, "usage:"},
			{"unresolvable default branch", []string{"start", version}, []ghStep{repo, {Args: tipStep("").Args, Fail: true}}, "resolve published commit trunk"},
			{"missing publish commit", []string{"publish-module", version}, nil, "requires --commit"},
			{"empty version", []string{"preview", ""}, nil, "expected a full semantic version"},
			{"propose next without a stable tag", []string{"preview"}, []ghStep{repo, tipStep(historySHA), notesStep(historySHA, notes), tagsStep("nightly", "v1.0.0-rc.1")}, "no published stable semver tag"},
			{"propose an already used version", []string{"preview"}, []ghStep{repoStep(`{"tagName":"v1.0.0"}`), tipStep(historySHA), notesStep(historySHA, notes), tagsStep("v1.0.0"), versionStep("v1.0.1", `{"kind":"Tag","oid":"`+defaultSHA+`"}`)}, "already has a tag or release"},
			{"build metadata", []string{"preview", "v1.0.0+local"}, nil, "expected a full semantic version"},
			{"tag without a release", []string{"preview", version}, []ghStep{repo, tipStep(historySHA), versionStep(version, `{"kind":"Tag","oid":"`+defaultSHA+`"}`)}, "already has a tag or release"},
			{"draft without a tag", start, []ghStep{repo, tipStep(historySHA), versionStep(version, `{"id":42}`)}, "already has a tag or release"},
			{"published release", start, []ghStep{repo, tipStep(historySHA), versionStep(version, `{"id":42,"kind":"Commit","oid":"`+defaultSHA+`"}`)}, "already has a tag or release"},
			{"stale preview", []string{"preview", version, "--commit", foreignSHA}, []ghStep{repo, tipStep(defaultSHA)}, "not the tip of trunk"},
			{"stale start", start, []ghStep{repo, tipStep(defaultSHA)}, "not the tip of trunk"},
			{"stale build", []string{"prepare", version, "--commit", historySHA, "--require-ci", "ci.yml"}, []ghStep{repo, tipStep(defaultSHA)}, "not the tip of trunk"},
			{"workflow unavailable", start, append(slices.Clone(pinned), failedDispatch), "before retrying"},
			{"dispatch response lost", start, append(slices.Clone(pinned), noURL), "before retrying"},
			{"title-only release", start, []ghStep{repo, tipStep(historySHA), free, notesStep(historySHA, "# Pending release notes\n")}, "add public release notes"},
			{"empty public notes", start, []ghStep{repo, tipStep(historySHA), free, notesStep(historySHA, "# Pending release notes\n\n## Documentation updates\n- Guide only.")}, "add public release notes"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := runWithGH(t, tc.args, tc.steps...)
				if err == nil || !strings.Contains(err.Error(), tc.want) || got != "" {
					t.Fatalf("output %q, error %v, want %q", got, err, tc.want)
				}
			})
		}
	})
}
