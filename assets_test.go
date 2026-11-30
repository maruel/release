package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLoadAssets(t *testing.T) {
	const name = "product.tar.gz"
	const payload = "the archive"
	line := fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(payload)), name)
	t.Run("valid", func(t *testing.T) {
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
	args := []string{"publish-assets", version, "--commit", historySHA, "--require-ci", "test.yml", "--assets", dir}
	candidate := []ghStep{repoStep("null"), refStep(historySHA, "heads", "BEHIND"), notesStep(historySHA, notes)}
	lookup := func(response string) ghStep {
		return ghStep{Args: []string{"graphql", "version=" + version, "ref=refs/tags/" + version}, Output: response}
	}
	empty := lookup(`{"id":null,"kind":null,"oid":null}`)
	draft := lookup(`{"id":7,"kind":null,"oid":null}`)
	final := lookup(`{"id":7,"kind":"Commit","oid":"` + historySHA + `"}`)
	module := ghStep{Args: []string{api + "/contents/go.mod?ref=" + historySHA}, Output: "module github.com/example/product"}
	ci := ghStep{Args: []string{api + "/actions/workflows/test.yml/runs?event=push&head_sha=" + historySHA + "&per_page=1"}, Output: `{"status":"completed","conclusion":"success"}`}
	create := ghStep{Args: []string{"api", "--hostname", "github.com", "--method", "POST", api + "/releases", "--input", "-", "--silent"}, JSON: fmt.Sprintf(`{"tag_name":%q,"target_commitish":%q,"name":%q,"body":%q,"prerelease":false,"draft":true}`, version, historySHA, version, body)}
	publish := ghStep{Args: []string{"api", "--hostname", "github.com", "--method", "PATCH", api + "/releases/7", "--input", "-", "--silent"}, JSON: `{"draft":false,"make_latest":"legacy"}`}
	upload := func(file string) ghStep {
		return ghStep{Args: []string{"release", "upload", "--repo", repoURL, "--", version, file}}
	}
	asset := func(file, content string) string {
		return fmt.Sprintf(`{"name":%q,"size":%d,"state":"uploaded","digest":"sha256:%x"}`, file, len(content), sha256.Sum256([]byte(content)))
	}
	sumAsset := asset(checksumFile, manifest)
	archive := asset(name, payload)
	details := func(isDraft bool, assets ...string) ghStep {
		return ghStep{Args: []string{api + "/releases/7"}, Output: fmt.Sprintf(`{"id":7,"target_commitish":%q,"body":%q,"assets":[%s],"draft":%t,"html_url":%q}`, historySHA, body, strings.Join(assets, ","), isDraft, runURL)}
	}
	loseResponse := func(s ghStep) ghStep { s.Fail = true; return s }
	ready := details(true, sumAsset, archive)
	published := details(false, sumAsset, archive)
	t.Run("valid", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			steps []ghStep
		}{
			{"stage and publish", []ghStep{empty, module, ci, loseResponse(create), draft, details(true),
				upload(checksumFile), draft, details(true, sumAsset), loseResponse(upload(name)), draft, ready,
				loseResponse(publish), final, published}},
			{"reuse verified partial draft", []ghStep{draft, details(true, sumAsset), module, ci, upload(name), draft, ready, publish, final, published}},
			{"publish verified draft", []ghStep{draft, ready, module, ci, publish, final, published}},
			{"already published", []ghStep{final, published}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				out, err := runWithGH(t, args, append(slices.Clone(candidate), tc.steps...)...)
				if err != nil || out != runURL+"\n" {
					t.Fatalf("got %q, %v", out, err)
				}
			})
		}
	})
	t.Run("error", func(t *testing.T) {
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
			out, err := runWithGH(t, retryArgs, steps...)
			if err == nil || out != "" || !strings.Contains(err.Error(), `"checksums.txt" conflicts with staged file`) {
				t.Fatalf("got %q, %v", out, err)
			}
		})
		failedCI := ci
		failedCI.Output = `{"status":"completed","conclusion":"failure"}`
		for _, tc := range []struct {
			name, want string
			steps      []ghStep
		}{
			{"CI failed", "failure", []ghStep{empty, module, failedCI}},
			{"failed draft creation", "no matching draft", []ghStep{empty, module, ci, loseResponse(create), empty}},
			{"failed upload leaves draft", "missing uploaded asset", []ghStep{draft, details(true, sumAsset), module, ci, loseResponse(upload(name)), draft, details(true, sumAsset)}},
			{"incomplete publication", "missing assets", []ghStep{final, details(false, sumAsset)}},
			{"different checksum batch", "conflicts with staged file", []ghStep{draft, details(true, asset(checksumFile, "other"))}},
			{"unexpected extra remote asset", "unexpected or duplicate", []ghStep{draft, details(true, archive, asset("other.zip", ""))}},
			{"missing remote digest", "conflicts with staged file", []ghStep{draft, details(true, `{"name":"product.zip","size":16,"state":"uploaded"}`)}},
			{"mismatched remote size", "conflicts with staged file", []ghStep{final, details(false, sumAsset, strings.ReplaceAll(archive, `"size":16`, `"size":3`))}},
			{"premature tag", "already has a tag", []ghStep{final, ready}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				out, err := runWithGH(t, args, append(slices.Clone(candidate), tc.steps...)...)
				if err == nil || out != "" || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("got %q, %v, want %q", out, err, tc.want)
				}
			})
		}
	})
}
