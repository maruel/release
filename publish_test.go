package main

import (
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
)

// Run publication against a real bare default branch; only the GitHub API is simulated.
type publicationFixture struct {
	remote string
	parent string
}

func newPublicationFixture(t *testing.T) *publicationFixture {
	t.Chdir(t.TempDir())
	remote := t.TempDir()
	commitGit(t, ".", "init", "-q", "--bare", "-b", "trunk", remote)
	disableMaintenance(t, remote)
	commitGit(t, ".", "init", "-q", "-b", "trunk")
	// Git expands insteadOf in the origin URL; the scp-like form keeps it GitHub's.
	commitGit(t, ".", "remote", "add", "origin", "git@github.com:example/product.git")
	commitGit(t, ".", "config", "url."+remote+".insteadOf", repoURL)
	if err := os.WriteFile("RELEASE_NOTES.md", []byte(notes), 0o600); err != nil {
		t.Fatal(err)
	}
	commitGit(t, ".", "add", "--", "RELEASE_NOTES.md")
	commitGit(t, ".", "-c", "user.name=Maintainer", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "Document the change")
	parent := commitGit(t, ".", "rev-parse", "HEAD")
	commitGit(t, ".", "push", "-q", remote, "HEAD:refs/heads/trunk")
	return &publicationFixture{remote: remote, parent: parent}
}

func (f *publicationFixture) candidateSteps(latest string) []apiStep {
	return []apiStep{repoStep(latest), notesStep(f.parent, notes)}
}

func (f *publicationFixture) child(t *testing.T, version string) string {
	c := &candidate{sha: f.parent, version: version}
	c.template = []byte("# Pending release notes\n")
	sha, err := gitRepository(repoURL).releaseCommit(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

func (f *publicationFixture) setTip(t *testing.T, sha string) {
	commitGit(t, ".", "push", "-q", "--force", f.remote, sha+":refs/heads/trunk")
}

func (f *publicationFixture) tip(t *testing.T) string {
	return commitGit(t, f.remote, "rev-parse", "refs/heads/trunk")
}

func testPublishModule(t *testing.T) {
	const version = "v1.0.0"
	f := newPublicationFixture(t)
	const pre = "v3.0.0-rc.1"
	const stable = "v2.1.0"
	children := map[string]string{version: f.child(t, version), pre: f.child(t, pre), stable: f.child(t, stable)}
	candidate := append(f.candidateSteps("null"), releasesStep("v2.0.0"))
	empty := versionStep(version, releaseLookup{})
	draftRef := versionStep(version, releaseLookup{ID: 10})
	publicRef := func(v string) apiStep {
		return versionStep(v, releaseLookup{ID: 10, Kind: "Commit", OID: children[v]})
	}
	publishedRef := publicRef(version)
	details := func(tag, target, text, assets string, draft, pre bool) apiStep {
		return apiStep{Path: api + "/releases/10", Output: fmt.Sprintf(`{"id":10,"tag_name":%q,"target_commitish":%q,"body":%q,"assets":%s,"draft":%t,"prerelease":%t,"html_url":%q,"upload_url":%q}`, tag, target, text, assets, draft, pre, repoURL+"/releases/tag/"+tag, "https://uploads.github.com/"+api+"/releases/10/assets{?name,label}")}
	}
	published := details(version, "trunk", body, "[]", false, false)
	draft := details(version, children[version], body, "[]", true, false)
	write := func(method, path, payload string) apiStep {
		return apiStep{Method: method, Path: api + path, JSON: payload}
	}
	create := func(v string, pre bool, latest, text string) apiStep {
		return write("POST", "/releases", fmt.Sprintf(`{"tag_name":%q,"target_commitish":%q,"name":%q,"body":%q,"prerelease":%t,"make_latest":%q}`, v, children[v], v, text, pre, latest))
	}
	patch := write("PATCH", "/releases/10", `{"draft":false,"make_latest":"legacy"}`)
	lostCreate := create(version, false, "legacy", body)
	lostCreate.Status = http.StatusInternalServerError
	guarded := []string{"publish-module", version, "--commit", f.parent, "--require-ci", "check.yml"}
	module := apiStep{Path: api + "/contents/go.mod?ref=" + f.parent, Output: "module github.com/example/product"}
	ci := func(status, conclusion string) apiStep {
		return recentRunsStep("check.yml", workflowRun("push", "trunk", f.parent, status, conclusion))
	}
	success := ci("completed", "success")

	t.Run("valid", func(t *testing.T) {
		t.Run("publish only to the selected branch", func(t *testing.T) {
			const v = "v1.0.1"
			const branchName = "fix/timeout"
			reviewed := f.parent
			ref := "refs/heads/" + branchName
			child := f.child(t, v)
			children[v] = child
			commitGit(t, ".", "push", "-q", f.remote, reviewed+":"+ref)
			steps := append(f.candidateSteps(`{"tagName":"v2.0.0"}`), releasesStep("v2.0.0", version),
				compareStep("v2.0.0", reviewed, "diverged"), compareStep(version, reviewed, "ahead"), versionStep(v, releaseLookup{}), module)
			// The trunk run of the same commit does not vouch for the release branch.
			branchCI := recentRunsStep("check.yml", workflowRun("push", "trunk", reviewed, "completed", "success"), workflowRun("push", branchName, reviewed, "completed", "success"))
			text := body + "\n\n[Full Changelog](" + repoURL + "/compare/" + version + "..." + v + ")"
			steps = append(steps, branchCI, create(v, false, "false", text), publicRef(v), details(v, child, text, "[]", false, false))
			got, err := runWithAPI(t, []string{"publish-module", v, "--branch", branchName, "--commit", reviewed, "--require-ci", "check.yml"}, steps...)
			if err != nil || got != repoURL+"/releases/tag/"+v+"\n" || f.tip(t) != reviewed || commitGit(t, f.remote, "rev-parse", ref) != child {
				t.Fatalf("publish returned %q, %v", got, err)
			}
		})
		t.Run("resume cleanup after latest advances", func(t *testing.T) {
			steps := append(f.candidateSteps(`{"tagName":"v2.0.0"}`), releasesStep("v2.0.0"), empty, module, success)
			f.setTip(t, children[version])
			steps = append(steps, create(version, false, "false", body), publishedRef, published)
			if _, err := runWithAPI(t, guarded, steps...); err != nil {
				t.Fatal(err)
			}
		})
		t.Run("published release needs no new CI evidence", func(t *testing.T) {
			got, err := runWithAPI(t, guarded, append(slices.Clone(candidate), publishedRef, published)...)
			if err != nil || got != repoURL+"/releases/tag/"+version+"\n" {
				t.Fatalf("publish returned %q, %v", got, err)
			}
		})
		t.Run("wait for candidate CI before publishing draft", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				steps := append(slices.Clone(candidate), draftRef, draft, module, ci("queued", ""), success, patch, publishedRef, published)
				got, err := runWithAPI(t, guarded, steps...)
				if err != nil || got != repoURL+"/releases/tag/"+version+"\n" {
					t.Fatalf("publish returned %q, %v", got, err)
				}
			})
		})
		const stableBody = body + "\n\n[Full Changelog](" + repoURL + "/compare/v2.0.0..." + stable + ")"
		const preBody = body + "\n\n[Full Changelog](" + repoURL + "/compare/v2.0.0..." + pre + ")"
		for _, tc := range []struct {
			name, version string
			steps         []apiStep
		}{
			{"next stable release", stable, []apiStep{compareStep("v2.0.0", f.parent, "ahead"), versionStep(stable, releaseLookup{}), {Path: module.Path, Output: module.Output + "/v2"}, success, create(stable, false, "legacy", stableBody), publicRef(stable), details(stable, "trunk", stableBody, "[]", false, false)}},
			{"create first release", version, []apiStep{empty, module, success, create(version, false, "legacy", body), publishedRef, published}},
			{"recover lost publication response", version, []apiStep{empty, module, success, lostCreate, publishedRef, published}},
			{"resume compatible draft", version, []apiStep{draftRef, draft, module, success, patch, publishedRef, published}},
			{"repeat successful release", version, []apiStep{publishedRef, published}},
			{"annotated tag", version, []apiStep{versionStep(version, releaseLookup{ID: 10, Kind: "Tag", OID: defaultSHA}), {Path: api + "/commits/refs%2Ftags%2F" + version, Output: `{"sha":"` + children[version] + `"}`}, published}},
			{"first prerelease", pre, []apiStep{compareStep("v2.0.0", f.parent, "ahead"), versionStep(pre, releaseLookup{}), {Path: module.Path, Output: module.Output + "/v3"}, success, create(pre, true, "legacy", preBody), publicRef(pre), details(pre, "trunk", preBody, "[]", false, true)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f.setTip(t, f.parent)
				args := slices.Clone(guarded)
				args[1] = tc.version
				got, err := runWithAPI(t, args, append(slices.Clone(candidate), tc.steps...)...)
				want := repoURL + "/releases/tag/" + tc.version + "\n"
				if err != nil || got != want {
					t.Fatalf("got %q, %v; want %q", got, err, want)
				}
			})
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Run("reject fresh backport on default", func(t *testing.T) {
			steps := append(f.candidateSteps(`{"tagName":"v2.0.0"}`), releasesStep("v2.0.0"), empty, module, success)
			f.setTip(t, f.parent)
			if _, err := runWithAPI(t, guarded, steps...); err == nil || !strings.Contains(err.Error(), "select the branch") || f.tip(t) != f.parent {
				t.Fatalf("fresh default branch backport: %v", err)
			}
		})
		t.Run("concurrent default branch advance keeps newer notes", func(t *testing.T) {
			other := children[stable]
			f.setTip(t, other)
			out, err := runWithAPI(t, guarded, append(slices.Clone(candidate), empty, module, success)...)
			if tip := f.tip(t); err == nil || out != "" || tip != other {
				t.Fatalf("got %q, %v with default branch %s", out, err, tip)
			}
		})
		denied := recentRunsStep("check.yml")
		denied.Status = http.StatusNotFound
		wrongModule := module
		wrongModule.Output += "/v2"
		for _, tc := range []struct {
			name  string
			steps []apiStep
			want  string
		}{
			{"failed CI", []apiStep{module, ci("completed", "failure")}, `concluded "failure"`},
			{"cancelled CI", []apiStep{module, ci("completed", "cancelled")}, `concluded "cancelled"`},
			{"CI unavailable", []apiStep{module, denied}, "look up check.yml push CI"},
			{"wrong module path", []apiStep{wrongModule}, "requires module github.com/example/product"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f.setTip(t, f.parent)
				steps := append(slices.Clone(candidate), empty)
				got, err := runWithAPI(t, guarded, append(steps, tc.steps...)...)
				if err == nil || !strings.Contains(err.Error(), tc.want) || got != "" {
					t.Fatalf("got %q, %v; want %q", got, err, tc.want)
				}
			})
		}
		for _, tc := range []struct {
			name  string
			steps []apiStep
			want  string
		}{
			{"unconfirmed publication", []apiStep{empty, module, success, lostCreate, empty}, "no matching published release"},
			{"tag already in use", []apiStep{versionStep(version, releaseLookup{Kind: "Commit", OID: children[version]})}, "already exists without a release"},
			{"conflicting tag", []apiStep{versionStep(version, releaseLookup{ID: 10, Kind: "Commit", OID: defaultSHA}), published}, "points to"},
			{"missing public tag", []apiStep{draftRef, published}, "missing its tag"},
			{"changed draft notes", []apiStep{draftRef, details(version, children[version], "Different", "[]", true, false)}, "different public notes"},
			{"draft targets original parent", []apiStep{draftRef, details(version, f.parent, body, "[]", true, false)}, "targets"},
			{"tag targets original parent", []apiStep{versionStep(version, releaseLookup{ID: 10, Kind: "Commit", OID: f.parent}), published}, "points to"},
			{"premature module tag", []apiStep{publishedRef, draft}, "already has a tag"},
			{"draft contains downloads", []apiStep{draftRef, details(version, children[version], body, "[{}]", true, false)}, "uploaded assets"},
			{"incorrect prerelease flag", []apiStep{publishedRef, details(version, children[version], body, "[]", false, true)}, "prerelease setting"},
			{"unknown release state", []apiStep{{Path: empty.Path, Vars: empty.Vars, Status: http.StatusInternalServerError}}, "look up release and tag"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f.setTip(t, f.parent)
				got, err := runWithAPI(t, guarded, append(slices.Clone(candidate), tc.steps...)...)
				if err == nil || !strings.Contains(err.Error(), tc.want) || got != "" {
					t.Fatalf("got %q, %v; want %q", got, err, tc.want)
				}
			})
		}
	})
}
