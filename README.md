# release

Preview a GitHub release from the product checkout. Choose the version yourself.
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

The displayed `release start` command records the proposed handoff for the
pinned commit. Publishing support is planned.

## Development

Run `make verify` for the Go and GitHub Actions lint checks and `make test` for the CLI tests.
The first lint run uses the golangci-lint tool pinned in `go.mod` to build
the checker with `go tool golangci-lint custom`. The checker includes the
`methodfilecheck` and `commentcheck` plugins and is cached under `.cache/`.
Use `make fix` to apply formatting and automatic lint fixes.
