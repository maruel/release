# Pending release notes

- `release preview` proposes the next version when no version is passed, printing it in the pinned start command. A `## Breaking changes` section in the pending notes moves the proposal to the next minor on a v0 baseline or the next major above it.
- The tool calls the GitHub API directly. The GitHub CLI is optional: the token comes from `GH_TOKEN`, `GITHUB_TOKEN`, `gh auth token` or the HTTPS credential stored by Git. Publication still pushes through `gh auth git-credential`. Reads and asset uploads retry a transient server error, or a 429 that asks for a short wait.
- Git output no longer interleaves with the tool's own: a failed Git command reports Git's message in the error, and a successful push prints nothing.
