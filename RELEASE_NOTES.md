# Pending release notes

- Use `release publish-assets` in binary release workflows to stage archives,
  signed packages and their checksums as a draft. The publisher verifies
  GitHub’s SHA-256 digests before creating the public release and tag. Retrying
  with the same staged files resumes missing uploads.
- Run `release check-ci` before signing to validate the candidate and wait
  for its push CI using a read-only token.
- Run `release start vX.Y.Z` to release the current default-branch tip on
  `origin`. Pass `--commit` to select a specific published commit.
