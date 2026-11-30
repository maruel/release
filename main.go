// Command release previews GitHub releases and dispatches their publication at a selected commit.
package main

import (
	"context"
	"encoding/json"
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
	"strings"
	"syscall"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"
)

const usage = "usage: release check\n       release preview vX.Y.Z [--commit FULL_SHA]\n       release start vX.Y.Z [--commit FULL_SHA]\n       release prepare vX.Y.Z --commit FULL_SHA --require-ci WORKFLOW\n       release publish-module vX.Y.Z --commit FULL_SHA --require-ci WORKFLOW\n       release publish-assets vX.Y.Z --commit FULL_SHA --release-commit RELEASE_SHA --require-ci WORKFLOW --assets DIR\n       release check-ci vX.Y.Z --commit FULL_SHA --require-ci WORKFLOW"

var fullSHA = regexp.MustCompile("^[0-9a-fA-F]{40}$")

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
	if len(args) < 2 || !slices.Contains(commands, action) {
		return errors.New(usage)
	}
	version := args[1]
	if version == "" || semver.Canonical(version) != version {
		return fmt.Errorf("expected a full semantic version such as v1.2.3 or v1.2.3-rc.1, got %q", version)
	}
	flags := flag.NewFlagSet(action, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var commit, workflow, dir, built string
	flags.Func("commit", "reviewed default-branch commit", func(s string) error {
		if !fullSHA.MatchString(s) {
			return errors.New("expected a full 40-digit hexadecimal SHA")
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
	if err := flags.Parse(args[2:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New(usage)
	}
	if action == "publish-assets" && (dir == "" || !fullSHA.MatchString(built)) {
		return fmt.Errorf("publish-assets requires --release-commit from prepare and --assets: %s", usage)
	}
	if needsCI && commit == "" {
		return fmt.Errorf("%s requires --commit with a full 40-digit hexadecimal SHA", action)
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
	if !publishing {
		tip, err := repo.defaultTip(ctx)
		if err != nil {
			return err
		}
		if commit != "" && commit != tip {
			return fmt.Errorf("selected commit %s is not the default branch tip %s; preview again", commit, tip)
		}
		commit = tip
	}
	if action == "preview" || action == "start" {
		found, err := repo.lookupVersion(ctx, version)
		if err != nil {
			return err
		}
		if found.ID != 0 || found.Kind != "" {
			return fmt.Errorf("%s already has a tag or release on %s; choose an unused version", version, repo.URL)
		}
	}
	c, err := repo.candidate(ctx, version, commit)
	if err != nil {
		return err
	}
	if action == "preview" || publishing {
		if err := repo.appendChangelog(ctx, c); err != nil {
			return err
		}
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

	version    string
	sha        string // Reviewed parent, source of notes and push CI.
	releaseSHA string // Notes-only child used for the build and public tag.
}

type repository struct {
	repositoryID

	URL              string       `json:"url"`
	DefaultBranchRef branch       `json:"defaultBranchRef"`
	LatestRelease    *releaseInfo `json:"latestRelease"`
}

func (r *repository) defaultTip(ctx context.Context) (string, error) {
	ref := r.DefaultBranchRef.Name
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

// appendChangelog compares published versions on the reviewed parent's history.
// Later releases on top of the cleanup commit cannot become the base on a retry.
func (r *repository) appendChangelog(ctx context.Context, c *candidate) error {
	data, err := output(ctx, "gh", "api", "--hostname", r.host, "--paginate",
		r.api()+"/releases?per_page=100", "--jq", ".[] | select(.draft == false) | .tag_name")
	if err != nil {
		return fmt.Errorf("list published releases: %w", err)
	}
	tags := strings.Fields(string(data))
	semver.Sort(tags)
	for _, tag := range slices.Backward(tags) {
		if semver.Canonical(tag) != tag || semver.Compare(tag, c.version) >= 0 {
			continue
		}
		base := tag + "..."
		data, err := output(ctx, "gh", "api", "--hostname", r.host,
			r.api()+"/compare/"+base+c.sha+"?per_page=1", "--jq", ".status")
		if err != nil {
			return fmt.Errorf("compare %s to reviewed commit %s: %w", tag, c.sha, err)
		}
		switch status := strings.TrimSpace(string(data)); status {
		case "ahead", "identical":
			c.body = fmt.Appendf(nil, "%s\n\n[Full Changelog](%s/compare/%s%s)", c.body, r.URL, base, c.version)
			return nil
		case "behind", "diverged":
			continue
		default:
			return fmt.Errorf("unexpected comparison status for %s and %s: %q", tag, c.sha, status)
		}
	}
	return nil
}

func (r *repository) preview(ctx context.Context, out io.Writer, c *candidate) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Release     %s %s\nCommit      %s\n", r.URL, c.version, c.sha)
	if r.LatestRelease == nil {
		b.WriteString("Previous    no published stable release\nDownloads   unknown (no stable release baseline)\n")
	} else {
		tag := r.LatestRelease.TagName
		data, err := output(ctx, "gh", "release", "view", "--repo", r.URL, "--json", "assets", "--jq", "[.assets[].name]", "--", tag)
		if err != nil {
			return fmt.Errorf("read assets for %s: %w", tag, err)
		}
		var assets []string
		if err := json.Unmarshal(data, &assets); err != nil {
			return fmt.Errorf("read asset names: %w", err)
		}
		fmt.Fprintf(&b, "Previous    %s (GitHub latest stable release)\nCompare     %s/compare/%s...%s\n", tag, r.URL, url.PathEscape(tag), c.sha)
		fmt.Fprintf(&b, "\nExpected downloads (estimated from %s)\n", tag)
		if len(assets) == 0 {
			b.WriteString("  No uploaded assets in that release.\n")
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
	fmt.Fprintf(&b, "\nStart command\n  %s start %s --commit %s\n", command, c.version, c.sha)
	_, err = io.WriteString(out, b.String())
	return err
}

func (r *repository) start(ctx context.Context, out io.Writer, c *candidate) error {
	const workflow = "release-start.yml"
	data, err := output(ctx, "gh", "api", "--hostname", r.host, "--method", "POST",
		"-H", "X-GitHub-Api-Version: 2026-03-10", r.api()+"/actions/workflows/"+workflow+"/dispatches",
		"-f", "ref="+r.DefaultBranchRef.Name, "-f", "inputs[version]="+c.version, "-f", "inputs[commit]="+c.sha,
		"--jq", ".html_url // empty")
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
