// Command release previews a GitHub release from a published product commit.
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

const usage = "usage: release preview vX.Y.Z [--commit FULL_SHA]"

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
	if slices.Equal(args, []string{"--help"}) || slices.Equal(args, []string{"preview", "--help"}) {
		_, err := fmt.Fprintln(out, usage)
		return err
	}
	if (len(args) != 2 && len(args) != 4) || args[0] != "preview" {
		return errors.New(usage)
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
	return repo.preview(ctx, out, version, commit)
}

type releaseInfo struct {
	TagName string `json:"tagName"`
}

type branch struct {
	Name string `json:"name"`
}

type repository struct {
	URL              string       `json:"url"`
	DefaultBranchRef branch       `json:"defaultBranchRef"`
	LatestRelease    *releaseInfo `json:"latestRelease"`
}

func (r *repository) preview(ctx context.Context, out io.Writer, version, sha string) error {
	u, err := url.ParseRequestURI(r.URL)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("invalid repository URL %q", r.URL)
	}
	owner, name, ok := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return fmt.Errorf("invalid GitHub repository path %q", u.Path)
	}
	id := repositoryID{host: u.Hostname(), owner: owner, name: name}
	api := "repos/" + url.PathEscape(id.owner) + "/" + url.PathEscape(id.name)
	if sha == "" {
		ref := r.DefaultBranchRef.Name
		if ref == "" {
			return errors.New("the remote repository has no default branch")
		}
		data, err := output(ctx, "gh", "api", "--hostname", id.host, api+"/commits/"+url.PathEscape(ref), "--jq", ".sha")
		if err != nil {
			return fmt.Errorf("resolve published commit %s: %w", ref, err)
		}
		sha = strings.TrimSpace(string(data))
		if !fullSHA.MatchString(sha) {
			return fmt.Errorf("unexpected commit %q for %s", sha, ref)
		}
	} else if err := id.checkPublished(ctx, sha); err != nil {
		return err
	}
	data, err := output(ctx, "gh", "api", "--hostname", id.host, "-H", "Accept: application/vnd.github.raw+json", api+"/contents/RELEASE_NOTES.md?ref="+sha)
	if err != nil {
		return fmt.Errorf("read RELEASE_NOTES.md at %s: %w", sha, err)
	}
	body, docs, err := splitNotes(data)
	if err != nil {
		return fmt.Errorf("RELEASE_NOTES.md at %s: %w", sha, err)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Release     %s %s\nCommit      %s\n", r.URL, version, sha)
	if r.LatestRelease == nil {
		b.WriteString("Previous    no published stable release\nDownloads   unknown (no stable release baseline)\n")
	} else {
		tag := r.LatestRelease.TagName
		data, err = output(ctx, "gh", "release", "view", "--repo", r.URL, "--json", "assets", "--jq", "[.assets[].name]", "--", tag)
		if err != nil {
			return fmt.Errorf("read assets for %s: %w", tag, err)
		}
		var assets []string
		if err := json.Unmarshal(data, &assets); err != nil {
			return fmt.Errorf("read asset names: %w", err)
		}
		fmt.Fprintf(&b, "Previous    %s (GitHub latest stable release)\nCompare     %s/compare/%s...%s\n", tag, r.URL, url.PathEscape(tag), sha)
		fmt.Fprintf(&b, "\nExpected downloads (estimated from %s)\n", tag)
		if len(assets) == 0 {
			b.WriteString("  No uploaded assets in that release.\n")
		}
		slices.Sort(assets)
		for _, name := range assets {
			// The products with versioned archives use project_X.Y.Z_os_arch.
			name = strings.Replace(name, "_"+strings.TrimPrefix(tag, "v")+"_", "_"+strings.TrimPrefix(version, "v")+"_", 1)
			fmt.Fprintf(&b, "  %s\n", name)
		}
	}
	fmt.Fprintf(&b, "\nGitHub release body\n\n%s\n", body)
	if len(docs) != 0 {
		fmt.Fprintf(&b, "\nQueued documentation updates\n\n%s\n", docs)
	}
	fmt.Fprintf(&b, "\nPlanned command (start is not implemented yet)\n  release start %s --commit %s\n", version, sha)
	_, err = io.WriteString(out, b.String())
	return err
}

type repositoryID struct {
	host  string
	owner string
	name  string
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
	const limit = 4 << 20
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...) // #nosec G702 -- Callers select git or gh by literal name and pass values as separate arguments.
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
