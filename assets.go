package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
)

const checksumFile = "checksums.txt"

// Asset names are flat, dot-separated ASCII components.
var assetName = regexp.MustCompile(`^[a-zA-Z0-9_-]+(\.[a-zA-Z0-9_-]+)*$`)

type githubAsset struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

type assetBundle struct {
	dir   string
	files map[string]githubAsset
}

// loadAssets checks every staged file before any GitHub write. The product
// workflow owns the expected distribution list and supplies an immutable directory.
func loadAssets(dir string) (*assetBundle, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	a := &assetBundle{dir: dir, files: make(map[string]githubAsset, len(entries))}
	var expected map[string]string
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !assetName.MatchString(name) {
			return nil, fmt.Errorf("expected a regular file with a portable asset name, got %q", name)
		}
		f, err := os.OpenInRoot(dir, name)
		if err != nil {
			return nil, err
		}
		hash := sha256.New()
		var size int64
		if name == checksumFile {
			expected, err = readChecksums(io.TeeReader(f, hash))
			if err == nil {
				size, err = f.Seek(0, io.SeekCurrent)
			}
		} else {
			size, err = io.Copy(hash, f)
		}
		if err := errors.Join(err, f.Close()); err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		a.files[name] = githubAsset{Name: name, Digest: "sha256:" + hex.EncodeToString(hash.Sum(nil)), Size: size}
	}
	if len(expected) == 0 {
		return nil, fmt.Errorf("expected %s with at least one download", checksumFile)
	}
	for name, digest := range expected {
		if file, ok := a.files[name]; !ok || file.Digest != "sha256:"+digest {
			return nil, fmt.Errorf("%s lists a missing or mismatched file %q", checksumFile, name)
		}
	}
	if len(a.files) != len(expected)+1 {
		return nil, fmt.Errorf("staging directory has files not listed in %s", checksumFile)
	}
	return a, nil
}

func (a *assetBundle) missing(remote []githubAsset) ([]string, error) {
	left := maps.Clone(a.files)
	for i := range remote {
		got := &remote[i]
		want, ok := left[got.Name]
		if !ok {
			return nil, fmt.Errorf("unexpected or duplicate remote asset %q", got.Name)
		}
		if got.State != "uploaded" || got.Size != want.Size || got.Digest != want.Digest {
			return nil, fmt.Errorf("remote asset %q conflicts with staged file: state %q, size %d, digest %q", got.Name, got.State, got.Size, got.Digest)
		}
		delete(left, got.Name)
	}
	return slices.Sorted(maps.Keys(left)), nil
}

func (a *assetBundle) upload(ctx context.Context, repo, version string, names []string) error {
	args := append([]string{"release", "upload", "--repo", repo, "--", version}, names...)
	cmd := exec.CommandContext(ctx, "gh", args...) // #nosec G204 G702 -- gh receives validated asset basenames after --.
	// gh interprets '#' as an asset label and expands globs. Pass only the
	// validated basenames, even if the staging directory contains those bytes.
	cmd.Dir = a.dir
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func readChecksums(r io.Reader) (map[string]string, error) {
	expected := map[string]string{}
	s := bufio.NewScanner(r)
	for s.Scan() {
		line := s.Text()
		const n = sha256.Size * 2
		if len(line) <= n+2 || line[n] != ' ' || (line[n+1] != ' ' && line[n+1] != '*') {
			return nil, errors.New("expected a sha256sum line")
		}
		digest, name := line[:n], line[n+2:]
		if _, err := hex.DecodeString(digest); err != nil {
			return nil, fmt.Errorf("invalid SHA-256 for %q: %w", name, err)
		}
		if name == checksumFile || !assetName.MatchString(name) || expected[name] != "" {
			return nil, fmt.Errorf("invalid or repeated asset name %q", name)
		}
		expected[name] = strings.ToLower(digest)
	}
	return expected, s.Err()
}
