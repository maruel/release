package main

import (
	"bytes"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

//nolint:paralleltest // Subtests change the process working directory and Git environment variables.
func TestGitRepository(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			dir := t.TempDir()
			bare := filepath.Join(dir, "remote.git")
			commitGit(t, dir, "init", "-q", "--object-format="+format, "-b", "trunk", "--bare", bare)
			disableMaintenance(t, bare)
			src := filepath.Join(dir, "src")
			commitGit(t, dir, "init", "-q", "--object-format="+format, "-b", "trunk", src)
			commitGit(t, src, "config", "user.name", "Product")
			commitGit(t, src, "config", "user.email", "product@example.com")
			const template = "# Pending product release notes\n"
			const path = "RELEASE_NOTES.md"
			if err := os.WriteFile(filepath.Join(src, path), []byte(template+"\n## Fixes\n\n- Fix streaming.\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(src, "main.go"), []byte("package main\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			commitGit(t, src, "add", ".")
			// An older author date tells it apart from the committer date.
			commitGit(t, src, "commit", "-qm", "Product change", "--date=2000-01-01T00:00:00Z")
			parent := commitGit(t, src, "rev-parse", "HEAD")
			commitGit(t, src, "push", "-q", bare, "HEAD:refs/heads/trunk")
			// Use a file URL so the shallow clone exercises Git's transport.
			remote := url.URL{Scheme: "file", Path: filepath.ToSlash(bare)}
			if !strings.HasPrefix(remote.Path, "/") {
				remote.Path = "/" + remote.Path
			}
			repo := gitRepository(remote.String())
			c := candidate{version: "v1.2.3", sha: parent, template: []byte(template)}
			t.Chdir(src)
			commitGit(t, src, "config", "i18n.commitEncoding", "ISO-8859-1")
			if err := os.WriteFile(filepath.Join(src, "local.txt"), []byte("keep staged\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			commitGit(t, src, "add", "local.txt")
			index := commitGit(t, src, "write-tree")
			beforeRefs := commitGit(t, src, "show-ref")
			sha, err := repo.releaseCommit(t.Context(), &c)
			if err != nil {
				t.Fatal(err)
			}
			c.releaseSHA = sha
			if got := commitGit(t, src, "diff", "--name-status", parent, sha); got != "M\t"+path {
				t.Fatalf("cleanup changed %q", got)
			}
			if got := commitGit(t, src, "cat-file", "blob", sha+":"+path); got+"\n" != template {
				t.Fatalf("trimmed notes %q", got)
			}
			if got := commitGit(t, src, "show", "-s", "--format=%P%n%s", sha); got != parent+"\nRelease "+c.version {
				t.Fatalf("unexpected ancestry or message %q", got)
			}
			// The parent's committer date keeps the child reproducible.
			if got, want := commitGit(t, src, "show", "-s", "--format=%at %ct", sha), commitGit(t, src, "show", "-s", "--format=%ct %ct", parent); got != want {
				t.Fatalf("release dates %q, want the parent's committer date %q", got, want)
			}
			if got := commitGit(t, src, "write-tree"); got != index {
				t.Fatalf("preparing changed the staged tree to %s", got)
			}
			if got := commitGit(t, src, "show-ref"); got != beforeRefs {
				t.Fatalf("preparing changed local refs to %s", got)
			}
			t.Run("packaging clone can check out and tag the child", func(t *testing.T) {
				clone := t.TempDir()
				commitGit(t, src, "clone", "-q", "--no-checkout", "--no-tags", ".", clone)
				commitGit(t, clone, "checkout", "-q", "--detach", sha)
				commitGit(t, clone, "tag", c.version, "HEAD")
				if got := commitGit(t, clone, "rev-parse", c.version); got != sha {
					t.Fatalf("tag at %s, want %s", got, sha)
				}
			})
			t.Run("another worker computes the identical child", func(t *testing.T) {
				clone := t.TempDir()
				commitGit(t, src, "clone", "-q", "--depth=1", string(repo), clone)
				t.Chdir(clone)
				t.Setenv("GIT_DIR", filepath.Join(src, ".git"))
				t.Setenv("GIT_INDEX_FILE", filepath.Join(dir, "unrelated-index"))
				t.Setenv("GIT_AUTHOR_NAME", "Different Author")
				got, err := repo.releaseCommit(t.Context(), &c)
				if err != nil || got != sha {
					t.Fatalf("got %q, %v; want %s", got, err, sha)
				}
				commitGit(t, clone, "cat-file", "-e", sha+"^{commit}")
			})
			t.Run("rejects deleted branch with a matching ref suffix", func(t *testing.T) {
				commitGit(t, src, "push", "-q", bare, sha+":refs/heads/other/refs/heads/removed")
				if err := repo.advanceRelease(t.Context(), &c, "removed"); err == nil {
					t.Fatal("accepted a different branch as proof of cleanup")
				}
			})
			t.Run("rejects replacing a newer branch tip", func(t *testing.T) {
				commitGit(t, src, "commit", "-qm", "New notes while building")
				moved := commitGit(t, src, "rev-parse", "HEAD")
				commitGit(t, src, "push", "-q", bare, "HEAD:refs/heads/trunk")
				if err := repo.advanceRelease(t.Context(), &c, "trunk"); err == nil {
					t.Fatal("published over concurrent push")
				}
				if got := commitGit(t, bare, "rev-parse", "trunk"); got != moved {
					t.Fatalf("branch now %s, want %s", got, moved)
				}
			})
			t.Run("publishes and resumes when newer work follows the child", func(t *testing.T) {
				// This independent branch starts at the selected commit.
				commitGit(t, src, "push", "-q", bare, parent+":refs/heads/release-test")
				// The publishing runner checks out the dispatch SHA, including on retry.
				clone := t.TempDir()
				commitGit(t, src, "clone", "-q", "--depth=1", "--branch", "release-test", string(repo), clone)
				if err := repo.advanceRelease(t.Context(), &c, "release-test"); err != nil {
					t.Fatal(err)
				}
				if got := commitGit(t, bare, "rev-parse", "release-test"); got != sha {
					t.Fatalf("pushed %s, want %s", got, sha)
				}
				if tags := commitGit(t, bare, "tag", "--list"); tags != "" {
					t.Fatalf("unexpected public tags %s", tags)
				}
				if err := repo.advanceRelease(t.Context(), &c, "release-test"); err != nil {
					t.Fatal(err)
				}
				commitGit(t, src, "checkout", "-q", "--detach", sha)
				commitGit(t, src, "commit", "--allow-empty", "-qm", "Next change")
				next := commitGit(t, src, "rev-parse", "HEAD")
				commitGit(t, src, "push", "-q", bare, "HEAD:refs/heads/release-test")
				t.Chdir(clone)
				got, err := repo.releaseCommit(t.Context(), &c)
				if err != nil || got != sha {
					t.Fatalf("prepare from shallow checkout: %q, %v", got, err)
				}
				if err := repo.advanceRelease(t.Context(), &c, "release-test"); err != nil {
					t.Fatal(err)
				}
				if got := commitGit(t, bare, "rev-parse", "release-test"); got != next {
					t.Fatalf("retry replaced tip %s with %s", next, got)
				}
			})
			t.Run("rejects symlink notes", func(t *testing.T) {
				blob := commitGit(t, src, "rev-parse", parent+":"+path)
				commitGit(t, src, "update-index", "--cacheinfo", "120000,"+blob+","+path)
				commitGit(t, src, "commit", "-qm", "Use symlink")
				bad := c
				bad.sha = commitGit(t, src, "rev-parse", "HEAD")
				if _, err := repo.releaseCommit(t.Context(), &bad); err == nil {
					t.Fatal("replaced symlink")
				}
			})
		})
	}
}

func TestCommitterTime(t *testing.T) {
	t.Parallel()

	const head = "tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\nauthor A <a@example.com> 1 +0000\n"
	t.Run("valid", func(t *testing.T) {
		t.Parallel()

		// A signature header follows the committer, and the message repeats the prefix.
		raw := head + "committer C <c@example.com> 1700000000 -0700\ngpgsig -----BEGIN-----\n x\n\ncommitter X <x> 1 +0000\n"
		if got, err := committerTime([]byte(raw)); err != nil || got != "1700000000" {
			t.Fatalf("got %q, %v", got, err)
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()

		for _, raw := range []string{head + "\ncommitter C <c> 1 +0000\n", head + "committer C <c> soon +0000\n", head + "committer C <c> 1\n"} {
			if got, err := committerTime([]byte(raw)); err == nil {
				t.Fatalf("%q: got %q", raw, got)
			}
		}
	})
}

// commitGit runs a fixture git command. Automatic maintenance is off: each run
// costs a process, which is slow on macOS.
func commitGit(t *testing.T, dir string, args ...string) string {
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(gitEnvironment(), "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=maintenance.auto", "GIT_CONFIG_VALUE_0=false")
	data, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s: %v", args, data, err)
	}
	return string(bytes.TrimSuffix(data, []byte{'\n'}))
}

// disableMaintenance turns off the automatic maintenance that receive-pack
// starts in the bare repository gitDir after each push, including pushes by
// the code under test, whose environment commitGit does not control.
func disableMaintenance(t *testing.T, gitDir string) {
	f, err := os.OpenFile(filepath.Join(gitDir, "config"), os.O_APPEND|os.O_WRONLY, 0) // #nosec G304 -- A fixture repository.
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("[maintenance]\n\tauto = false\n")
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
}
