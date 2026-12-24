# Pending release notes

- The shared release workflow runs a product's composite action at
  `.github/actions/release-setup/action.yml`, when present, before the package
  command. It can use any action or shell step, such as `setup-uv`.

## Breaking changes

- The shared release workflow drops its `apt-packages` and `setup-uv` inputs.
  Move that setup into `.github/actions/release-setup/action.yml`, or rely on
  the tools the runner image already has.
