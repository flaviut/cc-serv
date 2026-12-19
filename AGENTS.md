# cc-serv

## Development commands

- `nix develop -c go build ./...` — compile without packaging.
- `nix develop -c go vet ./...` — static checks.
- `nix build` — build `result/bin/cc-serv` with bubblewrap on its `PATH`. Use this binary for integration checks.

## Recurring pitfalls

- **A passing build doesn't prove remote compilation.** Rebuild one affected object with its real flags and environment. Rule out ccache hits and local fallback.
- **Low worker CPU doesn't tell you why it's idle.** Sample both hosts during a short build. Find where jobs wait before changing parallelism or dispatch.
- **Input discovery can starve workers.** Keep include scans bounded. Don't replace them with local preprocessing or per-job tree copies.
- **Matching compilers don't guarantee matching headers.** Check the missing header's exact path on the worker. Snapshots exclude `/nix/store`; sync project dependencies separately.
- **Copying a build doesn't activate it.** Deploy with `nix copy`. Check which binary each service is running, not just where `result` points.
