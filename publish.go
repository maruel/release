package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/mod/modfile"

	"golang.org/x/mod/semver"
)

var errNoCIRun = errors.New("no push CI run")

// publisher gates the cleanup commit on its parent’s CI and tags it after verifying the downloads.
type publisher struct {
	*candidate

	repo     *repository
	assets   *assetBundle
	progress io.Writer // Receives the CI runs being waited for and the cancelled jobs accepted.
	workflow string    // Push CI workflow filename.
	// allowCancelled accepts a completed run whose unsuccessful jobs were
	// all cancelled, such as a job no hosted runner picked up.
	allowCancelled bool
}

func (m *publisher) publish(ctx context.Context, out io.Writer) error {
	state, err := m.lookup(ctx)
	if err != nil {
		return err
	}
	if state.release == nil || state.release.Draft {
		if err := m.requireCI(ctx); err != nil {
			return err
		}
		if err := gitRepository(m.repo.URL).advanceRelease(ctx, m.candidate, m.repo.releaseBranch); err != nil {
			return err
		}
		if m.assets != nil && state.release == nil {
			writeErr := m.write(ctx, nil, true)
			state, err = m.lookup(ctx)
			if err == nil && state.release == nil {
				err = errors.New("GitHub has no matching draft")
			}
			if err != nil {
				return fmt.Errorf("stage %s: %w", m.version, errors.Join(writeErr, err))
			}
		}
		for len(state.missing) != 0 {
			names := state.missing
			// The checksum file commits the complete batch to the draft. Upload
			// it first so a retry with different staged bytes detects a conflict.
			if slices.Contains(names, checksumFile) {
				names = []string{checksumFile}
			}
			writeErr := m.assets.upload(ctx, m.repo.gh, state.release.UploadURL, names)
			state, err = m.lookup(ctx)
			if err == nil && state.release == nil {
				err = errors.New("draft disappeared after upload")
			}
			if err == nil {
				for _, name := range names {
					if slices.Contains(state.missing, name) {
						err = fmt.Errorf("GitHub is missing uploaded asset %q", name)
						break
					}
				}
			}
			if err != nil {
				return fmt.Errorf("stage %s assets: %w", m.version, errors.Join(writeErr, err))
			}
		}
		if state.release == nil || state.release.Draft {
			writeErr := m.write(ctx, state.release, false)
			// GitHub can accept a write even when its response is lost.
			state, err = m.lookup(ctx)
			if err == nil && (state.release == nil || state.release.Draft) {
				err = errors.New("GitHub has no matching published release yet")
			}
			if err != nil {
				return fmt.Errorf("verify %s after publication: %w", m.version, errors.Join(writeErr, err))
			}
		}
	}
	_, err = fmt.Fprintln(out, state.release.URL)
	return err
}

func (m *publisher) write(ctx context.Context, existing *githubRelease, draft bool) error {
	method, path := "POST", m.repo.api()+"/releases"
	payload := map[string]any{}
	if existing == nil {
		payload["tag_name"] = m.version
		payload["name"] = m.version
		payload["body"] = string(m.body)
		payload["target_commitish"] = m.releaseSHA
		payload["prerelease"] = semver.Prerelease(m.version) != ""
	} else {
		method = "PATCH"
		path += "/" + strconv.FormatInt(existing.ID, 10)
	}
	if draft || existing != nil {
		payload["draft"] = draft
	}
	if !draft {
		latest := "legacy"
		if m.repo.isBackport(m.version) {
			latest = "false"
		}
		payload["make_latest"] = latest
	}
	return m.repo.gh.sendJSON(ctx, method, path, "", payload, nil)
}

// requireCI checks the candidate’s root module path and waits for its push CI.
func (m *publisher) requireCI(ctx context.Context) error {
	r := m.repo
	workflow := m.workflow
	data, err := r.gh.getRaw(ctx, r.api()+"/contents/go.mod?ref="+m.sha)
	if err != nil {
		return fmt.Errorf("read go.mod at %s: %w", m.sha, err)
	}
	want := r.host + "/" + r.owner + "/" + r.name
	if major := semver.Major(m.version); major != "v0" && major != "v1" {
		want += "/" + major
	}
	if got := modfile.ModulePath(data); got != want {
		return fmt.Errorf("version %s requires module %s; candidate declares %q", m.version, want, got)
	}

	deadline := time.Now().Add(time.Minute)
	var seen bool
	var last ciRun
	for time.Now().Before(deadline) {
		// Bound the API calls as well as the time between polls.
		pollCtx, cancel := context.WithDeadline(ctx, deadline)
		run, err := m.findCIRun(pollCtx)
		cause := pollCtx.Err()
		cancel()
		switch {
		case errors.Is(err, errNoCIRun):
			if seen {
				return fmt.Errorf("%s push CI run disappeared for %s: %s", workflow, m.sha, last.URL)
			}
		case err != nil:
			return fmt.Errorf("look up %s push CI at %s: %w", workflow, m.sha, errors.Join(err, cause))
		default:
			switch run.Status {
			case "completed":
				if run.Conclusion == "success" {
					return nil
				}
				if m.allowCancelled {
					return m.acceptCancelledJobs(ctx, run)
				}
				return fmt.Errorf("%s push CI at %s concluded %q: %s", workflow, m.sha, run.Conclusion, run.URL)
			case "requested", "queued", "waiting", "pending", "in_progress":
				if !seen {
					deadline = time.Now().Add(time.Hour)
					seen = true
				}
				if run.URL != last.URL {
					_, _ = fmt.Fprintln(m.progress, "Waiting for", workflow, run.URL)
				}
				last = *run
			default:
				return fmt.Errorf("unexpected %s push CI status %q: %s", workflow, run.Status, run.URL)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(10*time.Second, time.Until(deadline))):
		}
	}
	if seen {
		return fmt.Errorf("%s push CI at %s still %s after an hour: %s", workflow, m.sha, last.Status, last.URL)
	}
	return fmt.Errorf("no %s push CI run for %s on %s within a minute; push the commit to %s or check %s",
		workflow, m.sha, r.releaseBranch, r.releaseBranch, r.URL+"/actions/workflows/"+url.PathEscape(workflow))
}

// findCIRun returns the newest push run of workflow for the candidate on the release branch, or errNoCIRun.
//
// GitHub serves filtered run listings from an index that can lag by many
// minutes: on 2026-12-02 a completed push run stayed missing from every
// event, branch, head_sha, or created filter for over ten minutes while the
// unfiltered listing returned it. Scan the unfiltered recent runs first, then
// fall back to the filtered query for a commit older than that page.
//
// TODO: A run both missing from the lagging index and older than the 100
// newest runs of workflow is not found; no release has hit this yet. If one
// does, replace the two single-page queries with an iter.Seq2[ciRun, error]
// that follows the Link rel="next" header page by page,
// stops when the caller finds a match, and caps the pages per poll: requireCI
// polls every 10s for up to an hour, and a missing run scans every page.
func (m *publisher) findCIRun(ctx context.Context) (*ciRun, error) {
	r := m.repo
	path := r.api() + "/actions/workflows/" + url.PathEscape(m.workflow) + "/runs?"
	for _, query := range []string{
		"per_page=100",
		"event=push&branch=" + url.QueryEscape(r.releaseBranch) + "&head_sha=" + m.sha + "&per_page=100",
	} {
		var list ciRunList
		if err := r.gh.getJSON(ctx, path+query, &list); err != nil {
			return nil, err
		}
		// GitHub lists the newest run first.
		for i := range list.Runs {
			if run := &list.Runs[i]; run.Event == "push" && run.HeadBranch == r.releaseBranch && run.HeadSHA == m.sha {
				return run, nil
			}
		}
	}
	return nil, errNoCIRun
}

// acceptCancelledJobs accepts a completed unsuccessful run when its latest
// attempt has at least one successful job and every other job was cancelled.
// It reports each cancelled job on progress.
func (m *publisher) acceptCancelledJobs(ctx context.Context, run *ciRun) error {
	var list ciJobList
	if err := m.repo.gh.getJSON(ctx, m.repo.api()+"/actions/runs/"+strconv.FormatInt(run.ID, 10)+"/jobs?per_page=100", &list); err != nil {
		return fmt.Errorf("list %s push CI jobs at %s: %w", m.workflow, m.sha, err)
	}
	if list.TotalCount != len(list.Jobs) {
		return fmt.Errorf("%s push CI at %s has %d jobs; only the first page of %d is checked: %s", m.workflow, m.sha, list.TotalCount, len(list.Jobs), run.URL)
	}
	var passed bool
	var cancelled []ciJob
	for _, j := range list.Jobs {
		switch {
		case j.Status != "completed":
			return fmt.Errorf("%s push CI job %q at %s is %s: %s", m.workflow, j.Name, m.sha, j.Status, j.URL)
		case j.Conclusion == "success":
			passed = true
		case j.Conclusion == "cancelled":
			cancelled = append(cancelled, j)
		default:
			return fmt.Errorf("%s push CI job %q at %s concluded %q: %s", m.workflow, j.Name, m.sha, j.Conclusion, j.URL)
		}
	}
	if !passed {
		return fmt.Errorf("%s push CI at %s concluded %q without a successful job: %s", m.workflow, m.sha, run.Conclusion, run.URL)
	}
	for _, j := range cancelled {
		_, _ = fmt.Fprintf(m.progress, "Accepting cancelled %s job %q: %s\n", m.workflow, j.Name, j.URL)
	}
	return nil
}

func (m *publisher) lookup(ctx context.Context) (*releaseState, error) {
	r := m.repo
	found, err := r.lookupVersion(ctx, m.version)
	if err != nil {
		return nil, err
	}
	state := &releaseState{tagSHA: found.OID}
	switch found.Kind {
	case "Tag":
		state.tagSHA, err = r.commitSHA(ctx, "refs/tags/"+m.version)
		if err != nil {
			return nil, fmt.Errorf("resolve annotated tag %s: %w", m.version, err)
		}
		if !fullSHA.MatchString(state.tagSHA) {
			return nil, fmt.Errorf("unresolved annotated tag %s", m.version)
		}
	case "Commit":
		if !fullSHA.MatchString(found.OID) {
			return nil, fmt.Errorf("unresolved tag %s", m.version)
		}
	case "":
	default:
		return nil, fmt.Errorf("tag %s points to %s", m.version, found.Kind)
	}
	if found.ID != 0 {
		var release githubRelease
		if err := r.gh.getJSON(ctx, r.api()+"/releases/"+strconv.FormatInt(found.ID, 10), &release); err != nil {
			return nil, err
		}
		if release.URL == "" || release.UploadURL == "" || release.Assets == nil {
			return nil, errors.New("incomplete GitHub release response")
		}
		state.release = &release
	}
	if err := state.check(m); err != nil {
		return nil, err
	}
	return state, nil
}

type ciRunList struct {
	Runs []ciRun `json:"workflow_runs"`
}

type ciRun struct {
	ID         int64  `json:"id"`
	Event      string `json:"event"`
	HeadBranch string `json:"head_branch"`
	HeadSHA    string `json:"head_sha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	URL        string `json:"html_url"`
}

type ciJobList struct {
	TotalCount int     `json:"total_count"`
	Jobs       []ciJob `json:"jobs"`
}

type ciJob struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	URL        string `json:"html_url"`
}

type releaseLookup struct {
	ID   int64
	Kind string
	OID  string
}

type githubRelease struct {
	ID         int64         `json:"id"`
	Target     string        `json:"target_commitish"`
	Body       string        `json:"body"`
	Prerelease bool          `json:"prerelease"`
	Draft      bool          `json:"draft"`
	Assets     []githubAsset `json:"assets"`
	URL        string        `json:"html_url"`
	UploadURL  string        `json:"upload_url"`
}

// releaseTag is the part of a listed release that selects published tags.
type releaseTag struct {
	Tag   string `json:"tag_name"`
	Draft bool   `json:"draft"`
}

type githubCommit struct {
	SHA string `json:"sha"`
}

type githubComparison struct {
	Status string `json:"status"`
}

type githubTag struct {
	Name string `json:"name"`
}

type workflowDispatch struct {
	Ref    string            `json:"ref"`
	Inputs map[string]string `json:"inputs"`
}

type workflowRunRef struct {
	URL string `json:"html_url"`
}

// lookupQuery is the GraphQL answer for a version's release and tag.
type lookupQuery struct {
	Repository *lookupRepository `json:"repository"`
}

type lookupRepository struct {
	Release *lookupRelease `json:"release"`
	Ref     *lookupRef     `json:"ref"`
}

type lookupRelease struct {
	DatabaseID int64 `json:"databaseId"`
}

type lookupRef struct {
	Target lookupTarget `json:"target"`
}

type lookupTarget struct {
	Typename string `json:"__typename"`
	OID      string `json:"oid"`
}

type releaseState struct {
	tagSHA  string
	release *githubRelease
	missing []string
}

func (s *releaseState) check(c *publisher) error {
	if s.tagSHA != "" && s.tagSHA != c.releaseSHA {
		return fmt.Errorf("tag %s points to %s, expected %s", c.version, s.tagSHA, c.releaseSHA)
	}
	r := s.release
	switch {
	case r == nil && s.tagSHA != "":
		return fmt.Errorf("tag %s already exists without a release", c.version)
	case r == nil:
		return nil
	case r.Draft && r.Target != c.releaseSHA:
		return fmt.Errorf("draft %s targets %q, expected %s", c.version, r.Target, c.releaseSHA)
	case r.Draft && s.tagSHA != "":
		return fmt.Errorf("draft %s already has a tag", c.version)
	case !r.Draft && s.tagSHA == "":
		return fmt.Errorf("published release %s is missing its tag", c.version)
	case r.Prerelease != (semver.Prerelease(c.version) != ""):
		return fmt.Errorf("release %s has a conflicting prerelease setting", c.version)
	case strings.ReplaceAll(r.Body, "\r\n", "\n") != strings.ReplaceAll(string(c.body), "\r\n", "\n"):
		return fmt.Errorf("release %s has different public notes", c.version)
	case c.assets != nil:
		missing, err := c.assets.missing(r.Assets)
		if err != nil {
			return err
		}
		if len(missing) != 0 && !r.Draft {
			return fmt.Errorf("published release is missing assets: %s", strings.Join(missing, ", "))
		}
		s.missing = missing
		return nil
	case len(r.Assets) != 0:
		return fmt.Errorf("release %s has uploaded assets", c.version)
	default:
		return nil
	}
}
