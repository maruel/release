package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/mod/semver"
)

// moduleRelease publishes a module that needs no uploaded downloads. GitHub
// creates the tag at publication, after the workflow's candidate checks pass.
type moduleRelease struct {
	*candidate

	repo *repository
}

func (m *moduleRelease) publish(ctx context.Context, out io.Writer) error {
	state, err := m.lookup(ctx)
	if err != nil {
		return err
	}
	if err := state.check(m.candidate); err != nil {
		return err
	}
	if state.release == nil || state.release.Draft {
		method, path := "POST", m.repo.api()+"/releases"
		latest := "legacy"
		pre := semver.Prerelease(m.version) != ""
		if m.repo.LatestRelease != nil && semver.Compare(m.version, m.repo.LatestRelease.TagName) < 0 {
			latest = "false"
		}
		payload := map[string]any{"make_latest": latest}
		if state.release == nil {
			payload["tag_name"] = m.version
			payload["name"] = m.version
			payload["body"] = string(m.body)
			payload["target_commitish"] = m.sha
			payload["prerelease"] = pre
		} else {
			method = "PATCH"
			path += "/" + strconv.FormatInt(state.release.ID, 10)
			payload["draft"] = false
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		_, writeErr := commandOutput(ctx, bytes.NewReader(data), "gh", "api", "--hostname", m.repo.host,
			"--method", method, path, "--input", "-", "--silent")
		// A connection failure can arrive after GitHub accepted the write.
		// Observe the release and its tag before reporting either outcome.
		state, err = m.lookup(ctx)
		if err == nil {
			err = state.check(m.candidate)
		}
		if err == nil && (state.release == nil || state.release.Draft) {
			err = errors.New("GitHub has no matching published release yet")
		}
		if err != nil {
			return fmt.Errorf("verify %s after publication: %w", m.version, errors.Join(writeErr, err))
		}
	}
	_, err = fmt.Fprintln(out, state.release.URL)
	return err
}

func (m *moduleRelease) lookup(ctx context.Context) (*releaseState, error) {
	// Like gh release view, use GraphQL to include drafts with a pending tag.
	// https://github.com/cli/cli/issues/6599
	const query = `query($owner: String!, $name: String!, $version: String!, $ref: String!) {
	  repository(owner: $owner, name: $name) {
	    release(tagName: $version) { databaseId }
	    ref(qualifiedName: $ref) { target { __typename oid } }
	  }
	}`
	r := m.repo
	data, err := output(ctx, "gh", "api", "graphql", "--hostname", r.host,
		"-f", "query="+query, "-f", "owner="+r.owner, "-f", "name="+r.name,
		"-f", "version="+m.version, "-f", "ref=refs/tags/"+m.version,
		"--jq", `.data.repository // error("repository unavailable") | {id: .release.databaseId, kind: .ref.target.__typename, oid: .ref.target.oid}`)
	if err != nil {
		return nil, fmt.Errorf("look up release and tag %s: %w", m.version, err)
	}
	var found releaseLookup
	if err := json.Unmarshal(data, &found); err != nil {
		return nil, err
	}
	state := &releaseState{tagSHA: found.OID}
	switch found.Kind {
	case "Tag":
		data, err := output(ctx, "gh", "api", "--hostname", r.host,
			r.api()+"/commits/"+url.PathEscape("refs/tags/"+m.version), "--jq", ".sha")
		if err != nil {
			return nil, fmt.Errorf("resolve annotated tag %s: %w", m.version, err)
		}
		state.tagSHA = strings.TrimSpace(string(data))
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
		data, err := output(ctx, "gh", "api", "--hostname", r.host, r.api()+"/releases/"+strconv.FormatInt(found.ID, 10))
		if err != nil {
			return nil, err
		}
		var release githubRelease
		if err := json.Unmarshal(data, &release); err != nil {
			return nil, err
		}
		if release.URL == "" || release.Assets == nil {
			return nil, errors.New("incomplete GitHub release response")
		}
		state.release = &release
	}
	return state, nil
}

type releaseLookup struct {
	ID   int64  `json:"id"`
	Kind string `json:"kind"`
	OID  string `json:"oid"`
}

type githubRelease struct {
	ID         int64             `json:"id"`
	Target     string            `json:"target_commitish"`
	Body       string            `json:"body"`
	Prerelease bool              `json:"prerelease"`
	Draft      bool              `json:"draft"`
	Assets     []json.RawMessage `json:"assets"`
	URL        string            `json:"html_url"`
}

type releaseState struct {
	tagSHA  string
	release *githubRelease
}

func (s *releaseState) check(c *candidate) error {
	if s.tagSHA != "" && s.tagSHA != c.sha {
		return fmt.Errorf("tag %s points to %s, expected %s", c.version, s.tagSHA, c.sha)
	}
	r := s.release
	switch {
	case r == nil && s.tagSHA != "":
		return fmt.Errorf("tag %s already exists without a release", c.version)
	case r == nil:
		return nil
	case r.Draft && r.Target != c.sha:
		return fmt.Errorf("draft %s targets %q, expected %s", c.version, r.Target, c.sha)
	case !r.Draft && s.tagSHA == "":
		return fmt.Errorf("published release %s is missing its tag", c.version)
	case r.Prerelease != (semver.Prerelease(c.version) != ""):
		return fmt.Errorf("release %s has a conflicting prerelease setting", c.version)
	case strings.ReplaceAll(r.Body, "\r\n", "\n") != strings.ReplaceAll(string(c.body), "\r\n", "\n"):
		return fmt.Errorf("release %s has different public notes", c.version)
	case len(r.Assets) != 0:
		return fmt.Errorf("release %s has uploaded assets", c.version)
	default:
		return nil
	}
}
