package main

import (
	"bytes"
	"cmp"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	api        = "repos/example/product"
	repoURL    = "https://github.com/example/product"
	token      = "test-token"
	body       = "- Public note."
	notes      = "# Pending release notes\n\n" + body + "\n\n## Documentation updates\n- Private guide edits."
	defaultSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	historySHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	foreignSHA = "cccccccccccccccccccccccccccccccccccccccc"
)

// apiStep is one expected GitHub API request and its response.
type apiStep struct {
	Method string            // Defaults to GET.
	Path   string            // Relative to https://api.github.com/, or absolute.
	Vars   map[string]string // GraphQL variables when Path is "graphql".
	JSON   string            // Expected JSON request body.
	Body   string            // Expected raw request body.
	Output string
	Link   string // Link response header.
	// Location answers with a 307 redirect to this absolute URL.
	Location string
	// Status is an error status for a request GitHub accepted. Use 404 for a
	// failed read and 500 for a failed write; send retries neither.
	Status int
	Delay  time.Duration // Time GitHub takes to respond, such as a slow upload.
}

// fakeGitHub serves the expected requests in order. A mismatch fails the test
// and stops serving, so a lost-response test cannot swallow it.
type fakeGitHub struct {
	t     *testing.T
	steps []apiStep
}

func (f *fakeGitHub) RoundTrip(req *http.Request) (*http.Response, error) {
	var payload []byte
	if req.Body != nil {
		var err error
		if payload, err = io.ReadAll(req.Body); err != nil {
			return nil, err
		}
	}
	if err := f.match(req, payload); err != nil {
		f.t.Errorf("%s %s: %v", req.Method, req.URL, err)
		f.steps = nil
		return nil, err
	}
	step := f.steps[0]
	f.steps = f.steps[1:]
	time.Sleep(step.Delay) //nolint:idiomcheck // Only synctest tests set Delay, so the sleep is virtual.
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(step.Output)), Request: req}
	if step.Link != "" {
		resp.Header.Set("Link", step.Link)
	}
	if step.Location != "" {
		resp.StatusCode = http.StatusTemporaryRedirect
		resp.Header.Set("Location", step.Location)
	}
	if step.Status != 0 {
		resp.StatusCode = step.Status
		resp.Body = io.NopCloser(strings.NewReader(`{"message":"response lost"}`))
	}
	return resp, nil
}

func (f *fakeGitHub) match(req *http.Request, payload []byte) error {
	if len(f.steps) == 0 {
		return errors.New("unexpected additional request")
	}
	step := &f.steps[0]
	want, err := url.Parse("https://api.github.com/")
	if err == nil {
		want, err = want.Parse(step.Path)
	}
	if err != nil {
		return err
	}
	method := cmp.Or(step.Method, http.MethodGet)
	if step.Vars != nil {
		method = http.MethodPost
	}
	if req.Method != method || req.URL.Host != want.Host || req.URL.RequestURI() != want.RequestURI() {
		return fmt.Errorf("want %s %s", method, want)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer "+token {
		return fmt.Errorf("authorization %q", got)
	}
	switch {
	case step.Vars != nil:
		var got graphqlRequest
		if err := json.Unmarshal(payload, &got); err != nil || !reflect.DeepEqual(got.Variables, step.Vars) {
			return fmt.Errorf("GraphQL variables %s, want %v", payload, step.Vars)
		}
	case step.JSON != "":
		var got, want map[string]any
		if json.Unmarshal(payload, &got) != nil || json.Unmarshal([]byte(step.JSON), &want) != nil || !reflect.DeepEqual(got, want) {
			return fmt.Errorf("request JSON %s, want %s", payload, step.JSON)
		}
	case string(payload) != step.Body:
		return fmt.Errorf("request body %q, want %q", payload, step.Body)
	}
	return nil
}

//nolint:paralleltest // Subtests share the process working directory, environment and HTTP transport.
func TestRun(t *testing.T) {
	t.Run("check working copy offline", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		check := func() error { return run(t.Context(), []string{"check"}, io.Discard, io.Discard) }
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
	t.Setenv("GH_TOKEN", token)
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
			apiStep{Path: api + "/contents/go.mod?ref=" + f.parent, Output: "module github.com/example/product"},
			recentRunsStep("check.yml", workflowRun("push", "trunk", f.parent, "completed", "success")),
		)
		out, err := runWithAPI(t, []string{"prepare", version, "--commit", f.parent, "--require-ci", "check.yml"}, calls...)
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
	candidate := []apiStep{repo, tipStep(historySHA), notesStep(historySHA, notes)}
	free := versionStep(version, releaseLookup{})
	pinned := slices.Insert(slices.Clone(candidate), 2, free)
	dispatchStep := func(inputs string) apiStep {
		return apiStep{Method: "POST", Path: api + "/actions/workflows/release-start.yml/dispatches", JSON: `{"ref":"trunk","inputs":{` + inputs + `}}`, Output: `{"html_url":"` + runURL + `"}`}
	}
	dispatch := dispatchStep(`"version":"` + version + `","commit":"` + historySHA + `"`)
	start := []string{"start", version, "--commit", historySHA}
	t.Run("short lived backport branch", func(t *testing.T) {
		const branchName = "fix/owner's-timeout"
		const branchVersion = "v1.0.1"
		const base = "v1.0.0"
		const latest = "v1.1.0"
		args := []string{"start", branchVersion, "--branch", branchName}
		branchTip := apiStep{Path: api + "/commits/refs%2Fheads%2Ffix%2Fowner%27s-timeout", Output: `{"sha":"` + historySHA + `"}`}
		calls := []apiStep{repoStep(`{"tagName":"v1.1.0"}`), branchTip, versionStep(branchVersion, releaseLookup{}), notesStep(historySHA, notes), releasesStep(base, latest)}
		probe := func(newer, prior string, extra ...apiStep) []apiStep {
			return append(append(slices.Clone(calls), compareStep(latest, historySHA, newer), compareStep(base, historySHA, prior)), extra...)
		}
		t.Run("valid", func(t *testing.T) {
			send := dispatchStep(`"version":"` + branchVersion + `","commit":"` + historySHA + `","branch":"` + branchName + `"`)
			got, err := runWithAPI(t, args, probe("diverged", "ahead", send)...)
			if err != nil || got != runURL+"\n" {
				t.Fatalf("dispatch returned %q, %v", got, err)
			}
			got, err = runWithAPI(t, append([]string{"preview"}, args[1:]...), probe("behind", "ahead", assetsStep(base))...)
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
			prerelease := append(slices.Clone(calls[:4]), releasesStep(base, rc, latest), compareStep(latest, historySHA, "diverged"), compareStep(rc, historySHA, "ahead"), compareStep(base, historySHA, "ahead"), assetsStep(rc))
			got, err = runWithAPI(t, append([]string{"preview"}, args[1:]...), prerelease...)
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
				if _, err := runWithAPI(t, args, probe(tc.newer, tc.prior)...); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("got %v, want %s", err, tc.want)
				}
			}
			const future = "v1.20.1"
			forward := []string{"start", future, "--branch", branchName}
			if _, err := runWithAPI(t, forward, calls[0], branchTip, versionStep(future, releaseLookup{}), calls[3], calls[4], compareStep("v1.1.0", historySHA, "diverged"), compareStep("v1.0.0", historySHA, "ahead")); err == nil || !strings.Contains(err.Error(), "must include v1.1.0") {
				t.Fatalf("forward release from stale branch: %v", err)
			}

			if _, err := runWithAPI(t, args[:2], calls[0], tipStep(historySHA), calls[2], calls[3], calls[4], compareStep(base, historySHA, "ahead")); err == nil || !strings.Contains(err.Error(), "select the branch") {
				t.Fatalf("implicit default backport: %v", err)
			}
			if _, err := runWithAPI(t, append(slices.Clone(args), "--commit", foreignSHA), calls[0], branchTip); err == nil || !strings.Contains(err.Error(), branchName) {
				t.Fatalf("stale branch SHA: %v", err)
			}
			if _, err := runWithAPI(t, forward[:2], calls[0], tipStep(historySHA), versionStep(future, releaseLookup{}), calls[3], calls[4], compareStep(latest, historySHA, "diverged"), compareStep(base, historySHA, "ahead")); err == nil || !strings.Contains(err.Error(), "must include "+latest) {
				t.Fatalf("default branch missing latest hotfix: %v", err)
			}
			for _, tc := range []struct{ tag, want string }{
				{"v0.9.0", "no published stable release"},
				{"v1.0.2", "already has a newer patch"},
			} {
				steps := append(slices.Clone(calls[:4]), releasesStep(tc.tag, latest), compareStep(latest, historySHA, "diverged"), compareStep(tc.tag, historySHA, "diverged"))
				if _, err := runWithAPI(t, args, steps...); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("got %v, want %s", err, tc.want)
				}
			}
		})
	})

	t.Run("check-ci", func(t *testing.T) {
		args := []string{"check-ci", version, "--commit", historySHA, "--require-ci", "test.yml"}
		module := apiStep{Path: api + "/contents/go.mod?ref=" + historySHA, Output: "module github.com/example/product"}
		run := func(status, conclusion string) string {
			return workflowRun("push", "trunk", historySHA, status, conclusion)
		}
		ci := recentRunsStep("test.yml", run("completed", "success"))
		queued := recentRunsStep("test.yml", run("queued", ""))
		// Runs of the same commit from another event or branch never count.
		decoys := recentRunsStep("test.yml", workflowRun("workflow_dispatch", "trunk", historySHA, "completed", "success"), workflowRun("push", "fix", historySHA, "completed", "success"))
		missing := []apiStep{decoys, pushRunsStep("test.yml", "trunk", historySHA)}
		t.Run("valid", func(t *testing.T) {
			t.Run("completed", func(t *testing.T) {
				out, err := runWithAPI(t, args, append(slices.Clone(candidate), module, ci)...)
				if err != nil || out != "" {
					t.Fatalf("got %q, %v", out, err)
				}
			})
			t.Run("cancelled jobs allowed", func(t *testing.T) {
				failed := recentRunsStep("test.yml", run("completed", "failure"))
				jobs := jobsStep(0, [2]string{"check: ubuntu-latest", "success"}, [2]string{"check: macos-latest", "cancelled"})
				out, err := runWithAPI(t, append(slices.Clone(args), "--allow-cancelled"), append(slices.Clone(candidate), module, failed, jobs)...)
				if err != nil || out != "" {
					t.Fatalf("got %q, %v", out, err)
				}
			})
			t.Run("older than the recent runs", func(t *testing.T) {
				older := pushRunsStep("test.yml", "trunk", historySHA, run("completed", "success"))
				out, err := runWithAPI(t, args, append(slices.Clone(candidate), module, decoys, older)...)
				if err != nil || out != "" {
					t.Fatalf("got %q, %v", out, err)
				}
			})
			t.Run("newly pushed workflow appears", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					steps := append(slices.Clone(candidate), module)
					steps = append(append(steps, missing...), queued, ci)
					got, err := runWithAPI(t, args, steps...)
					if err != nil || got != "" {
						t.Fatalf("got %q, %v", got, err)
					}
				})
			})
		})
		t.Run("error", func(t *testing.T) {
			t.Run("cancelled jobs allowed", func(t *testing.T) {
				failed := recentRunsStep("test.yml", run("completed", "failure"))
				allow := append(slices.Clone(args), "--allow-cancelled")
				for _, tc := range []struct {
					name string
					jobs apiStep
					want string
				}{
					{"failed job", jobsStep(0, [2]string{"check: macos-latest", "cancelled"}, [2]string{"check: ubuntu-latest", "failure"}), `test.yml push CI job "check: ubuntu-latest" at ` + historySHA + ` concluded "failure": https://github.com/example/product/actions/runs/3/job/1`},
					{"no successful job", jobsStep(0, [2]string{"check: macos-latest", "cancelled"}), "test.yml push CI at " + historySHA + ` concluded "failure" without a successful job: https://github.com/example/product/actions/runs/3`},
					{"unchecked page", jobsStep(101, [2]string{"check: ubuntu-latest", "success"}), "test.yml push CI at " + historySHA + " has 101 jobs; only the first page of 1 is checked: https://github.com/example/product/actions/runs/3"},
				} {
					t.Run(tc.name, func(t *testing.T) {
						out, err := runWithAPI(t, allow, append(slices.Clone(candidate), module, failed, tc.jobs)...)
						if err == nil || err.Error() != tc.want || out != "" {
							t.Fatalf("got %q, %v; want %s", out, err, tc.want)
						}
					})
				}
			})
			for _, tc := range []struct {
				name     string
				polls    []apiStep
				duration time.Duration
				want     string
			}{
				{"missing after one minute", slices.Repeat(missing, 6), time.Minute, "no test.yml push CI run for " + historySHA + " on trunk within a minute; push the commit to trunk or check " + repoURL + "/actions/workflows/test.yml"},
				{"queued for one hour after discovery", append(slices.Clone(missing), slices.Repeat([]apiStep{queued}, 360)...), 10*time.Second + time.Hour, "test.yml push CI at " + historySHA + " still queued after an hour: https://github.com/example/product/actions/runs/3"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						since := time.Now()
						steps := append(slices.Clone(candidate), module)
						out, err := runWithAPI(t, args, append(steps, tc.polls...)...)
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
			got, err := runWithAPI(t, []string{"start", version}, repo, commit, free, notesStep(historySHA, notes), dispatch)
			if err != nil || got != runURL+"\n" {
				t.Fatalf("got %q, %v; want %q", got, err, runURL)
			}
		})
		t.Run("dispatch reviewed candidate", func(t *testing.T) {
			got, err := runWithAPI(t, start, append(slices.Clone(pinned), dispatch)...)
			if err != nil || got != runURL+"\n" {
				t.Fatalf("got %q, %v; want %q", got, err, runURL)
			}
		})
		t.Run("dispatch allowing cancelled CI jobs", func(t *testing.T) {
			allow := dispatchStep(`"version":"` + version + `","commit":"` + historySHA + `","allow-cancelled":"true"`)
			got, err := runWithAPI(t, append(slices.Clone(start), "--allow-cancelled"), append(slices.Clone(pinned), allow)...)
			if err != nil || got != runURL+"\n" {
				t.Fatalf("got %q, %v; want %q", got, err, runURL)
			}
		})
		t.Run("changelog in public body before the documentation queue", func(t *testing.T) {
			const tag = "v0.3.0"
			queue := strings.Repeat("- Update the installation guide.\n", 8)
			steps := []apiStep{repoStep(`{"tagName":"v0.3.0"}`), tipStep(historySHA), free, notesStep(historySHA, "# Pending release notes\n\n"+body+"\n\n## Documentation updates\n"+queue),
				releasesStep("v2.0.0", tag, "v0.2.0", "v0.10.0", "nightly"),
				compareStep("v0.10.0", historySHA, "diverged"), compareStep(tag, historySHA, "ahead"),
				assetsStep(tag)}
			got, err := runWithAPI(t, []string{"preview", version}, steps...)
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
			got, err := runWithAPI(t, []string{"preview", version}, append(slices.Clone(pinned), releasesStep())...)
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
				steps := append([]apiStep{repoStep(`{"tagName":"` + tc.latest + `"}`), tipStep(historySHA), notesStep(historySHA, tc.notes)}, tagsStep(tc.tags...)...)
				steps = append(steps, versionStep(tc.version, releaseLookup{}), releasesStep(tc.latest), compareStep(tc.latest, historySHA, "ahead"), assetsStep(tc.latest))
				got, err := runWithAPI(t, []string{"preview"}, steps...)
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
			steps []apiStep
		}{
			{"first release on remote default", []string{"preview", version}, defaultSHA, []apiStep{repo, tipStep(defaultSHA), free, notesStep(defaultSHA, firstNotes), releasesStep()}},
			{"explicit default-branch tip", []string{"preview", "v1.0.0-rc.1", "--commit", historySHA}, historySHA, []apiStep{repo, tipStep(historySHA), versionStep("v1.0.0-rc.1", releaseLookup{}), notesStep(historySHA, firstNotes), releasesStep()}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := runWithAPI(t, tc.args, tc.steps...)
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
		failedDispatch.Status = http.StatusInternalServerError
		noURL := dispatch
		noURL.Output = "{}"
		for _, tc := range []struct {
			name  string
			args  []string
			steps []apiStep
			want  string
		}{
			{"invalid branch", []string{"start", version, "--branch", "fix..bug"}, nil, "literal short Git branch"},
			{"empty CI workflow", []string{"publish-module", version, "--commit", historySHA, "--require-ci", ""}, nil, "workflow filename"},
			{"missing check-ci workflow", []string{"check-ci", version, "--commit", historySHA}, nil, "requires --require-ci"},
			{"missing asset directory", []string{"publish-assets", version, "--commit", historySHA, "--require-ci", "check.yml"}, nil, "usage:"},
			{"missing asset CI workflow", []string{"publish-assets", version, "--commit", historySHA, "--assets", "."}, nil, "usage:"},
			{"unresolvable default branch", []string{"start", version}, []apiStep{repo, {Path: tipStep("").Path, Status: http.StatusNotFound}}, "resolve published commit trunk"},
			{"missing publish commit", []string{"publish-module", version}, nil, "requires --commit"},
			{"empty version", []string{"preview", ""}, nil, "expected a full semantic version"},
			{"propose next without a stable tag", []string{"preview"}, append([]apiStep{repo, tipStep(historySHA), notesStep(historySHA, notes)}, tagsStep("nightly", "v1.0.0-rc.1")...), "no published stable semver tag"},
			{"propose an already used version", []string{"preview"}, append(append([]apiStep{repoStep(`{"tagName":"v1.0.0"}`), tipStep(historySHA), notesStep(historySHA, notes)}, tagsStep("v1.0.0")...), versionStep("v1.0.1", releaseLookup{Kind: "Tag", OID: defaultSHA})), "already has a tag or release"},
			{"build metadata", []string{"preview", "v1.0.0+local"}, nil, "expected a full semantic version"},
			{"tag without a release", []string{"preview", version}, []apiStep{repo, tipStep(historySHA), versionStep(version, releaseLookup{Kind: "Tag", OID: defaultSHA})}, "already has a tag or release"},
			{"draft without a tag", start, []apiStep{repo, tipStep(historySHA), versionStep(version, releaseLookup{ID: 42})}, "already has a tag or release"},
			{"published release", start, []apiStep{repo, tipStep(historySHA), versionStep(version, releaseLookup{ID: 42, Kind: "Commit", OID: defaultSHA})}, "already has a tag or release"},
			{"unavailable repository", start, []apiStep{{Path: repo.Path, Vars: repo.Vars, Output: graphqlData("null")}}, "repository example/product unavailable"},
			{"repository lost during lookup", start, []apiStep{repo, tipStep(historySHA), {Path: free.Path, Vars: free.Vars, Output: graphqlData("null")}}, "look up release and tag " + version + ": repository unavailable"},
			{"stale preview", []string{"preview", version, "--commit", foreignSHA}, []apiStep{repo, tipStep(defaultSHA)}, "not the tip of trunk"},
			{"stale start", start, []apiStep{repo, tipStep(defaultSHA)}, "not the tip of trunk"},
			{"stale build", []string{"prepare", version, "--commit", historySHA, "--require-ci", "ci.yml"}, []apiStep{repo, tipStep(defaultSHA)}, "not the tip of trunk"},
			{"workflow unavailable", start, append(slices.Clone(pinned), failedDispatch), "before retrying"},
			{"dispatch response lost", start, append(slices.Clone(pinned), noURL), "before retrying"},
			{"title-only release", start, []apiStep{repo, tipStep(historySHA), free, notesStep(historySHA, "# Pending release notes\n")}, "add public release notes"},
			{"empty public notes", start, []apiStep{repo, tipStep(historySHA), free, notesStep(historySHA, "# Pending release notes\n\n## Documentation updates\n- Guide only.")}, "add public release notes"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := runWithAPI(t, tc.args, tc.steps...)
				if err == nil || !strings.Contains(err.Error(), tc.want) || got != "" {
					t.Fatalf("output %q, error %v, want %q", got, err, tc.want)
				}
			})
		}
	})
}

func TestGit(t *testing.T) {
	t.Parallel()

	const want = "fatal: 'fix..bug' is not a valid branch name"
	if _, err := git(t.Context(), nil, "check-ref-format", "--branch", "fix..bug"); err == nil || !strings.HasSuffix(err.Error(), ": "+want) {
		t.Fatalf("got %v, want an error ending with %q", err, want)
	}
}

func TestParseOrigin(t *testing.T) {
	t.Parallel()

	t.Run("valid", func(t *testing.T) {
		t.Parallel()

		for origin, want := range map[string]repositoryID{
			"https://github.com/example/product":           {"github.com", "example", "product"},
			"https://user@GitHub.com/example/product.git/": {"github.com", "example", "product"},
			"ssh://git@ghe.example.com:2222/team/tool.git": {"ghe.example.com", "team", "tool"},
			"git@github.com:example/product.git":           {"github.com", "example", "product"},
			"github.com:example/product":                   {"github.com", "example", "product"},
		} {
			if got, err := parseOrigin(origin); err != nil || got != want {
				t.Fatalf("%s: got %+v, %v; want %+v", origin, got, err, want)
			}
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()

		for _, origin := range []string{"/srv/git/product.git", "file:///srv/product.git", "file://github.com/example/product", "ssh:///example/product", "https://github.com/example", "https://github.com/a/b/c", "git@github.com:product.git", "git@github.com?x:example/product", "a@b@github.com:example/product"} {
			if got, err := parseOrigin(origin); err == nil {
				t.Fatalf("%s: accepted as %+v", origin, got)
			}
		}
	})
}

func graphqlData(repository string) string {
	return `{"data":{"repository":` + repository + `}}`
}

func repoStep(latest string) apiStep {
	return apiStep{Path: "graphql", Vars: map[string]string{"owner": "example", "name": "product"},
		Output: graphqlData(`{"url":"` + repoURL + `","defaultBranchRef":{"name":"trunk"},"latestRelease":` + latest + `}`)}
}

// recentRunsStep answers the unfiltered run listing of workflow with runs, newest first.
func recentRunsStep(workflow string, runs ...string) apiStep {
	return apiStep{Path: api + "/actions/workflows/" + workflow + "/runs?per_page=100", Output: `{"workflow_runs":[` + strings.Join(runs, ",") + "]}"}
}

// pushRunsStep answers the filtered push run listing of workflow for sha on branch.
func pushRunsStep(workflow, branch, sha string, runs ...string) apiStep {
	query := "event=push&branch=" + url.QueryEscape(branch) + "&head_sha=" + sha + "&per_page=100"
	return apiStep{Path: api + "/actions/workflows/" + workflow + "/runs?" + query, Output: `{"workflow_runs":[` + strings.Join(runs, ",") + "]}"}
}

// workflowRun is one run as the listing reports it.
func workflowRun(event, branch, sha, status, conclusion string) string {
	return fmt.Sprintf(`{"id":3,"event":%q,"head_branch":%q,"head_sha":%q,"status":%q,"conclusion":%q,"html_url":"https://github.com/example/product/actions/runs/3"}`, event, branch, sha, status, conclusion)
}

// jobsStep answers the job listing of run 3 with completed jobs given as
// name and conclusion. total overrides the reported job count when nonzero.
func jobsStep(total int, jobs ...[2]string) apiStep {
	list := make([]string, 0, len(jobs))
	for i, j := range jobs {
		list = append(list, fmt.Sprintf(`{"name":%q,"status":"completed","conclusion":%q,"html_url":"https://github.com/example/product/actions/runs/3/job/%d"}`, j[0], j[1], i))
	}
	return apiStep{Path: api + "/actions/runs/3/jobs?per_page=100", Output: fmt.Sprintf(`{"total_count":%d,"jobs":[%s]}`, cmp.Or(total, len(list)), strings.Join(list, ","))}
}

func tipStep(sha string) apiStep {
	return apiStep{Path: api + "/commits/refs%2Fheads%2Ftrunk", Output: `{"sha":"` + sha + `"}`}
}

// versionStep answers the release and tag lookup with found, where a zero ID
// or empty Kind means GitHub has no such release or tag.
func versionStep(version string, found releaseLookup) apiStep {
	release, ref := "null", "null"
	if found.ID != 0 {
		release = fmt.Sprintf(`{"databaseId":%d}`, found.ID)
	}
	if found.Kind != "" {
		ref = fmt.Sprintf(`{"target":{"__typename":%q,"oid":%q}}`, found.Kind, found.OID)
	}
	return apiStep{Path: "graphql", Vars: map[string]string{"owner": "example", "name": "product", "version": version, "ref": "refs/tags/" + version},
		Output: graphqlData(`{"release":` + release + `,"ref":` + ref + `}`)}
}

func releasesStep(tags ...string) apiStep {
	items := make([]string, len(tags))
	for i, tag := range tags {
		items[i] = fmt.Sprintf(`{"tag_name":%q,"draft":false}`, tag)
	}
	return apiStep{Path: api + "/releases?per_page=100", Output: "[" + strings.Join(items, ",") + "]"}
}

// tagsStep lists tags over two pages to follow the Link header.
func tagsStep(tags ...string) []apiStep {
	page := func(tags []string) string {
		items := make([]string, len(tags))
		for i, tag := range tags {
			items[i] = fmt.Sprintf(`{"name":%q}`, tag)
		}
		return "[" + strings.Join(items, ",") + "]"
	}
	const next = "https://api.github.com/repositories/1/tags?per_page=100&page=2"
	n := len(tags) / 2
	return []apiStep{
		{Path: api + "/tags?per_page=100", Output: page(tags[:n]), Link: `<` + next + `>; rel="next", <` + next + `>; rel="last"`},
		{Path: next, Output: page(tags[n:])},
	}
}

func compareStep(tag, sha, status string) apiStep {
	return apiStep{Path: api + "/compare/" + tag + "..." + sha + "?per_page=1", Output: `{"status":"` + status + `"}`}
}

func notesStep(sha, content string) apiStep {
	return apiStep{Path: api + "/contents/RELEASE_NOTES.md?ref=" + sha, Output: content}
}

// assetsStep answers the previous release's downloads.
func assetsStep(tag string) apiStep {
	return apiStep{Path: api + "/releases/tags/" + tag, Output: `{"assets":[]}`}
}

// serveGitHub replaces http.DefaultTransport with a fakeGitHub for the test.
func serveGitHub(t *testing.T, steps ...apiStep) *fakeGitHub {
	f := &fakeGitHub{t: t, steps: slices.Clone(steps)}
	prev := http.DefaultTransport
	http.DefaultTransport = f
	t.Cleanup(func() { http.DefaultTransport = prev })
	return f
}

func runWithAPI(t *testing.T, args []string, steps ...apiStep) (string, error) {
	f := serveGitHub(t, steps...)
	var out bytes.Buffer
	err := run(t.Context(), args, &out, io.Discard)
	if len(f.steps) != 0 {
		t.Fatalf("unconsumed requests %+v; command returned %v", f.steps, err)
	}
	return out.String(), err
}
