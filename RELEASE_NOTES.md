# Pending release notes

## Features

- Run `release check` to validate local edits to `RELEASE_NOTES.md` offline. Formatting errors identify the file and line. The check accepts the title-only template left by a release.
- Releases now reset the pending notes in a dedicated commit. The tag and binary downloads use that commit, and the GitHub release body comes from its parent. Find the shipped documentation checklist with `git show 'vX.Y.Z^:RELEASE_NOTES.md'`.
- Preview, start and the standalone `check-ci` command require the selected commit to be the remote default-branch tip. If another push lands before the cleanup, preview the new tip. The tool also reports malformed notes before dispatch, including duplicate or empty sections and incorrectly named documentation queues.

## Upgrading

- Give the publishing workflow permission to push the cleanup commit to the default branch. Module workflows must supply `--require-ci`. Binary workflows must run `prepare` before packaging, build and sign the SHA it prints, and pass that SHA to `publish-assets --release-commit`.
