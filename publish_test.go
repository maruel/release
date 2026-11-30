package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func testPublishModule(t *testing.T) {
	const version = "v1.0.0"
	candidate := []ghStep{repoStep(`{"tagName":"v2.0.0"}`), refStep(historySHA, "heads", "BEHIND"), notesStep(historySHA, notes)}
	lookup := func(v, response string) ghStep {
		return ghStep{Args: []string{"graphql", "version=" + v, "ref=refs/tags/" + v}, Output: response}
	}
	empty := lookup(version, `{"id":null,"kind":null,"oid":null}`)
	draftRef := lookup(version, `{"id":10,"kind":null,"oid":null}`)
	publishedRef := lookup(version, `{"id":10,"kind":"Commit","oid":"`+historySHA+`"}`)
	details := func(tag, target, text, assets string, draft, pre bool) ghStep {
		return ghStep{Args: []string{api + "/releases/10"}, Output: fmt.Sprintf(`{"id":10,"tag_name":%q,"target_commitish":%q,"body":%q,"assets":%s,"draft":%t,"prerelease":%t,"html_url":%q}`, tag, target, text, assets, draft, pre, repoURL+"/releases/tag/"+tag)}
	}
	published := details(version, "trunk", body, "[]", false, false)
	draft := details(version, historySHA, body, "[]", true, false)
	write := func(method, path, payload string) ghStep {
		return ghStep{Args: []string{"api", "--hostname", "github.com", "--method", method, api + path, "--input", "-", "--silent"}, JSON: payload}
	}
	create := func(v string, pre bool, latest string) ghStep {
		return write("POST", "/releases", fmt.Sprintf(`{"tag_name":%q,"target_commitish":%q,"name":%q,"body":%q,"prerelease":%t,"make_latest":%q}`, v, historySHA, v, body, pre, latest))
	}
	patch := write("PATCH", "/releases/10", `{"draft":false,"make_latest":"false"}`)
	lostCreate := create(version, false, "false")
	lostCreate.Fail = true
	const pre = "v3.0.0-rc.1"
	const stable = "v2.1.0"
	t.Run("valid", func(t *testing.T) {
		for _, tc := range []struct {
			name, version string
			steps         []ghStep
		}{
			{"next stable release", stable, []ghStep{lookup(stable, empty.Output), create(stable, false, "legacy"), lookup(stable, publishedRef.Output), details(stable, "trunk", body, "[]", false, false)}},
			{"create backport", version, []ghStep{empty, create(version, false, "false"), publishedRef, published}},
			{"recover lost publication response", version, []ghStep{empty, lostCreate, publishedRef, published}},
			{"resume compatible draft", version, []ghStep{draftRef, draft, patch, publishedRef, published}},
			{"repeat successful release", version, []ghStep{publishedRef, published}},
			{"annotated tag", version, []ghStep{lookup(version, `{"id":10,"kind":"Tag","oid":"`+defaultSHA+`"}`), {Args: []string{api + "/commits/refs%2Ftags%2F" + version}, Output: historySHA}, published}},
			{"first prerelease", pre, []ghStep{lookup(pre, empty.Output), create(pre, true, "legacy"), lookup(pre, publishedRef.Output), details(pre, "trunk", body, "[]", false, true)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := runWithGH(t, []string{"publish-module", tc.version, "--commit", historySHA}, append(slices.Clone(candidate), tc.steps...)...)
				want := repoURL + "/releases/tag/" + tc.version + "\n"
				if err != nil || got != want {
					t.Fatalf("got %q, %v; want %q", got, err, want)
				}
			})
		}
	})
	t.Run("error", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			steps []ghStep
			want  string
		}{
			{"unconfirmed publication", []ghStep{empty, lostCreate, empty}, "no matching published release"},
			{"tag already in use", []ghStep{lookup(version, `{"id":null,"kind":"Commit","oid":"`+historySHA+`"}`)}, "already exists without a release"},
			{"conflicting tag", []ghStep{lookup(version, `{"id":10,"kind":"Commit","oid":"`+defaultSHA+`"}`), published}, "points to"},
			{"missing public tag", []ghStep{draftRef, published}, "missing its tag"},
			{"changed draft notes", []ghStep{draftRef, details(version, historySHA, "Different", "[]", true, false)}, "different public notes"},
			{"wrong pending target", []ghStep{draftRef, details(version, "trunk", body, "[]", true, false)}, "targets"},
			{"draft contains downloads", []ghStep{draftRef, details(version, historySHA, body, "[{}]", true, false)}, "uploaded assets"},
			{"incorrect prerelease flag", []ghStep{publishedRef, details(version, historySHA, body, "[]", false, true)}, "prerelease setting"},
			{"unknown release state", []ghStep{{Args: empty.Args, Fail: true}}, "look up release and tag"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := runWithGH(t, []string{"publish-module", version, "--commit", historySHA}, append(slices.Clone(candidate), tc.steps...)...)
				if err == nil || !strings.Contains(err.Error(), tc.want) || got != "" {
					t.Fatalf("got %q, %v; want %q", got, err, tc.want)
				}
			})
		}
	})
}
