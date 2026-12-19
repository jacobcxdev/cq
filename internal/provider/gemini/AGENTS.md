<!-- Parent: ../../AGENTS.md -->

# provider/gemini

Single-account Gemini provider. The official Antigravity CLI owns authentication,
project selection, and token refresh. CQ owns the connection setting and its normal quota cache.

- Fetch quota with `agy usage --json`. Never read or export Antigravity credentials,
  embed an OAuth client secret, or call private quota endpoints.
- Use `Disconnected` before discovery and `Executable` to locate the CLI. Keep
  the default connected when the CQ setting is absent. Fail closed on errors.
- Keep the command non-interactive and bound its runtime and output. Do not
  print command output, transport errors, or account data in diagnostics.
- Map `gemini-5h` to `5h` and `gemini-weekly` to `7d`. Ignore `3p-*` buckets.
- Inject command results in tests. Account listing may launch the CLI. Avoid
  implementing the runner's local discovery interface on this network-backed provider.
