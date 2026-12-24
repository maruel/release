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
	pushCI

	assets   *assetBundle
	progress io.Writer // Receives the CI runs being waited for and the cancelled jobs accepted.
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
		run, err := m.findRun(pollCtx)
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
			switch {
			case run.Status == statusCompleted:
				if run.Conclusion == conclusionSuccess {
					return nil
				}
				if !m.allowCancelled {
					return fmt.Errorf("%s push CI at %s concluded %q: %s", workflow, m.sha, run.Conclusion, run.URL)
				}
				cancelled, err := m.cancelledJobs(ctx, run)
				if err != nil {
					return err
				}
				for _, j := range cancelled {
					_, _ = fmt.Fprintf(m.progress, "Accepting cancelled %s job %q: %s\n", workflow, j.Name, j.URL)
				}
				return nil
			case run.inProgress():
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

// maxRunPages caps the pages of 100 runs that [pushCI.findRun] reads per
// query. [publisher.requireCI] polls every 10s for up to an hour: a run found on the last page
// costs 720 requests in that hour, within the 1,000 requests per hour per
// repository that GitHub grants GITHUB_TOKEN.
const maxRunPages = 2

// maxJobPages caps the pages of 100 jobs that [pushCI.cancelledJobs] reads.
// A job matrix generates at most 256 jobs per workflow run, so 300 jobs leave
// room for the jobs outside it.
const maxJobPages = 3

// pushCI is a candidate's push CI workflow on the release branch.
type pushCI struct {
	*candidate

	repo     *repository
	workflow string // Push CI workflow filename.
}

// findRun returns the newest push run of workflow for the candidate on the release branch, or [errNoCIRun].
//
// GitHub serves filtered run listings from an index that can lag by many
// minutes: on 2026-12-02 a completed push run stayed missing from every
// event, branch, head_sha, or created filter for over ten minutes while the
// unfiltered listing returned it. Scan the unfiltered recent runs first, then
// fall back to the filtered query for a commit older than those pages. Each
// query stops at the first match or after [maxRunPages] pages.
func (p *pushCI) findRun(ctx context.Context) (*ciRun, error) {
	r := p.repo
	path := r.api() + "/actions/workflows/" + url.PathEscape(p.workflow) + "/runs?"
	for _, query := range []string{
		"per_page=100",
		"event=push&branch=" + url.QueryEscape(r.releaseBranch) + "&head_sha=" + p.sha + "&per_page=100",
	} {
		for list, err := range r.gh.pages[ciRunList](ctx, path+query, maxRunPages) {
			if errors.Is(err, errPageLimit) {
				break
			}
			if err != nil {
				return nil, err
			}
			// GitHub lists the newest run first.
			for i := range list.Runs {
				if run := &list.Runs[i]; run.Event == "push" && run.HeadBranch == r.releaseBranch && run.HeadSHA == p.sha {
					return run, nil
				}
			}
		}
	}
	return nil, errNoCIRun
}

// cancelledJobs returns the cancelled jobs of a completed unsuccessful run
// whose latest attempt has at least one successful job and every other job
// cancelled. It returns a [*failedCIError] when a job failed or none
// succeeded, and another error when the jobs cannot be classified.
func (p *pushCI) cancelledJobs(ctx context.Context, run *ciRun) ([]ciJob, error) {
	var passed bool
	var cancelled []ciJob
	path := p.repo.api() + "/actions/runs/" + strconv.FormatInt(run.ID, 10) + "/jobs?per_page=100"
	for list, err := range p.repo.gh.pages[ciJobList](ctx, path, maxJobPages) {
		if errors.Is(err, errPageLimit) {
			return nil, fmt.Errorf("%s push CI at %s has more than %d jobs: %s", p.workflow, p.sha, 100*maxJobPages, run.URL)
		}
		if err != nil {
			return nil, fmt.Errorf("list %s push CI jobs at %s: %w", p.workflow, p.sha, err)
		}
		for _, j := range list.Jobs {
			switch {
			case j.Status != statusCompleted:
				return nil, fmt.Errorf("%s push CI job %q at %s is %s: %s", p.workflow, j.Name, p.sha, j.Status, j.URL)
			case j.Conclusion == conclusionSuccess:
				passed = true
			case j.Conclusion == conclusionCancelled:
				cancelled = append(cancelled, j)
			default:
				return nil, &failedCIError{fmt.Errorf("%s push CI job %q at %s concluded %q: %s", p.workflow, j.Name, p.sha, j.Conclusion, j.URL)}
			}
		}
	}
	if !passed {
		return nil, &failedCIError{fmt.Errorf("%s push CI at %s concluded %q without a successful job: %s", p.workflow, p.sha, run.Conclusion, run.URL)}
	}
	return cancelled, nil
}

// preview writes the Push CI line of a preview with the current state of the
// candidate's run, without waiting for it, and the cancelled jobs when only
// they failed. It reports whether [repository.start] needs --allow-cancelled. A lookup
// failure is written as the reason the state is unknown.
func (p *pushCI) preview(ctx context.Context, b *strings.Builder) bool {
	fmt.Fprintf(b, "Push CI     %s ", p.workflow)
	run, err := p.findRun(ctx)
	switch {
	case errors.Is(err, errNoCIRun):
		fmt.Fprintf(b, "missing: no push run on %s\n", p.repo.releaseBranch)
	case err != nil:
		fmt.Fprintf(b, "unknown: %v\n", err)
	case run.inProgress():
		fmt.Fprintf(b, "in progress: %s\n", run.URL)
	case run.Status != statusCompleted:
		fmt.Fprintf(b, "unknown: unexpected status %q: %s\n", run.Status, run.URL)
	case run.Conclusion == conclusionSuccess:
		fmt.Fprintf(b, "succeeded: %s\n", run.URL)
	default:
		cancelled, err := p.cancelledJobs(ctx, run)
		if _, failed := errors.AsType[*failedCIError](err); failed {
			fmt.Fprintf(b, "failed: %s\n", run.URL)
		} else if err != nil {
			fmt.Fprintf(b, "unknown: %v\n", err)
		} else {
			fmt.Fprintf(b, "failed only through cancelled jobs: %s\n", run.URL)
			for _, j := range cancelled {
				fmt.Fprintf(b, "  %s\n", j.Name)
			}
			return true
		}
	}
	return false
}

// failedCIError reports a push CI run that has a failed job or no
// successful one.
type failedCIError struct {
	error
}

type ciRunList struct {
	Runs []ciRun `json:"workflow_runs"`
}

type ciRun struct {
	ID         int64        `json:"id"`
	Event      string       `json:"event"`
	HeadBranch string       `json:"head_branch"`
	HeadSHA    string       `json:"head_sha"`
	Status     ciStatus     `json:"status"`
	Conclusion ciConclusion `json:"conclusion"`
	URL        string       `json:"html_url"`
}

// inProgress reports whether the run has yet to complete.
func (r *ciRun) inProgress() bool {
	return slices.Contains([]ciStatus{statusInProgress, statusPending, statusQueued, statusRequested, statusWaiting}, r.Status)
}

type ciJobList struct {
	Jobs []ciJob `json:"jobs"`
}

type ciJob struct {
	Name       string       `json:"name"`
	Status     ciStatus     `json:"status"`
	Conclusion ciConclusion `json:"conclusion"`
	URL        string       `json:"html_url"`
}

// ciStatus is the status of a GitHub Actions workflow run or job.
type ciStatus string

const (
	statusCompleted  ciStatus = "completed"
	statusInProgress ciStatus = "in_progress"
	statusPending    ciStatus = "pending"
	statusQueued     ciStatus = "queued"
	statusRequested  ciStatus = "requested"
	statusWaiting    ciStatus = "waiting"
)

// ciConclusion is the conclusion of a completed GitHub Actions workflow run or
// job.
type ciConclusion string

const (
	conclusionCancelled ciConclusion = "cancelled"
	conclusionSuccess   ciConclusion = "success"
)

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

type releasesQuery struct {
	Repository *releasesRepository `json:"repository"`
}

type releasesRepository struct {
	Releases releaseConnection `json:"releases"`
}

type releaseConnection struct {
	PageInfo graphqlPageInfo `json:"pageInfo"`
	Nodes    []releaseNode   `json:"nodes"`
}

type graphqlPageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

type releaseNode struct {
	TagName string `json:"tagName"`
	IsDraft bool   `json:"isDraft"`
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
