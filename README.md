# msw

Declarative workstation configuration in the style of Terraform: YAML specs composed from layers, a three-way plan (spec, state, live system), targeted apply, a state file per machine, and a generation history with rollback.

Modules: system settings, repos, system packages (apt, dnf), Homebrew, Flatpak, release downloads, git clones, users, files, partial file edits, services, GNOME dconf and scripts. Secrets come from SOPS, pass or passage.

The design is in [docs/plan.md](docs/plan.md); module reference in [docs/modules.md](docs/modules.md).

## Build

```bash
just build          # bin/msw for this machine
just build-all      # static linux/darwin amd64/arm64 binaries in dist/
just test           # unit and command tests
just lint           # gofmt, go vet, golangci-lint (if installed), yamllint
just itest-debian   # integration tests in a podman container (also itest-fedora)
```

`go build -tags nosopslib` drops the in-process SOPS library (about 30 MB) and uses the `sops` CLI instead.

## Quick start

```bash
msw init ~/workstation          # scaffold a spec repo for this machine
cd ~/workstation
msw import -o layers/imported.yaml   # current packages as a layer, then include it
msw plan                        # adopt-only on a machine that already matches
msw apply
```

Spec discovery: `-s <path|url>`, `MSW_SPEC`, `specs.<hostname>` in `~/.config/msw/config.yaml`, the `machines` entry for the hostname in `msw.yaml` (may be SOPS-encrypted), `<repo>/<hostname>.yaml` (`repo:` in that file), then `./<hostname>.yaml`.

Full user guide: [docs/guide.md](docs/guide.md).

## Commands

| Command | Purpose |
|---|---|
| `plan [selectors] [--out f]` | show changes; `--diff` adds file content diffs, `--detailed-exitcode` exits 2 when there are any |
| `apply [selectors\|plan.yaml]` | converge; `-y` for auto mode, `--update` upgrades first |
| `check`, `refresh` | drift check (exit 2), sync state with the live system |
| `update` | upgrade packages, respecting pins and holds; newer releases for `latest` downloads, fast-forward branch clones |
| `generations list\|show\|diff\|export\|rm\|prune`, `rollback [n]` | history of applies; `--generation n` on `plan`, `apply`, `check` |
| `graph [--dot]` | dependency graph |
| `state list\|show\|rm\|mv\|import\|export\|encrypt\|decrypt\|rotate` | state file maintenance |
| `validate`, `render [--explain]`, `fmt [--check]`, `schema` | authoring |
| `decrypt`, `secret encrypt\|edit\|set\|rotate\|updatekeys\|list\|check` | SOPS secrets |
| `files diff\|pull\|add`, `record dconf`, `spec list\|new\|edit\|tree\|mv`, `cache list\|clean` | helpers |
| `config show\|get\|set\|path\|validate`, `doctor`, `facts` | settings and diagnostics |
| `import`, `bootstrap`, `destroy`, `init`, `completion`, `version` | onboarding, teardown, misc |

Selectors: a module (`packages`, `packages.brew`), an address (`services:keyd`) or a glob (`dconf:/org/gnome/*`). `-x <selector>` skips.

Exit codes: 0 success, 1 error, 2 changes or drift, 3 blocked by a safety rail.
