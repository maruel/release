package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
)

// gitRepository is the canonical clone URL returned by GitHub for this checkout.
type gitRepository string

// releaseCommit writes objects in the checkout without moving any ref or changing
// the index or worktree. The same parent and version must yield the same object on
// the build and publish runners, even when they run days apart.
func (r gitRepository) releaseCommit(ctx context.Context, c *candidate) (string, error) {
	// One read yields the parent's committer date and proves it is a local
	// commit; a missing object is fetched first.
	raw, err := git(ctx, nil, "cat-file", "commit", c.sha)
	if err != nil {
		if err := r.fetch(ctx, c.sha); err != nil {
			return "", fmt.Errorf("fetch selected commit %s: %w", c.sha, err)
		}
		if raw, err = git(ctx, nil, "cat-file", "commit", c.sha); err != nil {
			return "", err
		}
	}
	date, err := committerTime(raw)
	if err != nil {
		return "", fmt.Errorf("commit %s: %w", c.sha, err)
	}
	entries, err := git(ctx, nil, "ls-tree", "-z", c.sha)
	if err != nil {
		return "", err
	}
	blob, err := git(ctx, bytes.NewReader(c.template), "hash-object", "-w", "--stdin")
	if err != nil {
		return "", err
	}
	var tree bytes.Buffer
	found := false
	for entry := range bytes.SplitSeq(entries, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		header, name, _ := bytes.Cut(entry, []byte{'\t'})
		if string(name) == notesFile {
			mode, _, _ := bytes.Cut(header, []byte{' '})
			switch string(mode) {
			case "100644", "100755":
			default:
				return "", fmt.Errorf("%s must be a regular file", notesFile)
			}
			fmt.Fprintf(&tree, "%s blob %s\t%s", mode, bytes.TrimSpace(blob), notesFile)
			found = true
		} else {
			tree.Write(entry)
		}
		tree.WriteByte(0)
	}
	if !found {
		return "", fmt.Errorf("selected commit is missing %s", notesFile)
	}
	root, err := git(ctx, &tree, "mktree", "-z")
	if err != nil {
		return "", err
	}
	// Write the canonical commit object directly so git-config identity,
	// timezone, signing and encoding settings cannot change the release SHA.
	identity := "github-actions[bot] <41898282+github-actions[bot]@users.noreply.github.com> " + date + " +0000"
	msg := fmt.Sprintf("tree %s\nparent %s\nauthor %s\ncommitter %s\n\nRelease %s\n", bytes.TrimSpace(root), c.sha, identity, identity, c.version)
	sha, err := git(ctx, strings.NewReader(msg), "hash-object", "-t", "commit", "-w", "--stdin")
	return strings.TrimSpace(string(sha)), err
}

// advanceRelease publishes the prepared child only if the selected parent is
// still the remote branch tip. A retry after a successful push may find newer
// work on top of the release commit; it must leave that work in place.
func (r gitRepository) advanceRelease(ctx context.Context, c *candidate, branchName string) error {
	ref := "refs/heads/" + branchName
	pushErr := c.branchErr
	if pushErr == nil {
		_, pushErr = r.remoteGit(ctx, []string{"push", "--no-follow-tags", "--no-verify", "--recurse-submodules=no",
			"--force-with-lease=" + ref + ":" + c.sha}, c.releaseSHA+":"+ref)
		if pushErr == nil {
			return nil
		}
	}
	out, err := r.remoteGit(ctx, []string{"ls-remote", "--refs"}, ref)
	if err != nil {
		return errors.Join(pushErr, err)
	}
	// ls-remote patterns also match a suffix of another refname.
	var sha string
	for line := range strings.SplitSeq(string(out), "\n") {
		if oid, name, ok := strings.Cut(line, "\t"); ok && name == ref {
			sha = oid
			break
		}
	}
	switch sha {
	case c.releaseSHA:
		return nil
	case c.sha:
		return fmt.Errorf("push release commit %s to %s: %w", c.releaseSHA, branchName, pushErr)
	}
	if fullSHA.MatchString(sha) {
		if err := r.fetch(ctx, sha); err != nil {
			return errors.Join(pushErr, err)
		}
		if _, err := git(ctx, nil, "merge-base", "--is-ancestor", c.releaseSHA, sha); err == nil {
			return nil
		}
	}
	return fmt.Errorf("branch %s moved from %s; preview its new tip before starting another release: %w", branchName, c.sha, pushErr)
}

// committerTime returns the Unix time of the committer line in a raw commit
// object's header.
func committerTime(raw []byte) (string, error) {
	header, _, _ := bytes.Cut(raw, []byte("\n\n"))
	for line := range bytes.SplitSeq(header, []byte{'\n'}) {
		if rest, ok := bytes.CutPrefix(line, []byte("committer ")); ok {
			// The identity ends with "> <seconds> <zone>".
			if f := bytes.Fields(rest[bytes.LastIndexByte(rest, '>')+1:]); len(f) == 2 {
				if _, err := strconv.ParseInt(string(f[0]), 10, 64); err == nil {
					return string(f[0]), nil
				}
			}
			return "", fmt.Errorf("invalid committer line %q", line)
		}
	}
	return "", errors.New("missing committer line")
}

func (r gitRepository) fetch(ctx context.Context, sha string) error {
	_, err := r.remoteGit(ctx, []string{"fetch", "--no-tags", "--no-write-fetch-head", "--recurse-submodules=no", "--no-auto-maintenance"}, sha)
	return err
}

func (r gitRepository) remoteGit(ctx context.Context, args []string, ref string) ([]byte, error) {
	// Actions checkouts use persist-credentials: false. gh obtains the token
	// for this host from its environment without writing a credential to disk.
	cmd := append([]string{"-c", "credential.helper=", "-c", "credential.helper=!gh auth git-credential"}, args...)
	return git(ctx, nil, append(cmd, string(r), ref)...)
}

func gitEnvironment() []string {
	// Tools used in Git hooks inherit GIT_DIR, GIT_INDEX_FILE and related
	// redirects. Resolve the checkout from the working directory. Ignore global
	// URL rewrites and signing settings when pushing the release child.
	env := slices.DeleteFunc(os.Environ(), func(s string) bool { return strings.HasPrefix(strings.ToUpper(s), "GIT_") })
	return append(env, "GIT_NO_REPLACE_OBJECTS=1", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
}
