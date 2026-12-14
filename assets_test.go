package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
)

func TestLoadAssets(t *testing.T) {
	t.Parallel()

	const name = "product.tar.gz"
	const payload = "the archive"
	line := fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(payload)), name)
	t.Run("valid", func(t *testing.T) {
		t.Parallel()

		for _, manifest := range []string{line, strings.Replace(line, "  ", " *", 1)} {
			dir := t.TempDir()
			for file, data := range map[string]string{name: payload, checksumFile: manifest} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			a, err := loadAssets(dir)
			if err != nil {
				t.Fatal(err)
			}
			for file, data := range map[string]string{name: payload, checksumFile: manifest} {
				got := a.files[file]
				if got.Digest != fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(data))) || got.Size != int64(len(data)) {
					t.Fatalf("incorrect %s fingerprint: %+v", file, got)
				}
			}
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct{ name, manifest, extra string }{
			{"missing list", "", ""},
			{"malformed checksum", "00  " + name, ""},
			{"invalid checksum", strings.Repeat("z", 64) + "  " + name, ""},
			{"wrong digest", strings.Repeat("0", 64) + "  " + name, ""},
			{"duplicate", line + line, ""},
			{"self checksum", strings.ReplaceAll(line, name, checksumFile), ""},
			{"path", strings.ReplaceAll(line, name, "../outside"), ""},
			{"missing download", strings.ReplaceAll(line, name, "absent.zip"), ""},
			{"unlisted download", line, "extra.zip"},
			{"label separator", line, "extra#name"},
			{"plus sign", line, "extra+name.zip"},
			{"at sign", line, "extra@name.zip"},
			{"directory", line, "subdir"},
			{"symlink", line, "link"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(payload), 0o600); err != nil {
					t.Fatal(err)
				}
				stagedManifest := tc.manifest
				if tc.extra == "extra+name.zip" || tc.extra == "extra@name.zip" || tc.extra == "extra#name" {
					// All staged bytes match; only the basename should fail.
					stagedManifest += fmt.Sprintf("%x  %s\n", sha256.Sum256(nil), tc.extra)
				}
				if stagedManifest != "" {
					if err := os.WriteFile(filepath.Join(dir, checksumFile), []byte(stagedManifest), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				switch tc.extra {
				case "":
				case "subdir":
					if err := os.Mkdir(filepath.Join(dir, tc.extra), 0o700); err != nil {
						t.Fatal(err)
					}
				case "link":
					if err := os.Symlink(name, filepath.Join(dir, tc.extra)); err != nil {
						t.Skipf("symlinks unavailable: %v", err)
					}
				default:
					if err := os.WriteFile(filepath.Join(dir, tc.extra), nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := loadAssets(dir); err == nil {
					t.Fatal("accepted invalid asset directory")
				}
			})
		}
	})
}

func testPublishAssets(t *testing.T) {
	const version = "v1.2.0"
	const runURL = repoURL + "/releases/tag/" + version
	const name = "product.zip"
	const payload = "verified product"
	manifest := fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(payload)), name)
	dir := t.TempDir()
	for file, data := range map[string]string{name: payload, checksumFile: manifest} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f := newPublicationFixture(t)
	child := f.child(t, version)
	args := []string{"publish-assets", version, "--commit", f.parent, "--release-commit", child, "--require-ci", "test.yml", "--assets", dir}
	const linkedBody = body + "\n\n[Full Changelog](" + repoURL + "/compare/v1.1.0...v1.2.0)"
	candidate := append(f.candidateSteps(`{"tagName":"v1.2.0"}`), releasesStep(version, "v1.1.1", "v1.1.0"),
		compareStep("v1.1.1", f.parent, "behind"), compareStep("v1.1.0", f.parent, "identical"))
	lookup := func(found releaseLookup) apiStep { return versionStep(version, found) }
	empty := lookup(releaseLookup{})
	draft := lookup(releaseLookup{ID: 7})
	final := lookup(releaseLookup{ID: 7, Kind: "Commit", OID: child})
	module := apiStep{Path: api + "/contents/go.mod?ref=" + f.parent, Output: "module github.com/example/product"}
	ci := recentRunsStep("test.yml", workflowRun("push", "trunk", f.parent, "completed", "success"))
	create := apiStep{Method: "POST", Path: api + "/releases", JSON: fmt.Sprintf(`{"tag_name":%q,"target_commitish":%q,"name":%q,"body":%q,"prerelease":false,"draft":true}`, version, child, version, linkedBody)}
	publish := apiStep{Method: "PATCH", Path: api + "/releases/7", JSON: `{"draft":false,"make_latest":"legacy"}`}
	const uploads = "https://uploads.github.com/" + api + "/releases/7/assets"
	upload := func(file string) apiStep {
		content := map[string]string{name: payload, checksumFile: manifest}[file]
		return apiStep{Method: "POST", Path: uploads + "?name=" + file, Body: content}
	}
	asset := func(file, content string) string {
		return fmt.Sprintf(`{"name":%q,"size":%d,"state":"uploaded","digest":"sha256:%x"}`, file, len(content), sha256.Sum256([]byte(content)))
	}
	sumAsset := asset(checksumFile, manifest)
	archive := asset(name, payload)
	details := func(isDraft bool, assets ...string) apiStep {
		return apiStep{Path: api + "/releases/7", Output: fmt.Sprintf(`{"id":7,"target_commitish":%q,"body":%q,"assets":[%s],"draft":%t,"html_url":%q,"upload_url":%q}`, child, linkedBody, strings.Join(assets, ","), isDraft, runURL, uploads+"{?name,label}")}
	}
	loseResponse := func(s apiStep) apiStep { s.Status = http.StatusInternalServerError; return s }
	ready := details(true, sumAsset, archive)
	published := details(false, sumAsset, archive)
	t.Run("valid", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			steps []apiStep
		}{
			{"stage and publish", []apiStep{empty, module, ci, loseResponse(create), draft, details(true),
				upload(checksumFile), draft, details(true, sumAsset), loseResponse(upload(name)), draft, ready,
				loseResponse(publish), final, published}},
			{"reuse verified partial draft", []apiStep{draft, details(true, sumAsset), module, ci, upload(name), draft, ready, publish, final, published}},
			{"publish verified draft", []apiStep{draft, ready, module, ci, publish, final, published}},
			{"already published", []apiStep{final, published}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				out, err := runWithAPI(t, args, append(slices.Clone(candidate), tc.steps...)...)
				if err != nil || out != runURL+"\n" {
					t.Fatalf("got %q, %v", out, err)
				}
				if tip := f.tip(t); tip != child {
					t.Fatalf("default branch %s, want cleanup commit %s", tip, child)
				}
			})
		}
	})
	t.Run("resume after newer notes land on the cleanup commit", func(t *testing.T) {
		f.setTip(t, f.parent)
		// Simulate a successful cleanup push followed by a GitHub draft API
		// failure. A subsequent push of new notes must survive the retry.
		out, err := runWithAPI(t, args, append(slices.Clone(candidate), empty, module, ci, loseResponse(create), empty)...)
		if tip := f.tip(t); err == nil || out != "" || tip != child {
			t.Fatalf("first attempt got %q, %v with branch tip %s", out, err, tip)
		}
		commitGit(t, ".", "checkout", "-q", "--detach", child)
		if err := os.WriteFile("RELEASE_NOTES.md", []byte("# Pending release notes\n\n- Next release.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		commitGit(t, ".", "-c", "user.name=Maintainer", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-qam", "Start the next release notes")
		newTip := commitGit(t, ".", "rev-parse", "HEAD")
		f.setTip(t, newTip)
		steps := append(slices.Clone(candidate), empty, module, ci, create, draft, ready, publish, final, published)
		out, err = runWithAPI(t, args, steps...)
		if tip := f.tip(t); err != nil || out != runURL+"\n" || tip != newTip {
			t.Fatalf("retry got %q, %v with branch tip %s", out, err, tip)
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Run("build SHA and local manifest verified before the cleanup push", func(t *testing.T) {
			for _, tc := range []struct{ name, sha, dir string }{
				{"built the parent", f.parent, dir},
				{"empty asset directory", child, t.TempDir()},
			} {
				t.Run(tc.name, func(t *testing.T) {
					f.setTip(t, f.parent)
					publishArgs := slices.Clone(args)
					publishArgs[5], publishArgs[len(publishArgs)-1] = tc.sha, tc.dir
					out, err := runWithAPI(t, publishArgs, candidate...)
					if tip := f.tip(t); err == nil || out != "" || tip != f.parent {
						t.Fatalf("got %q, %v with branch tip %s", out, err, tip)
					}
				})
			}
		})
		t.Run("interrupted draft binds a missing download", func(t *testing.T) {
			retryDir := t.TempDir()
			const missingName = "optional.dmg"
			const rebuilt = "newly signed disk image"
			oldManifest := manifest + fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte("original signed disk image")), missingName)
			newManifest := manifest + fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(rebuilt)), missingName)
			for file, data := range map[string]string{name: payload, missingName: rebuilt, checksumFile: newManifest} {
				if err := os.WriteFile(filepath.Join(retryDir, file), []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			retryArgs := slices.Clone(args)
			retryArgs[len(retryArgs)-1] = retryDir
			// The draft already contains the unchanged archive. Only the checksum
			// file can detect that the missing DMG was rebuilt before this retry.
			steps := append(slices.Clone(candidate), draft, details(true, archive, asset(checksumFile, oldManifest)))
			out, err := runWithAPI(t, retryArgs, steps...)
			if err == nil || out != "" || !strings.Contains(err.Error(), `"checksums.txt" conflicts with staged file`) {
				t.Fatalf("got %q, %v", out, err)
			}
		})
		failedCI := recentRunsStep("test.yml", workflowRun("push", "trunk", f.parent, "completed", "failure"))
		for _, tc := range []struct {
			name, want string
			steps      []apiStep
		}{
			{"CI failed", "failure", []apiStep{empty, module, failedCI}},
			{"failed draft creation", "no matching draft", []apiStep{empty, module, ci, loseResponse(create), empty}},
			{"failed upload leaves draft", "missing uploaded asset", []apiStep{draft, details(true, sumAsset), module, ci, loseResponse(upload(name)), draft, details(true, sumAsset)}},
			{"incomplete publication", "missing assets", []apiStep{final, details(false, sumAsset)}},
			{"different checksum batch", "conflicts with staged file", []apiStep{draft, details(true, asset(checksumFile, "other"))}},
			{"unexpected extra remote asset", "unexpected or duplicate", []apiStep{draft, details(true, archive, asset("other.zip", ""))}},
			{"missing remote digest", "conflicts with staged file", []apiStep{draft, details(true, `{"name":"product.zip","size":16,"state":"uploaded"}`)}},
			{"mismatched remote size", "conflicts with staged file", []apiStep{final, details(false, sumAsset, strings.ReplaceAll(archive, `"size":16`, `"size":3`))}},
			{"premature tag", "already has a tag", []apiStep{final, ready}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				out, err := runWithAPI(t, args, append(slices.Clone(candidate), tc.steps...)...)
				if err == nil || out != "" || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("got %q, %v, want %q", out, err, tc.want)
				}
			})
		}
	})
}

// blockingUploads holds every upload until the test releases it or the request
// is cancelled. The upload named fail fails at once.
type blockingUploads struct {
	fail string

	mu      sync.Mutex
	started []string

	release chan struct{}
}

func (b *blockingUploads) RoundTrip(req *http.Request) (*http.Response, error) {
	if _, err := io.Copy(io.Discard, req.Body); err != nil {
		return nil, err
	}
	name := req.URL.Query().Get("name")
	b.mu.Lock()
	b.started = append(b.started, name)
	b.mu.Unlock()
	if name == b.fail {
		return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader(`{"message":"upload failed"}`)), Request: req}, nil
	}
	select {
	case <-b.release:
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	return &http.Response{StatusCode: http.StatusCreated, Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
}

func (b *blockingUploads) snapshot() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.started)
}

//nolint:paralleltest // The test sets GH_TOKEN and replaces http.DefaultTransport.
func TestAssetBundle(t *testing.T) {
	t.Setenv("GH_TOKEN", token)
	gh, err := newGitHubClient(t.Context(), &repositoryID{host: "github.com", owner: "example", name: "product"})
	if err != nil {
		t.Fatal(err)
	}
	const uploadURL = "https://uploads.github.com/" + api + "/releases/7/assets{?name,label}"
	// Ten downloads: file-NN.zip holds NN bytes, except that file-01.zip ties
	// with file-02.zip so the name decides their order.
	dir := t.TempDir()
	var manifest strings.Builder
	var names []string
	for i := 1; i <= 10; i++ {
		name := fmt.Sprintf("file-%02d.zip", i)
		data := strings.Repeat("x", max(i, 2))
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&manifest, "%x  %s\n", sha256.Sum256([]byte(data)), name)
		names = append(names, name)
	}
	if err := os.WriteFile(filepath.Join(dir, checksumFile), []byte(manifest.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := loadAssets(dir)
	if err != nil {
		t.Fatal(err)
	}
	start := func(t *testing.T, b *blockingUploads) chan error {
		prev := http.DefaultTransport
		http.DefaultTransport = b
		t.Cleanup(func() { http.DefaultTransport = prev })
		done := make(chan error, 1)
		go func() { done <- a.upload(t.Context(), gh, uploadURL, names) }()
		return done
	}
	t.Run("upload", func(t *testing.T) {
		t.Run("valid", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := &blockingUploads{release: make(chan struct{})}
				done := start(t, b)
				synctest.Wait()
				// The eight largest start together; the two smallest wait for a slot.
				want := []string{"file-10.zip", "file-09.zip", "file-08.zip", "file-07.zip", "file-06.zip", "file-05.zip", "file-04.zip", "file-03.zip"}
				if got := b.snapshot(); !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
					t.Fatalf("first batch %q, want %q", got, want)
				}
				b.release <- struct{}{}
				synctest.Wait()
				if got := b.snapshot(); len(got) != 9 || got[8] != "file-01.zip" {
					t.Fatalf("after one slot freed: %q", got)
				}
				close(b.release)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if got := b.snapshot(); len(got) != 10 || got[9] != "file-02.zip" {
					t.Fatalf("started %q", got)
				}
			})
		})
		t.Run("error", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// The largest upload fails while the others are in flight; they
				// still complete and upload waits for them.
				b := &blockingUploads{fail: "file-10.zip", release: make(chan struct{})}
				done := start(t, b)
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatalf("returned before the other uploads finished: %v", err)
				default:
				}
				close(b.release)
				err := <-done
				if err == nil || !strings.Contains(err.Error(), "upload file-10.zip") || errors.Is(err, context.Canceled) {
					t.Fatalf("got %v", err)
				}
				if got := b.snapshot(); len(got) != len(names) {
					t.Fatalf("started %q, want all %d", got, len(names))
				}
			})
		})
	})
}
