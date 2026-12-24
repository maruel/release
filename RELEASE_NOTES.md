# Pending release notes

- Building now requires Go 1.27.5 or later.
- `release start --allow-cancelled` releases a commit whose push CI failed only
  because jobs were cancelled, such as a job that no hosted runner picked up.
  `check-ci`, `prepare` and `publish-*` take the same flag. Release workflows
  need a boolean `allow-cancelled` dispatch input to use it.
