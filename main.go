// Command release previews GitHub releases and dispatches their publication at a selected commit.
package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"
)

const usage = "usage: release check\n       release preview [vX.Y.Z] [--branch BRANCH] [--commit FULL_SHA]\n       release start vX.Y.Z [--branch BRANCH] [--commit FULL_SHA]\n       release prepare vX.Y.Z [--branch BRANCH] --commit FULL_SHA --require-ci WORKFLOW\n       release publish-module vX.Y.Z [--branch BRANCH] --commit FULL_SHA --require-ci WORKFLOW\n       release publish-assets vX.Y.Z [--branch BRANCH] --commit FULL_SHA --release-commit RELEASE_SHA --require-ci WORKFLOW --assets DIR\n       release check-ci vX.Y.Z [--branch BRANCH] --commit FULL_SHA --require-ci WORKFLOW"

// fullSHA matches a full SHA-1 or SHA-256 object name.
var fullSHA = regexp.MustCompile("^(?:[0-9a-fA-F]{40}|[0-9a-fA-F]{64})$")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "release:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	action := args[0]
	commands := []string{"check", "preview", "start", "publish-module", "publish-assets", "check-ci", "prepare"}
	if slices.Equal(args, []string{"--help"}) || (slices.Contains(commands, action) && slices.Equal(args[1:], []string{"--help"})) {
		_, err := fmt.Fprintln(out, usage)
		return err
	}
	if action == "check" {
		if len(args) != 1 {
			return errors.New("usage: release check")
		}
		return checkNotes()
	}
	if len(args) < 1 || !slices.Contains(commands, action) {
		return errors.New(usage)
	}
	// Only the preview may omit the version; the start command pins what the
	// preview proposed.
	omitted := action == "preview" && (len(args) == 1 || (len(args) >= 2 && strings.HasPrefix(args[1], "-")))
	if !omitted && len(args) < 2 {
		return errors.New(usage)
	}
	version, rest := "", args[1:]
	if !omitted {
		version, rest = args[1], args[2:]
		if version == "" || semver.Canonical(version) != version {
			return fmt.Errorf("expected a full semantic version such as v1.2.3 or v1.2.3-rc.1, got %q", version)
		}
	}
	flags := flag.NewFlagSet(action, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var commit, workflow, dir, built, selected string
	flags.Func("branch", "published branch containing the reviewed fix", func(s string) error {
		name, err := output(ctx, "git", "check-ref-format", "--branch", s)
		if err != nil || strings.TrimSuffix(string(name), "\n") != s {
			return fmt.Errorf("expected a literal short Git branch name, got %q", s)
		}
		selected = s
		return nil
	})
	flags.Func("commit", "reviewed branch tip", func(s string) error {
		if !fullSHA.MatchString(s) {
			return errors.New("expected a full 40- or 64-digit hexadecimal SHA")
		}
		commit = strings.ToLower(s)
		return nil
	})
	publishing := action == "publish-module" || action == "publish-assets"
	needsCI := publishing || action == "prepare" || action == "check-ci"
	if needsCI {
		flags.StringVar(&workflow, "require-ci", "", "push workflow filename")
	}
	if action == "publish-assets" {
		flags.StringVar(&built, "release-commit", "", "SHA used to build the archives")
		flags.StringVar(&dir, "assets", "", "staged downloads directory")
	}
	if err := flags.Parse(rest); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New(usage)
	}
	if action == "publish-assets" && (dir == "" || !fullSHA.MatchString(built)) {
		return fmt.Errorf("publish-assets requires --release-commit from prepare and --assets: %s", usage)
	}
	if needsCI && commit == "" {
		return fmt.Errorf("%s requires --commit with a full 40- or 64-digit hexadecimal SHA", action)
	}
	if needsCI && workflow == "" {
		return fmt.Errorf("%s requires --require-ci with a workflow filename", action)
	}
	origin, err := output(ctx, "git", "remote", "get-url", "origin")
	if err != nil {
		return fmt.Errorf("locate the checkout's origin: %w", err)
	}
	data, err := output(ctx, "gh", "repo", "view", "--json", "url,defaultBranchRef,latestRelease", "--", strings.TrimSpace(string(origin)))
	if err != nil {
		return err
	}
	var repo repository
	if err := json.Unmarshal(data, &repo); err != nil {
		return fmt.Errorf("read repository metadata: %w", err)
	}
	u, err := url.ParseRequestURI(repo.URL)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("invalid repository URL %q", repo.URL)
	}
	owner, name, ok := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return fmt.Errorf("invalid GitHub repository path %q", u.Path)
	}
	repo.repositoryID = repositoryID{host: u.Hostname(), owner: owner, name: name}
	repo.releaseBranch = repo.DefaultBranchRef.Name
	if selected != "" {
		repo.releaseBranch = selected
	}
	if !publishing {
		tip, err := repo.branchTip(ctx)
		if err != nil {
			return err
		}
		if commit != "" && commit != tip {
			return fmt.Errorf("selected commit %s is not the tip of %s (%s); preview again", commit, repo.releaseBranch, tip)
		}
		commit = tip
	}
	if (action == "preview" || action == "start") && version != "" {
		if err := repo.checkVersionFree(ctx, version); err != nil {
			return err
		}
	}
	c, err := repo.candidate(ctx, version, commit)
	if err != nil {
		return err
	}
	if version == "" {
		if version, err = repo.nextVersion(ctx, c.breaking); err != nil {
			return err
		}
		c.version = version
		if err := repo.checkVersionFree(ctx, version); err != nil {
			return err
		}
	}
	if action == "preview" || publishing || repo.LatestRelease != nil || repo.releaseBranch != repo.DefaultBranchRef.Name {
		if err := repo.checkReleaseHistory(ctx, c); err != nil {
			return err
		}
	}
	if !publishing && c.branchErr != nil {
		return c.branchErr
	}
	switch action {
	case "start":
		return repo.start(ctx, out, c)
	case "publish-module", "publish-assets", "check-ci", "prepare":
		p := publisher{repo: &repo, candidate: c}
		if !publishing {
			if err := p.requireCI(ctx, workflow); err != nil || action == "check-ci" {
				return err
			}
		}
		releaseSHA, err := gitRepository(repo.URL).releaseCommit(ctx, c)
		if err != nil {
			return err
		}
		c.releaseSHA = releaseSHA
		if action == "prepare" {
			_, err := fmt.Fprintln(out, releaseSHA)
			return err
		}
		if built != "" && !strings.EqualFold(built, releaseSHA) {
			return fmt.Errorf("archives built for %s, expected release commit %s", built, releaseSHA)
		}
		if dir != "" {
			p.assets, err = loadAssets(dir)
			if err != nil {
				return fmt.Errorf("read assets: %w", err)
			}
		}
		return p.publish(ctx, out, workflow)
	default:
		return repo.preview(ctx, out, c)
	}
}

type moduleTools struct {
	Tool []modfile.Tool `json:"Tool"`
}

type releaseInfo struct {
	TagName string `json:"tagName"`
}

type branch struct {
	Name string `json:"name"`
}

type candidate struct {
	releaseNotes

	previousTag string // Highest lower published version in the reviewed history.
	branchErr   error  // Blocks a fresh cleanup push; an already pushed cleanup can be resumed.
	version     string
	sha         string // Reviewed parent, source of notes and push CI.
	releaseSHA  string // Notes-only child used for the build and public tag.
}

type repository struct {
	repositoryID `json:"-"` // Derived from the origin URL, not from gh.

	URL              string       `json:"url"`
	DefaultBranchRef branch       `json:"defaultBranchRef"`
	LatestRelease    *releaseInfo `json:"latestRelease"`

	releaseBranch string
}

func (r *repository) isBackport(version string) bool {
	return r.LatestRelease != nil && semver.Compare(version, r.LatestRelease.TagName) < 0
}

func (r *repository) branchTip(ctx context.Context) (string, error) {
	ref := r.releaseBranch
	if ref == "" {
		return "", errors.New("the remote repository has no default branch")
	}
	data, err := output(ctx, "gh", "api", "--hostname", r.host, r.api()+"/commits/"+url.PathEscape("refs/heads/"+ref), "--jq", ".sha")
	if err != nil {
		return "", fmt.Errorf("resolve published commit %s: %w", ref, err)
	}
	sha := strings.TrimSpace(string(data))
	if !fullSHA.MatchString(sha) {
		return "", fmt.Errorf("unexpected commit %q for %s", sha, ref)
	}
	return sha, nil
}

func (r *repository) lookupVersion(ctx context.Context, version string) (*releaseLookup, error) {
	// Like gh release view, use GraphQL to include drafts with a pending tag.
	// https://github.com/cli/cli/issues/6599
	const query = `query($owner: String!, $name: String!, $version: String!, $ref: String!) {
	  repository(owner: $owner, name: $name) {
	    release(tagName: $version) { databaseId }
	    ref(qualifiedName: $ref) { target { __typename oid } }
	  }
	}`
	data, err := output(ctx, "gh", "api", "graphql", "--hostname", r.host,
		"-f", "query="+query, "-f", "owner="+r.owner, "-f", "name="+r.name,
		"-f", "version="+version, "-f", "ref=refs/tags/"+version,
		"--jq", `.data.repository // error("repository unavailable") | {id: .release.databaseId, kind: .ref.target.__typename, oid: .ref.target.oid}`)
	if err != nil {
		return nil, fmt.Errorf("look up release and tag %s: %w", version, err)
	}
	var found releaseLookup
	if err := json.Unmarshal(data, &found); err != nil {
		return nil, err
	}
	return &found, nil
}

func (r *repository) checkVersionFree(ctx context.Context, version string) error {
	found, err := r.lookupVersion(ctx, version)
	if err != nil {
		return err
	}
	if found.ID != 0 || found.Kind != "" {
		return fmt.Errorf("%s already has a tag or release on %s; choose an unused version", version, r.URL)
	}
	return nil
}

// nextVersion proposes the next release after the highest published stable
// tag: a breaking release moves to the next minor on a v0 baseline and to the
// next major above it; any other release takes the next patch. Prerelease and
// non-semver tags do not move the baseline.
func (r *repository) nextVersion(ctx context.Context, breaking bool) (string, error) {
	data, err := output(ctx, "gh", "api", "--hostname", r.host, "--paginate",
		r.api()+"/tags?per_page=100", "--jq", ".[].name")
	if err != nil {
		return "", fmt.Errorf("list git tags: %w", err)
	}
	highest := ""
	for tag := range strings.FieldsSeq(string(data)) {
		if semver.Canonical(tag) == tag && semver.Prerelease(tag) == "" && semver.Compare(tag, highest) > 0 {
			highest = tag
		}
	}
	if highest == "" {
		return "", fmt.Errorf("no published stable semver tag on %s; pass the version explicitly", r.URL)
	}
	var nums [3]int
	parts := strings.Split(strings.TrimPrefix(highest, "v"), ".")
	for i := range nums {
		if nums[i], err = strconv.Atoi(parts[i]); err != nil {
			return "", fmt.Errorf("unexpected tag %q: %w", highest, err)
		}
	}
	switch {
	case breaking && nums[0] == 0:
		nums[1]++
		nums[2] = 0
	case breaking:
		nums[0]++
		nums[1], nums[2] = 0, 0
	default:
		nums[2]++
	}
	return fmt.Sprintf("v%d.%d.%d", nums[0], nums[1], nums[2]), nil
}

func (r *repository) candidate(ctx context.Context, version, sha string) (*candidate, error) {
	data, err := output(ctx, "gh", "api", "--hostname", r.host, "-H", "Accept: application/vnd.github.raw+json", r.api()+"/contents/"+notesFile+"?ref="+sha)
	if err != nil {
		return nil, fmt.Errorf("read %s at %s: %w", notesFile, sha, err)
	}
	notes, err := parseNotes(data)
	if err != nil {
		return nil, fmt.Errorf("commit %s: %w", sha, err)
	}

	if len(notes.body) == 0 {
		return nil, fmt.Errorf("commit %s: %s:1: add public release notes below the pending title", sha, notesFile)
	}
	return &candidate{version: version, sha: sha, releaseNotes: notes}, nil
}

// checkReleaseHistory validates the proposed version and selects the changelog base.
// Later releases on top of the cleanup commit cannot become the base on a retry.
func (r *repository) checkReleaseHistory(ctx context.Context, c *candidate) error {
	data, err := output(ctx, "gh", "api", "--hostname", r.host, "--paginate",
		r.api()+"/releases?per_page=100", "--jq", ".[] | select(.draft == false) | .tag_name")
	if err != nil {
		return fmt.Errorf("list published releases: %w", err)
	}
	tags := strings.Fields(string(data))
	semver.Sort(tags)
	backport := r.isBackport(c.version)
	sideBranch := r.releaseBranch != r.DefaultBranchRef.Name
	if backport && !sideBranch {
		c.branchErr = fmt.Errorf("%s is older than the latest stable release %s; select the branch containing the backport with --branch", c.version, r.LatestRelease.TagName)
	}
	// Select the required ancestor separately from the changelog base, which
	// may be a prerelease. Newer releases must include the current stable
	// version; a backport follows the latest stable patch on its own line.
	requiredBase := ""
	if r.LatestRelease != nil && (sideBranch || !backport) && semver.Canonical(r.LatestRelease.TagName) == r.LatestRelease.TagName {
		requiredBase = r.LatestRelease.TagName
		if backport {
			line := semver.MajorMinor(c.version)
			requiredBase = ""
			for _, tag := range slices.Backward(tags) {
				if tag != c.version && semver.Canonical(tag) == tag && semver.MajorMinor(tag) == line && semver.Prerelease(tag) == "" {
					requiredBase = tag
					break
				}
			}
			if requiredBase == "" {
				c.branchErr = fmt.Errorf("no published stable release on the %s line to patch", line)
			} else if semver.Compare(requiredBase, c.version) > 0 {
				c.branchErr = fmt.Errorf("%s already has a newer patch %s", line, requiredBase)
			}
		}
	}
	baseIncluded := false
	for _, tag := range slices.Backward(tags) {
		if semver.Canonical(tag) != tag || tag == c.version {
			continue
		}
		newer := semver.Compare(tag, c.version) > 0
		if (newer && !sideBranch) || (c.previousTag != "" && tag != requiredBase) {
			continue
		}
		included, err := r.containsTag(ctx, c.sha, tag)
		if err != nil {
			return err
		}
		if included {
			if tag == requiredBase {
				baseIncluded = true
			}
			if newer {
				c.branchErr = fmt.Errorf("branch %s already contains %s, newer than requested %s", r.releaseBranch, tag, c.version)
			} else if c.previousTag == "" {
				c.previousTag = tag
				c.body = fmt.Appendf(nil, "%s\n\n[Full Changelog](%s/compare/%s...%s)", c.body, r.URL, tag, c.version)
			}
		}
	}
	if requiredBase != "" && requiredBase != c.version && !baseIncluded && c.branchErr == nil {
		c.branchErr = fmt.Errorf("branch %s must include %s to release %s", r.releaseBranch, requiredBase, c.version)
	}
	return nil
}

func (r *repository) containsTag(ctx context.Context, sha, tag string) (bool, error) {
	data, err := output(ctx, "gh", "api", "--hostname", r.host,
		r.api()+"/compare/"+tag+"..."+sha+"?per_page=1", "--jq", ".status")
	if err != nil {
		return false, fmt.Errorf("compare %s to reviewed commit %s: %w", tag, sha, err)
	}
	switch status := strings.TrimSpace(string(data)); status {
	case "ahead", "identical":
		return true, nil
	case "behind", "diverged":
		return false, nil
	default:
		return false, fmt.Errorf("unexpected comparison status for %s and %s: %q", tag, sha, status)
	}
}

func (r *repository) preview(ctx context.Context, out io.Writer, c *candidate) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Release     %s %s\nCommit      %s\n", r.URL, c.version, c.sha)
	tag := ""
	baseline := "GitHub latest stable release"
	if r.releaseBranch != r.DefaultBranchRef.Name {
		fmt.Fprintf(&b, "Branch      %s\n", r.releaseBranch)
		tag = c.previousTag
		baseline = "previous release on this branch"
	} else if r.LatestRelease != nil {
		tag = r.LatestRelease.TagName
	}
	if tag == "" {
		b.WriteString("Previous    no published stable release\nDownloads   unknown (no stable release baseline)\n")
	} else {
		data, err := output(ctx, "gh", "release", "view", "--repo", r.URL, "--json", "assets", "--jq", "[.assets[].name]", "--", tag)
		if err != nil {
			return fmt.Errorf("read assets for %s: %w", tag, err)
		}
		var assets []string
		if err := json.Unmarshal(data, &assets); err != nil {
			return fmt.Errorf("read asset names: %w", err)
		}
		fmt.Fprintf(&b, "Previous    %s (%s)\nCompare     %s/compare/%s...%s\n", tag, baseline, r.URL, url.PathEscape(tag), c.sha)
		if len(assets) != 0 {
			fmt.Fprintf(&b, "\nExpected downloads (estimated from %s)\n", tag)
		}
		slices.Sort(assets)
		for _, name := range assets {
			// The products with versioned archives use project_X.Y.Z_os_arch.
			name = strings.Replace(name, "_"+strings.TrimPrefix(tag, "v")+"_", "_"+strings.TrimPrefix(c.version, "v")+"_", 1)
			fmt.Fprintf(&b, "  %s\n", name)
		}
	}
	fmt.Fprintf(&b, "\nGitHub release body\n\n%s\n", c.body)
	if len(c.docs) != 0 {
		fmt.Fprintf(&b, "\nQueued documentation updates\n\n%s\n", c.docs)
	}
	command := "release"
	// go mod edit -json reads the caller's module even from a subdirectory.
	// A standalone installation also works outside a module or without Go.
	data, err := exec.CommandContext(ctx, "go", "mod", "edit", "-json").Output()
	var local moduleTools
	if err == nil && json.Unmarshal(data, &local) == nil {
		for _, tool := range local.Tool {
			if tool.Path == "github.com/maruel/release" {
				command = "go tool release"
				break
			}
		}
	}
	fmt.Fprintf(&b, "\nStart command\n  %s start %s --commit %s", command, c.version, c.sha)
	if r.releaseBranch != r.DefaultBranchRef.Name {
		fmt.Fprintf(&b, " --branch '%s'", strings.ReplaceAll(r.releaseBranch, "'", "'\\''"))
	}
	b.WriteByte('\n')
	_, err = io.WriteString(out, b.String())
	return err
}

func (r *repository) start(ctx context.Context, out io.Writer, c *candidate) error {
	const workflow = "release-start.yml"
	args := []string{"api", "--hostname", r.host, "--method", "POST",
		"-H", "X-GitHub-Api-Version: 2026-03-10", r.api() + "/actions/workflows/" + workflow + "/dispatches",
		"-f", "ref=" + r.DefaultBranchRef.Name, "-f", "inputs[version]=" + c.version, "-f", "inputs[commit]=" + c.sha}
	if r.releaseBranch != r.DefaultBranchRef.Name {
		args = append(args, "-f", "inputs[branch]="+r.releaseBranch)
	}
	data, err := output(ctx, "gh", append(args, "--jq", ".html_url // empty")...)
	if err != nil {
		return fmt.Errorf("dispatch %s: %w; check %s/actions before retrying", workflow, err, r.URL)
	}
	runURL := strings.TrimSpace(string(data))
	if runURL == "" {
		return fmt.Errorf("GitHub returned no workflow run URL; check %s/actions before retrying", r.URL)
	}
	_, err = fmt.Fprintln(out, runURL)
	return err
}

type repositoryID struct {
	host  string
	owner string
	name  string
}

func (id *repositoryID) api() string {
	return "repos/" + url.PathEscape(id.owner) + "/" + url.PathEscape(id.name)
}

const maxReadSize = 4 << 20

// output bounds memory for API responses, including a mistakenly oversized notes file.
func output(ctx context.Context, program string, args ...string) ([]byte, error) {
	return commandOutput(ctx, nil, program, args...)
}

func commandOutput(ctx context.Context, stdin io.Reader, program string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...) // #nosec G702 -- Callers select git or gh by literal name and pass values as separate arguments.
	if program == "git" {
		cmd.Env = gitEnvironment()
	}
	cmd.Stdin = stdin
	cmd.Stderr = os.Stderr
	r, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(r, maxReadSize+1))
	if len(data) > maxReadSize {
		err = fmt.Errorf("%s output exceeds %d bytes", program, maxReadSize)
	}
	if err != nil {
		cancel()
	}
	if err = errors.Join(err, cmd.Wait()); err != nil {
		return nil, fmt.Errorf("%s: %w", program, err)
	}
	return data, nil
}
