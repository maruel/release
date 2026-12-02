# Pending release notes

- Release from a repository that uses SHA-256 object names. Commits were rejected as "unexpected commit" because only 40-digit SHA-1 names were accepted.
- `release preview` omits the expected downloads section when the previous release has no uploaded assets.
- Find a completed push CI run that GitHub's filtered run search has not indexed yet. A release failed with "no ci.yml push CI run …: context deadline exceeded" although the run had passed; a missing run now reports the branch to push and the workflow page to check.
