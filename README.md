# release

Preview and start a GitHub release from the product checkout. The preview
proposes the next version; pass `vX.Y.Z` to choose it yourself.
The preview reads the remote repository and leaves the checkout and GitHub unchanged.

## Run a preview

Install with Go:

```sh
go install github.com/maruel/release@latest
```

From a local checkout of this tool, use `go install .` to try that checkout's version.
Run the installed command in the product repository with Git available. The
tool calls the GitHub API with the first token it finds: `GH_TOKEN` or
`GITHUB_TOKEN` (`GH_ENTERPRISE_TOKEN` or `GITHUB_ENTERPRISE_TOKEN` for GitHub
Enterprise Server), `gh auth token`, then the HTTPS credential Git stores for
the host. Preview needs push access so GitHub reports draft releases; start also
needs Actions write access. For a short-lived token, log in once with
`gh auth login --expiring`; `gh auth token` then refreshes it as needed.
Without gh, the missing-token error links to GitHub's token form with those
permissions filled in, or suggests `gh auth token` on another computer.

```sh
release preview
release preview v1.2.0
release preview v1.2.0-rc.1 --commit <reviewed-default-branch-sha>
```

Use a canonical Go version tag with a full major, minor and patch. Prerelease
suffixes such as `-rc.1` are supported.

Without a version, the preview proposes the next release after the highest
published stable tag: the next patch, or the next minor on a `v0` baseline and
the next major above it when the pending notes carry a `## Breaking changes`
section. Prerelease and non-semver tags do not move the baseline. The start
command printed by the preview pins the proposed version.

The tool uses the GitHub repository addressed by the checkout's `origin`.
By default it selects the remote default branch. Use `--branch <name>` to
select another pushed branch. If you supply `--commit`, the SHA must still
be the selected branch’s tip. A moving branch requires a fresh
preview. Local edits do not supply the release notes.

The output includes the candidate SHA, a comparison with GitHub's latest
published stable release, the public release body and any queued guide edits.
For a non-default branch, the comparison uses its previous reachable release.
Expected downloads are estimates from that release's uploaded assets. Archive
names containing `_X.Y.Z_` use the candidate version in the estimate. Confirm
downloads against the candidate's packaging recipe when the target matrix,
naming or signing changes. A repository's first release has no asset baseline.

## Write the notes

Start the root `RELEASE_NOTES.md` with `# Pending release notes` or
`# Pending <project> release notes`. Add public Markdown below the title.
A short list or paragraph is sufficient. For longer releases, use unique,
nonempty sections with plain-text `##` headings.

Preview and publication append a **Full Changelog** link to the public body when
an earlier release is available. The link compares the highest lower published
Go version (including prereleases) in the reviewed commit’s history to the new tag.

Products that publish live guides can end with `## Documentation updates`
and the queued edits. Use that exact heading so the tool can exclude the
queue from the GitHub release body. A `## Breaking changes` section keeps its
place in the public body and moves a proposed version to the next minor or
major. A file containing only its title is the
empty template. Releasing requires at least one public note.

Run `release check` from the product root to validate the working copy offline.
It accepts the empty template and reports the file and line of a formatting
error. In projects that pin the tool, use `go tool release check` in
`make verify`.

## Start the release

To release the current tip of the default branch on `origin`, run:

```sh
release start v1.2.0
```

For a fix to an older release, push the fix and its pending notes on a branch
based on the latest patch in that release line. For example, if `v1.3.0` is
already out and `v1.2.3` is the last 1.2 release, preview the fix with:

```sh
release preview v1.2.4 --branch fix-timeout
```

Any pushed branch name works. Its push must run the CI workflow named by
`require-ci` in the default branch's release workflow. When branching from
an old tag, bring over any CI rename or required checks before pushing the
candidate. Keep the branch until publication finishes.
An older version requires an explicitly selected non-default branch. Its
history must include the latest stable patch in the requested major/minor
line and exclude newer published versions. The newer stable release keeps
its GitHub Latest designation. Every forward release must include the current stable tag. If a hotfix
becomes Latest, merge it back before the next default-branch release.

To release the exact commit you previewed, use the pinned command printed by
the preview:

```sh
release start v1.2.0 --commit <reviewed-default-branch-sha>
```

Preview and start both reject a version that already has a Git tag or GitHub release, including a draft.
In a module that declares the tool, preview prints a pinned `go tool release start` command.
The start command checks the public notes and dispatches
`.github/workflows/release-start.yml` on the remote default branch. The workflow
receives `version`, `commit` and, for a non-default branch, `branch`. Open the returned run URL to
follow the checks and publication. If dispatch fails or the connection drops,
check the repository’s Actions runs before starting another one.

When push CI is red only because GitHub cancelled jobs, for example a
`macos-latest` job that no hosted runner picked up, add `--allow-cancelled`
to the start command. The run then passes if at least one job succeeded and
every other job was cancelled. A failed or timed-out job still blocks. The
log lists each cancelled job.

To check release readiness on its own, run `release check-ci vX.Y.Z --commit
<SHA> --require-ci <workflow>`. Pass the same `--branch` when checking a fix.
It verifies the selected tip, notes, module path and CI without creating the local Git objects used for packaging.

## Adopt the release workflow

Call [the shared workflow](.github/workflows/release.yml) from
`.github/workflows/release-start.yml` on the default branch. Pin it to a
release tag or a full commit SHA; that commit also selects the tool version
that runs in CI. The caller declares the dispatch inputs and grants the
permission ceiling. The shared workflow reads the inputs, refuses forks and
non-default-branch runs, and passes `--allow-cancelled` through.

```yaml
name: Release
run-name: Release ${{ inputs.version }} at ${{ inputs.commit }}
on:
  workflow_dispatch:
    inputs:
      version:
        description: Version tag selected by release preview
        required: true
        type: string
      commit:
        description: Full tip SHA of the selected branch from release preview
        required: true
        type: string
      allow-cancelled:
        description: Accept push CI whose unsuccessful jobs were all cancelled
        type: boolean
        default: false
      branch:
        description: Pushed branch selected by release preview (defaults to the repository default branch)
        type: string
concurrency:
  group: release-start-${{ inputs.version }}
  cancel-in-progress: false
permissions:
  contents: read
jobs:
  release:
    permissions:
      actions: read
      contents: write
    uses: maruel/release/.github/workflows/release.yml@vX.Y.Z
    with:
      repository: owner/product
      require-ci: ci.yml
      # Omit to release without downloads.
      package: scripts/package_release.sh
```

Preview and start read this file from the default branch. Preview prints its
`require-ci` workflow and the state of the candidate's push run without
waiting for it. When the run failed only through cancelled jobs, preview lists
them and adds `--allow-cancelled` to the start command. Start refuses to dispatch when the file lacks an input
it would send: `branch` for a non-default branch, `allow-cancelled` with
`--allow-cancelled`. The `require-ci` workflow must run on pushes to every
branch you release from. Allow the workflow identity to update that branch.

The tool checks the root module path and allows a minute for the selected branch’s
push CI run to appear on the reviewed commit. Once visible, the run has up to an
hour to succeed. It creates a child named `Release vX.Y.Z`
that changes only `RELEASE_NOTES.md`, retaining its title. It pushes that
child only if the selected branch still points at the reviewed commit. GitHub
publishes the tag on the child using the public notes from its parent. The
website checklist remains accessible after publication:

```sh
git show 'vX.Y.Z^:RELEASE_NOTES.md'
```

## Publish binary downloads

Set `package` to publish downloads. The read-only build job runs `prepare`,
then runs the command from the default-branch checkout as
`<package> VERSION RELEASE_SHA OUTPUT_DIR`. The command is split on
whitespace and runs without a shell, for example
`scripts/package_release.py`. Prefer tools the runner image already has. When
the command needs more, add a composite action at
`.github/actions/release-setup/action.yml`; the build job runs it first, from
the same checkout and with the same read-only token:

```yaml
name: Release setup
runs:
  using: composite
  steps:
    - uses: astral-sh/setup-uv@1c37ad07a6a961277cf70c0d37d6f313000f5884 # v10.3.0
      with:
        enable-cache: false
```

`RELEASE_SHA` is the cleanup commit, available locally, including to a
local packaging clone. Tag it privately and stamp the binaries before
signing. Create `OUTPUT_DIR` as a flat directory with all signed and unsigned
downloads and a `checksums.txt` in `sha256sum` format that lists each of them.
List the expected names explicitly so that a missing download fails the
build. Use portable basenames with ASCII letters, digits, underscores,
hyphens and single dots between components.

The publish job reconstructs the child, checks it against the SHA supplied by
the build, validates the staged assets and rechecks the parent's CI. It then
pushes the cleanup commit, stages the checksum list and downloads in a draft,
and verifies GitHub’s file names, sizes and SHA-256 digests before publishing
the release and tag. A build or signing failure leaves the remote untouched.

If the branch moves before the cleanup push, preview its new tip and start
again. If publication fails **after** that push, rerun the failed publish job
in the same Actions run within a day, while the build artifact remains. It
uses the original parent, child and staged bytes, even if new changes have
since landed on top of the cleanup. Conflicting drafts, tags or uploaded
assets require maintainer intervention.

## Releasing this CLI

Record user-visible changes in `RELEASE_NOTES.md`. Preview the chosen version
and run the printed start command. The release workflow calls the shared
workflow by local path, so CI builds the publisher from the dispatched
default-branch commit.
