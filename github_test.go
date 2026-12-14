package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// fakeGHToken names the environment variable whose value the fake gh prints
// for github.com; empty means no login.
const fakeGHToken = "RELEASE_TEST_GH_TOKEN"

// TestMain runs as the fake gh when TestNewGitHubClient copies the test
// binary to a file named gh, which works on every OS, unlike a script.
func TestMain(m *testing.M) {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") != "gh" {
		os.Exit(m.Run())
	}
	if v := os.Getenv(fakeGHToken); v != "" && strings.Join(os.Args[1:], " ") == "auth token --hostname github.com" {
		fmt.Println(v)
		os.Exit(0)
	}
	fmt.Fprintln(os.Stderr, "not logged in")
	os.Exit(1)
}

func TestNewGitHubClient(t *testing.T) {
	bin := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(exe) // #nosec G304 -- The running test binary.
	if err != nil {
		t.Fatal(err)
	}
	name := "gh"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.WriteFile(filepath.Join(bin, name), src, 0o700); err != nil { // #nosec G306 G703 -- The fake gh must be executable; the path is a fixed name in a test directory.
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(fakeGHToken, "")
	config := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(config, []byte("[credential]\n\thelper = \"!f() { echo username=release; echo password=from-git; }; f\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	vars := []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}
	for _, name := range vars {
		t.Setenv(name, "")
	}
	t.Run("token", func(t *testing.T) {
		// Each step adds a source that takes precedence over the previous ones.
		for _, tc := range []struct {
			name, host, want string
			setup            func()
		}{
			{"git credential when gh has no login", "github.com", "from-git", func() {}},
			{"gh login", "github.com", "from-gh", func() { t.Setenv(fakeGHToken, "from-gh") }},
			{"GITHUB_TOKEN", "github.com", "from-actions", func() { t.Setenv("GITHUB_TOKEN", "from-actions") }},
			{"GH_TOKEN", "github.com", "from-env", func() { t.Setenv("GH_TOKEN", "from-env") }},
			{"github.com variables stay off Enterprise Server", "ghe.example.com", "from-git", func() {}},
			{"GITHUB_ENTERPRISE_TOKEN", "ghe.example.com", "from-enterprise", func() { t.Setenv("GITHUB_ENTERPRISE_TOKEN", "from-enterprise") }},
			{"GH_ENTERPRISE_TOKEN", "ghe.example.com", "from-gh-enterprise", func() { t.Setenv("GH_ENTERPRISE_TOKEN", "from-gh-enterprise") }},
		} {
			tc.setup()
			c, err := newGitHubClient(t.Context(), &repositoryID{host: tc.host, owner: "example", name: "product"})
			if err != nil || c.token != tc.want {
				t.Fatalf("%s: got %+v, %v; want token %q", tc.name, c, err, tc.want)
			}
		}
	})
	t.Run("endpoints", func(t *testing.T) {
		t.Setenv("GH_TOKEN", "from-env")
		t.Setenv("GH_ENTERPRISE_TOKEN", "from-gh-enterprise")
		for _, tc := range []struct{ host, api, graphql, uploads string }{
			{"github.com", "https://api.github.com/", "https://api.github.com/graphql", "uploads.github.com"},
			{"octo.ghe.com", "https://api.octo.ghe.com/", "https://api.octo.ghe.com/graphql", "uploads.octo.ghe.com"},
			{"ghe.example.com", "https://ghe.example.com/api/v3/", "https://ghe.example.com/api/graphql", "ghe.example.com"},
		} {
			c, err := newGitHubClient(t.Context(), &repositoryID{host: tc.host, owner: "example", name: "product"})
			if err != nil {
				t.Fatal(err)
			}
			if c.api.String() != tc.api || c.graphql != tc.graphql || c.uploads != tc.uploads {
				t.Fatalf("%s: got %s, %s, %s", tc.host, c.api, c.graphql, c.uploads)
			}
			for _, path := range []string{api + "/releases", c.graphql, "https://" + tc.uploads + "/" + api + "/releases/1/assets"} {
				if _, err := c.newRequest(t.Context(), http.MethodPost, path, nil); err != nil {
					t.Fatalf("%s: %v", path, err)
				}
			}
			// A Link or upload URL never sends the token elsewhere.
			for _, path := range []string{"https://example.com/" + api, "http://" + c.api.Host + "/" + api, "//example.com/x"} {
				if _, err := c.newRequest(t.Context(), http.MethodGet, path, nil); err == nil || !strings.Contains(err.Error(), "refusing") {
					t.Fatalf("%s: %v", path, err)
				}
			}
		}
	})
	t.Run("error", func(t *testing.T) {
		empty := filepath.Join(t.TempDir(), "gitconfig")
		if err := os.WriteFile(empty, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", empty)
		// The token name keeps GitHub's 40-character limit.
		id := &repositoryID{host: "ghe.example.com", owner: "example", name: "a-repository-with-a-long-name"}
		t.Run("gh installed", func(t *testing.T) { //nolint:paralleltest // The parent test sets PATH and the Git environment.
			const want = "no GitHub token for ghe.example.com: run `gh auth login --hostname ghe.example.com --expiring`, set GH_ENTERPRISE_TOKEN, or store an HTTPS Git credential"
			if _, err := newGitHubClient(t.Context(), id); err == nil || err.Error() != want {
				t.Fatalf("got %v\nwant %s", err, want)
			}
		})
		t.Run("gh missing", func(t *testing.T) {
			t.Setenv("PATH", t.TempDir())
			const want = "no GitHub token for ghe.example.com: set GH_ENTERPRISE_TOKEN to a token created at https://ghe.example.com/settings/personal-access-tokens/new?actions=write&contents=write&name=release+example%2Fa-repository-with-a-long&target_name=example or printed by `gh auth token --hostname ghe.example.com` on a computer logged in with gh, or store an HTTPS Git credential"
			if _, err := newGitHubClient(t.Context(), id); err == nil || err.Error() != want {
				t.Fatalf("got %v\nwant %s", err, want)
			}
		})
	})
}

//nolint:paralleltest // Subtests replace http.DefaultTransport.
func TestGitHubClient(t *testing.T) {
	t.Setenv("GH_TOKEN", token)
	c, err := newGitHubClient(t.Context(), &repositoryID{host: "github.com", owner: "example", name: "product"})
	if err != nil {
		t.Fatal(err)
	}
	const path = api + "/releases/1"
	t.Run("send", func(t *testing.T) {
		t.Run("valid", func(t *testing.T) {
			t.Run("redirect within the API origin", func(t *testing.T) {
				// A renamed repository redirects within the API origin.
				const moved = "https://api.github.com/repositories/1/releases/1"
				serveGitHub(t, apiStep{Path: path, Location: moved}, apiStep{Path: moved, Output: `{"id":1}`})
				var got githubRelease
				if err := c.getJSON(t.Context(), path, &got); err != nil || got.ID != 1 {
					t.Fatalf("got %+v, %v", got, err)
				}
			})
			t.Run("REST read retries a transient failure", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					busy := apiStep{Path: path, Status: http.StatusServiceUnavailable}
					serveGitHub(t, busy, busy, apiStep{Path: path, Output: `{"id":1}`})
					var got githubRelease
					if err := c.getJSON(t.Context(), path, &got); err != nil || got.ID != 1 {
						t.Fatalf("got %+v, %v", got, err)
					}
				})
			})
			t.Run("upload retries by rereading the file", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					const assets = "https://uploads.github.com/" + api + "/releases/1/assets"
					p := filepath.Join(t.TempDir(), "a.bin")
					if err := os.WriteFile(p, []byte("payload"), 0o600); err != nil {
						t.Fatal(err)
					}
					f, err := os.Open(p) // #nosec G304 -- A file in the test directory.
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = f.Close() })
					step := apiStep{Method: http.MethodPost, Path: assets + "?name=a.bin", Body: "payload"}
					// The failed transfer outlasts the retry budget.
					busy := step
					busy.Status = http.StatusBadGateway
					busy.Delay = time.Minute
					serveGitHub(t, busy, step)
					r := &countingReaderAt{r: f}
					if err := c.upload(t.Context(), assets+"{?name,label}", "a.bin", r, 7); err != nil {
						t.Fatal(err)
					}
					// Buffering the first attempt would read the file once.
					if r.n != 14 {
						t.Fatalf("read %d bytes from the file, want 14", r.n)
					}
				})
			})
			t.Run("GraphQL query retries a transient failure", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					vars := map[string]string{"owner": "example"}
					serveGitHub(t, apiStep{Path: "graphql", Vars: vars, Status: http.StatusBadGateway}, apiStep{Path: "graphql", Vars: vars, Output: `{"data":{"id":1}}`})
					var got struct {
						ID int `json:"id"`
					}
					if err := c.query(t.Context(), "query", vars, &got); err != nil || got.ID != 1 {
						t.Fatalf("got %+v, %v", got, err)
					}
				})
			})
		})
		t.Run("error", func(t *testing.T) {
			t.Run("write does not retry", func(t *testing.T) {
				serveGitHub(t, apiStep{Method: http.MethodPatch, Path: path, JSON: `{"draft":false}`, Status: http.StatusServiceUnavailable})
				if err := c.sendJSON(t.Context(), http.MethodPatch, path, "", map[string]bool{"draft": false}, nil); err == nil || !strings.Contains(err.Error(), "HTTP 503") {
					t.Fatalf("got %v", err)
				}
			})
			t.Run("rate limit without Retry-After", func(t *testing.T) {
				serveGitHub(t, apiStep{Path: path, Status: http.StatusTooManyRequests})
				if err := c.getJSON(t.Context(), path, &githubRelease{}); err == nil || !strings.Contains(err.Error(), "HTTP 429") {
					t.Fatalf("got %v", err)
				}
			})
			t.Run("message", func(t *testing.T) {
				serveGitHub(t, apiStep{Path: path, Status: http.StatusNotFound})
				const want = "GET https://api.github.com/" + path + ": HTTP 404: response lost"
				if err := c.getJSON(t.Context(), path, &githubRelease{}); err == nil || err.Error() != want {
					t.Fatalf("got %v, want %s", err, want)
				}
			})
			// net/http would keep Authorization on each of these targets.
			for _, target := range []string{"http://api.github.com/" + path, "https://api.github.com:8443/" + path, "https://evil.api.github.com/" + path} {
				t.Run(target, func(t *testing.T) {
					serveGitHub(t, apiStep{Path: path, Location: target})
					if err := c.getJSON(t.Context(), path, &githubRelease{}); err == nil || !strings.Contains(err.Error(), "refusing to send the GitHub token to "+target) {
						t.Fatalf("got %v", err)
					}
				})
			}
		})
	})
	t.Run("query", func(t *testing.T) {
		vars := map[string]string{"owner": "example"}
		serveGitHub(t, apiStep{Path: "graphql", Vars: vars, Output: `{"data":null,"errors":[{"message":"first"},{"message":"second"}]}`})
		if err := c.query(t.Context(), "query", vars, &struct{}{}); err == nil || err.Error() != "GraphQL: first; second" {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("getRaw", func(t *testing.T) {
		const file = api + "/contents/RELEASE_NOTES.md"
		t.Run("valid", func(t *testing.T) {
			want := strings.Repeat("x", maxReadSize)
			serveGitHub(t, apiStep{Path: file, Output: want})
			if got, err := c.getRaw(t.Context(), file); err != nil || string(got) != want {
				t.Fatalf("got %d bytes, %v", len(got), err)
			}
		})
		t.Run("error", func(t *testing.T) {
			serveGitHub(t, apiStep{Path: file, Output: strings.Repeat("x", maxReadSize+1)})
			if _, err := c.getRaw(t.Context(), file); err == nil || !strings.HasSuffix(err.Error(), fmt.Sprintf("exceeds %d bytes", maxReadSize)) {
				t.Fatalf("got %v", err)
			}
		})
	})
}

// countingReaderAt counts the bytes read through it.
type countingReaderAt struct {
	r io.ReaderAt
	n int
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.r.ReadAt(p, off)
	c.n += n
	return n, err
}
