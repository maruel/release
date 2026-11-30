# Pending release notes

- Preview and start catch versions already used by a Git tag or GitHub release, including drafts. In modules that pin the tool, preview prints the matching `go tool release start` command.
- Starting immediately after a push gives GitHub a minute to register CI. The release then waits up to an hour for the reviewed commit’s default-branch push run.
