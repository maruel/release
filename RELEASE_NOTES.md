# Pending release notes

- Products can call the reusable workflow
  `maruel/release/.github/workflows/release.yml` from their `release-start.yml`
  instead of copying the build and publish jobs. It runs the tool at the
  workflow's pinned commit; the caller supplies its push CI workflow, its
  packaging command and that command's setup. See the README's adoption
  section.
- `release start` reads `release-start.yml` on the default branch and refuses
  to dispatch when it lacks an input the command would send, such as
  `allow-cancelled`, naming the input to add. `release preview` prints the
  push CI workflow that the file passes to the shared workflow as
  `require-ci`.
- `release preview` also reports the candidate's push CI run without waiting:
  missing, in progress, succeeded, failed, or failed only through cancelled
  jobs. In the last case it lists the cancelled jobs and the printed start
  command includes `--allow-cancelled`.
