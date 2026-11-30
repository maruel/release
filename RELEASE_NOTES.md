# Pending release notes

- Module release workflows can pass `--require-ci <workflow-file>` to
  `publish-module` to reuse push CI for the selected commit. Publication waits
  for running CI and stops if the required run is missing or unsuccessful.
