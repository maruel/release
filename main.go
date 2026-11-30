// Command release previews GitHub releases and dispatches their publication at a selected commit.
package main

import (
	"context"
	"encoding/json"
	"errors"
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

	"golang.org/x/mod/semver"
)

const usage = "usage: release preview vX.Y.Z [--commit FULL_SHA]\n       release start vX.Y.Z [--commit FULL_SHA]\n       release publish-module vX.Y.Z --commit FULL_SHA [--require-ci WORKFLOW]\n       release publish-assets vX.Y.Z --commit FULL_SHA --require-ci WORKFLOW --assets DIR\n       release check-ci vX.Y.Z --commit FULL_SHA --require-ci WORKFLOW"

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
	commands := []string{"preview", "start", "publish-module", "publish-assets", "check-ci"}
	if slices.Equal(args, []string{"--help"}) || (len(args) == 2 && slices.Contains(commands, args[0]) && args[1] == "--help") {
		_, err := fmt.Fprintln(out, usage)
		return err
	}
	var dir, workflow string
	if len(args) != 0 && args[0] == "publish-assets" {
		if len(args) != 8 || args[4] != "--require-ci" || args[6] != "--assets" || args[7] == "" {
			return errors.New(usage)
		}
		dir = args[7]
		args = args[:6]
	}
	if len(args) == 6 && slices.Contains([]string{"publish-module", "publish-assets", "check-ci"}, args[0]) && args[4] == "--require-ci" {
		workflow = args[5]
		if workflow == "" {
			return errors.New("--require-ci requires a workflow filename")
		}
		args = args[:4]
	}
	if (len(args) != 2 && len(args) != 4) || !slices.Contains(commands, args[0]) {
		return errors.New(usage)
	}
	if args[0] == "check-ci" && workflow == "" {
		return errors.New("check-ci requires --require-ci WORKFLOW")
	}
	version := args[1]
	if version == "" || semver.Canonical(version) != version {
		return fmt.Errorf("expected a full semantic version such as v1.2.3 or v1.2.3-rc.1, got %q", version)
	}
	var commit string
	if len(args) == 4 {
		if args[2] != "--commit" || !fullSHA.MatchString(args[3]) {
			return fmt.Errorf("%s (--commit requires a 40-digit hexadecimal SHA)", usage)
		}
		commit = strings.ToLower(args[3])
	} else if args[0] != "preview" && args[0] != "start" {
		return fmt.Errorf("%s requires --commit FULL_SHA", args[0])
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
	c, err := repo.candidate(ctx, version, commit)
	if err != nil {
		return err
	}
	switch args[0] {
	case "start":
		return repo.start(ctx, out, c)
	case "publish-module", "publish-assets", "check-ci":
		p := publisher{repo: &repo, candidate: c}
		if args[0] == "check-ci" {
			return p.requireCI(ctx, workflow)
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

type releaseInfo struct {
	TagName string `json:"tagName"`
}

type branch struct {
	Name string `json:"name"`
}

type candidate struct {
	version string
	sha     string
	body    []byte
	docs    []byte
}

type repository struct {
	repositoryID

	URL              string       `json:"url"`
	DefaultBranchRef branch       `json:"defaultBranchRef"`
	LatestRelease    *releaseInfo `json:"latestRelease"`
}

func (r *repository) candidate(ctx context.Context, version, sha string) (*candidate, error) {
	if sha == "" {
		ref := r.DefaultBranchRef.Name
		if ref == "" {
			return nil, errors.New("the remote repository has no default branch")
		}
		data, err := output(ctx, "gh", "api", "--hostname", r.host, r.api()+"/commits/"+url.PathEscape(ref), "--jq", ".sha")
		if err != nil {
			return nil, fmt.Errorf("resolve published commit %s: %w", ref, err)
		}
		sha = strings.TrimSpace(string(data))
		if !fullSHA.MatchString(sha) {
			return nil, fmt.Errorf("unexpected commit %q for %s", sha, ref)
		}
	} else if err := r.checkPublished(ctx, sha); err != nil {
		return nil, err
	}
	data, err := output(ctx, "gh", "api", "--hostname", r.host, "-H", "Accept: application/vnd.github.raw+json", r.api()+"/contents/RELEASE_NOTES.md?ref="+sha)
	if err != nil {
		return nil, fmt.Errorf("read RELEASE_NOTES.md at %s: %w", sha, err)
	}
	body, docs, err := splitNotes(data)
	if err != nil {
		return nil, fmt.Errorf("RELEASE_NOTES.md at %s: %w", sha, err)
	}

	return &candidate{version: version, sha: sha, body: body, docs: docs}, nil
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
	fmt.Fprintf(&b, "\nStart command\n  release start %s --commit %s\n", c.version, c.sha)
	_, err := io.WriteString(out, b.String())
	return err
}

func (r *repository) start(ctx context.Context, out io.Writer, c *candidate) error {
	if r.DefaultBranchRef.Name == "" {
		return errors.New("the remote repository has no default branch")
	}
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

// GitHub's commit and contents endpoints also resolve commits from forks.
// Ref.compare compares the candidate (head) to each product ref (base). A
// candidate is published if it is equal to or behind a branch or tag.
func (id *repositoryID) checkPublished(ctx context.Context, sha string) error {
	const query = `query($owner: String!, $name: String!, $prefix: String!, $sha: String!, $endCursor: String) {
	  repository(owner: $owner, name: $name) {
	    refs(refPrefix: $prefix, first: 50, after: $endCursor) {
	      nodes { compare(headRef: $sha) { status } }
	      pageInfo { hasNextPage endCursor }
	    }
	  }
	}`
	for _, prefix := range []string{"refs/heads/", "refs/tags/"} {
		data, err := output(ctx, "gh", "api", "graphql", "--hostname", id.host, "--paginate",
			"-f", "query="+query, "-f", "owner="+id.owner, "-f", "name="+id.name, "-f", "sha="+sha, "-f", "prefix="+prefix,
			"--jq", ".data.repository.refs.nodes[].compare.status")
		if err != nil {
			return fmt.Errorf("check %s against published %s: %w", sha, prefix, err)
		}
		for status := range strings.FieldsSeq(string(data)) {
			if status == "IDENTICAL" || status == "BEHIND" {
				return nil
			}
		}
	}
	return fmt.Errorf("commit %s is outside the history of published branches and tags in %s/%s/%s", sha, id.host, id.owner, id.name)
}

// output bounds memory for API responses, including a mistakenly oversized notes file.
func output(ctx context.Context, program string, args ...string) ([]byte, error) {
	return commandOutput(ctx, nil, program, args...)
}

func commandOutput(ctx context.Context, stdin io.Reader, program string, args ...string) ([]byte, error) {
	const limit = 4 << 20
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...) // #nosec G702 -- Callers select git or gh by literal name and pass values as separate arguments.
	cmd.Stdin = stdin
	cmd.Stderr = os.Stderr
	r, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if len(data) > limit {
		err = fmt.Errorf("%s output exceeds %d bytes", program, limit)
	}
	if err != nil {
		cancel()
	}
	if err = errors.Join(err, cmd.Wait()); err != nil {
		return nil, fmt.Errorf("%s: %w", program, err)
	}
	return data, nil
}
