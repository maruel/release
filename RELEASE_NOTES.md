# Pending release notes

Install the CLI with `go install github.com/maruel/release@v0.1.0`. Run it from
the product checkout with Git and an authenticated GitHub CLI.

- `release preview vX.Y.Z` shows the selected commit, the public release notes,
  any queued documentation updates, and the downloads expected from the previous release.
- `release start vX.Y.Z --commit <sha>` dispatches the product's release workflow
  for the commit you reviewed and prints the GitHub Actions run URL.
- Go modules can use `release publish-module` in CI to publish their notes and tag
  after verification. A retry recognizes a matching release and flags conflicts.
