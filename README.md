# release

Preview and start a GitHub release from the product checkout. Choose the version yourself.
The preview reads the remote repository and leaves the checkout and GitHub unchanged.

## Run a preview

Install with Go:

```sh
go install github.com/maruel/release@latest
```

From a local checkout of this tool, use `go install .` to try that checkout's version.
Run the installed command in the product repository with Git and an authenticated GitHub CLI available.

```sh
release preview v1.2.0
release preview v1.2.0-rc.1 --commit <full-published-commit-sha>
```

Use a canonical Go version tag with a full major, minor and patch. Prerelease
suffixes such as `-rc.1` are supported.

The tool uses the GitHub repository addressed by the checkout's `origin`.
By default it resolves the remote default branch to a commit once. An explicit
commit must belong to the history of a branch or tag on that remote. Local working files and local branch tips never
supply the notes.

The output includes the candidate SHA, a comparison with GitHub's latest
published stable release, the public release body and any queued guide edits.
Expected downloads are estimates from that release's uploaded assets. Archive
names containing `_X.Y.Z_` use the candidate version in the estimate. Confirm
downloads against the candidate's packaging recipe when the target matrix,
naming or signing changes. A repository's first release has no asset baseline.

## Write the notes

Put `RELEASE_NOTES.md` at the product root. Begin with an ATX heading starting
with `# Pending `, for example `# Pending product release notes`. The preview
omits that first heading and keeps other headings as public Markdown. Products with a separate live documentation site can
end with `## Documentation updates` followed by the pages and edits to
publish after release. A preview requires public content.

## Start the release

To release the current tip of the default branch on `origin`, run:

```sh
release start v1.2.0
```

The CLI resolves the branch once and dispatches that exact SHA. To release a
commit you already previewed, use the pinned command printed by the preview:

```sh
release start v1.2.0 --commit <full-published-commit-sha>
```

The command checks the public notes and dispatches
`.github/workflows/release-start.yml` on the remote default branch. The workflow
receives two string inputs, `version` and `commit`. Open the returned run URL to
follow the checks and publication. If dispatch fails or the connection drops,
check the repository’s Actions runs before starting another one.

## Adopt the module workflow

Use [this repository’s workflow](.github/workflows/release-start.yml) as an example.
Put the workflow on the product’s default branch and give the caller permission
to dispatch Actions. Run the pinned release tool from a trusted checkout of
the product. Grant the publishing job `actions: read` and `contents: write`.
Pass the filename of the product’s push CI workflow:

```sh
release publish-module "$VERSION" --commit "$COMMIT" --require-ci check.yml
```

With `--require-ci`, the publisher checks the root module path at the selected commit
against the repository and version before creating a release or publishing a draft.
It looks up the latest push run of the named workflow for that exact commit. A successful
run permits publication. A pending run is polled for up to an hour. A missing
run or an unsuccessful conclusion stops publication. The same gate applies to
manual dispatches in the Actions UI. Workflows that run their own checks can
continue to invoke `publish-module` without `--require-ci`.

Keep candidate code out of the write-enabled job and serialize releases of the
same version. The tool reads the public notes at the selected commit. A Go module
has no uploaded downloads to stage, so one GitHub publication request creates
the release and tag. The tool then verifies the published notes, prerelease
status, empty asset list and tag target. Rerunning the workflow recognizes a
matching release and can finish a matching draft. Resolve any conflicting tag,
draft or public release before retrying.

## Publish binary downloads

Before signing or notarizing a build, validate the candidate, notes, module
path and push CI with a read-only job:

```sh
release check-ci "$VERSION" --commit "$COMMIT" --require-ci test.yml
```

The product workflow builds the selected commit, signs and notarizes any
required packages, and checks its expected filenames before it hands the final
files to the publish job. Put them in one flat directory alongside a
`checksums.txt` with one SHA-256 line per download in `sha256sum` format.
Use portable asset basenames with ASCII letters, digits, underscores, hyphens
and single dots between components. Run the pinned
publisher from the trusted workflow checkout:

```sh
release publish-assets "$VERSION" --commit "$COMMIT" --require-ci test.yml --assets dist
```

The publisher validates the complete directory and checks the same push CI
and module path as the gated module workflow. It creates a draft targeting the
selected commit, uploads the checksum file first, then uploads the downloads.
This records the expected bytes of every download, including any still missing
when an upload is interrupted.
It checks GitHub’s uploaded file names, sizes and SHA-256 digests before
publishing and verifies the release and tag afterwards. Keep the original
staged files for retries, particularly when signatures contain timestamps.
A retry can upload missing files to a matching draft or recognize a completed
release. Conflicting drafts, tags and assets require maintainer intervention.

## Releasing this CLI

Record user-visible changes in `RELEASE_NOTES.md` as they land. To cut a release,
preview the chosen version and run the printed start command. The workflow runs the CLI from the exact default-branch commit selected by
GitHub for the dispatch. After publication, clear
the shipped entries and retain any newer notes.

## Development

Run `make verify` for the Go and GitHub Actions lint checks and `make test` for the CLI tests.
The first lint run uses the golangci-lint tool pinned in `go.mod` to build
the checker with `go tool golangci-lint custom`. The checker includes the
`methodfilecheck` and `commentcheck` plugins and is cached under `.cache/`.
Use `make fix` to apply formatting and automatic lint fixes.
