package main

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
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

// maxUploads bounds the concurrent asset uploads.
const maxUploads = 8

// upload sends the named staged files, already validated by loadAssets, to a
// draft. Workers take the largest remaining file first, so the longest
// transfers start earliest. A failure lets the other uploads finish; the caller
// rereads the draft to learn which assets landed.
func (a *assetBundle) upload(ctx context.Context, gh *githubClient, uploadURL string, names []string) error {
	queue := make(chan string, len(names))
	for _, name := range slices.SortedFunc(slices.Values(names), func(x, y string) int {
		return cmp.Or(cmp.Compare(a.files[y].Size, a.files[x].Size), strings.Compare(x, y))
	}) {
		queue <- name
	}
	close(queue)
	errs := make(chan error, len(names))
	var wg sync.WaitGroup
	for range min(maxUploads, len(names)) {
		wg.Go(func() {
			for name := range queue {
				errs <- a.uploadFile(ctx, gh, uploadURL, name)
			}
		})
	}
	wg.Wait()
	close(errs)
	var all []error
	for err := range errs {
		all = append(all, err)
	}
	return errors.Join(all...)
}

func (a *assetBundle) uploadFile(ctx context.Context, gh *githubClient, uploadURL, name string) error {
	f, err := os.OpenInRoot(a.dir, name)
	if err != nil {
		return err
	}
	err = gh.upload(ctx, uploadURL, name, f, a.files[name].Size)
	if err := errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("upload %s: %w", name, err)
	}
	return nil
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
