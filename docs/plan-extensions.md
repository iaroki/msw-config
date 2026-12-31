# msw extensions: scripts, downloads, git, edits, files add, dconf record/import, generations, pass/passage

## Context

msw is solid at packages, files, dconf, services and users. Anything outside those areas still needs bash, and that is the main reason to keep a second tool next to it. This round adds the escape hatch and the missing building blocks:

- `scripts`: commands with idempotence guards.
- `downloads`: GitHub releases or plain URLs.
- `git`: clones.
- `edits`: key-level and block-level edits of files msw does not own.
- `msw files add`, `msw record dconf` and dconf in `msw import`, so onboarding is fast.
- Generations with history, diff and rollback.
- `pass` / `passage` as secret sources.

Decisions:

- **Generations** are self-contained, content-addressed snapshots of every input. They do not depend on git.
- **Edit formats:** `ini`, `kv`, `toml`, `json` (JSONC tolerant). Lines and blocks work on any text file. YAML is not included.
- **Downloads without a checksum** install with a notice and record the sha256. `downloads.require_checksum: true` turns this into an error.
- **git removal** deletes the clone only if msw created it and it has no local changes or unpushed commits. Otherwise msw forgets it with a note.


**Review.** A review against the code raised 20 findings, each verified at the cited file:line. All are folded in and marked "review #N":
- Upgrade state persistence.
- Graph-wave ordering for scripts.
- How guards and `watch` interact.
- dconf validation fallback.
- SOPS write refusal.
- Entry-level merge.
- A generic unknown-secret rule.
- Lazy `pass` resolution.
- `secret check`.
- Rollback session wiring and fidelity.
- Generation encryption, locking and `spec mv`.
- Privilege and doctor.
- Edits on symlinks.
- Dest containment.
- Edit addresses.
- sshd semantics.
- Runner locale and redaction.
- Downloads transport, state size and downgrade.
- Smaller items.

---

## P0 groundwork (shared by everything below)

### P0.1 `internal/modules/fsx`: shared filesystem helpers
Move only the primitives out of `internal/modules/files/fs.go` and `source.go` into the new package `fsx`, exported:
- `liveFile` becomes `fsx.File`.
- `inspect` and `inspectSudo` become `Inspector.Inspect(ctx, rt, path, system, content)`, keeping the uid/gid name cache.
- `sudoOut`, `sudo`, `writeAtomic`, `expandHome`, `cleanDest`, `fmtMode`, `fileMode`, `unixMode`, `sha`.
- A new `WriteSystem(ctx, rt, path, data, mode, owner, group)` with the `install -D` / BSD branch.

The files-specific `writeSystem` and `remove` methods stay in `files` and call the primitives (review #20). The files tests are external (`package files_test`) and must pass unchanged. `downloads`, `edits` and `files add` reuse the same helpers.

### P0.2 `internal/archive`: hardened extraction
Generalize `internal/source/extract.go` into `archive.Extract(r io.Reader, name, dst string, opts Options)`.

- Formats by suffix or sniffing:
  - Native Go: `.tar.gz`/`.tgz`, `.tar.bz2`/`.tbz2`, `.tar`, `.zip`, `.gz` (single file), or a raw file.
  - `.tar.xz`/`.txz`/`.tar.zst`/`.tzst`: extracted by the `tar` CLI into a private temp dir, then checked with the same `checkTree` and `checkLinks`. No new Go dependencies.
- `Options{StripTop bool, MaxBytes, MaxFiles}`. Existing rules stay: no absolute paths, no `..`, no symlinks leaving `dst`, size and entry limits.
- `internal/source` keeps a thin wrapper with `StripTop: true` and the same limits, so its tests prove nothing regressed.
- Zip gets the same checks: path, symlink (mode bit), size and count.

### P0.3 Spec plumbing (`internal/spec`)
- **`types.go`:** add `Scripts map[string]Script`, `Downloads map[string]Download`, `Git map[string]GitRepo` and `Edits map[string]Edit`. Each struct gets a `Pos` field and the scalar shorthands listed in each feature section, through `UnmarshalYTree`.
- **`Secrets`** becomes `map[string]Secret`, where `Secret{Value string; Pass, Passage string; Line int; Field string; Pos}`. It decodes from a scalar (plain or SOPS, as today) or from a map. New method `(*Spec).SecretValue(name) (string, error)` resolves lazily through the loader's cached resolver. `files` `render` and `maskTemplate` use it instead of `rt.Spec.Secrets[n]` (`files/source.go:320`, `files/mask.go:33`).
- **`merge.go`:**
  - Add `scripts`, `downloads`, `git` and `edits` to `BlockKeys`.
  - Add `{"scripts"}`, `{"downloads"}`, `{"git"}` and `{"edits"}` to the `filterMap` sections in `filterTree`, so `when:` works per entry.
  - In `filterTree`, resolve `scripts.*.run_file` and every `scripts.*.watch[]` item with `resolveSource` relative to the declaring file. Rewrite the value to `loc.Display` and register it in `sources`. This mirrors files keys and works inside remote snapshots.
  - **Entry-level replace (review #6).** In `mergeMap`, entries at `secrets.*`, `scripts.*`, `downloads.*` and `git.*` replace as a whole instead of deep-merging, so a layer `{pass, line}` plus a spec `{passage}` never becomes an invalid mix. `interp` already takes the winning node, so both paths agree. `edits.*` entries keep merging per dest: `set` deep-merges, `blocks` merges by name, and `unionLists` gains `edits.*.lines`, `edits.*.unset` and `scripts.*.watch`.
- **`interp.go`:** a secrets entry may be a map. The `secret.` lookup resolves refs through `Options.SecretResolver` with a per-load cache, so a referenced entry runs `pass` once.
  - **When resolution happens (review #8).** The session passes a resolver only for commands that need real values: plan, apply, check, rollback, destroy, update, `decrypt`, `render --decrypt`, and `files diff` when a template uses secrets. Every other command (validate, graph, render, secret list, doctor, import, fmt) gets the placeholder `ENC[msw:unresolved:<backend>]` with no prompt. With `secrets.enabled: false` there is never a call.
  - A resolver decryption failure gives `ENC[msw:unavailable:<backend>]`.
- **Unknown sensitive values, generic (review #7).** `finish` records `Spec.UnknownPaths`: the tree paths whose sensitive value starts with `ENC[`. `Spec.HasUnknown(prefix...)` exposes them.
  - The repos module (`auth`) and scripts (`env`) set `Desired.Unknown` from it. Files already handles content and templates.
  - The engine planner treats any `Desired.Unknown` the same way: a noop "unknown (cannot decrypt), skipped" under `--skip-sensitive` or `on_missing_key: skip`, else a plan error. A placeholder never reaches a repo password, an env var or a file. This also closes the existing gap for partially encrypted SOPS specs without their key.
- **`validate.go`:**
  - Per-feature rules (listed below).
  - `sensitiveAllowed` gains `{"scripts","*","env","*"}` and `{"secrets","*","*"}`. The second is needed because a ref inside a `*.sops.yaml` gets its path encrypted by init's `encrypted_regex` (review #9).
  - It also gains the edits value paths: any leaf under `edits.*.set`, `edits.*.blocks.*` and `edits.*.lines.*` (including `.line`). A prefix match is needed because `set` is nested. `match`, `format`, `separator` and the other option fields stay non-sensitive.
  - `CheckEncrypted` and `msw secret check` (`cmd_secret.go:668`) treat pass and passage refs as not plaintext.
  - `checkSensitive` stops warning under the `edits.*.set` prefix, where keys like `PasswordAuthentication` are not secrets (review #17).
  - **Dest overlap (review #15).** Error when a dest is in both `files` and `edits`. Error when a `files`, `edits` or `git` dest is the same as, or inside, a `git` dest or a downloads directory-mode dest, or the reverse.
- **`internal/schema/schema.go`:**
  - Mapper cases for `Script` (string or object), `GitRepo` (string or object) and `Secret` (string or `{pass|passage, line, field}`).
  - `whenField` for `Script`, `Download`, `GitRepo` and `Edit`.
  - Block keys come from `BlockKeys` automatically.

### P0.4 Modules, ranks, config
- **`modules/module.go` ranks:** System, Repos, PackagesSystem, PackagesBrew, PackagesFlatpak, **Downloads, Git**, Users, Files, **Edits**, Services, Dconf, **Scripts**. Scripts run last inside a wave unless `requires:` says otherwise.
- **Upgrades go only through `modules.Upgrader`.** `apply --update` already calls `runUpdate`, so no new option is needed. `managerModules` in `cli/cmd_update.go` gains `downloads` and `git`, and the error text at `cmd_update.go:86` lists them.
  - **Upgrade must persist (review #1).** An Upgrader writes its new state record into `rt.State` itself (not in a dry run). `runUpdate` already saves `s.State` afterwards. Without this, the next apply would see an old version in state and plan a "repair" downgrade.
  - Each new Upgrader exposes `Live.Attrs["version"]` (a release tag, or a short commit for git) so `runUpdate` prints "a -> b".
- **Scripts really run last (review #2).** Waves come from the graph and rank only sorts inside one wave (`graph.go:218-258`), so rank is not enough.
  - New optional interface `modules.RunsLast` and a planner step after all edges exist. For each desired resource of such a module with no explicit `requires:`, add an `Order` edge to every other desired resource, except those that already reach it in the graph. That exception avoids cycles when, for example, a service requires a script.
  - Scripts with `requires:` get exactly those edges (precise control).
- **Privilege (review #13).** `needsPrivilege` (`app/privilege.go`) covers:
  - `edits` with `system` set (a dest outside home).
  - `downloads` with a system dest.
  - `scripts` with `sudo: true` (from `Desired.Attrs` or state).

  `AcquireFor` checks a new optional `modules.NeedsPrivilege(rt) bool` on Upgraders. `doctor` checks git (when `git:` is used), pass and passage (when refs are used), and `tar` with xz/zstd support (when a download needs it).
- **Runner (review #18).**
  - `runner.Cmd.KeepLocale` skips the `LC_ALL=C` override; scripts set it.
  - Streamed output goes through a line-buffered redacting writer (`secrets.RedactWriter`, built in `app` from `Hooks.Redact`). Env secrets echoed by `set -x`, and any other streamed installer output, are masked on the terminal.
- **Options for modules:** `modules.Options.Offline` (from `--offline`), used by downloads and git.
- **`state.Store`:** add a `Raw() []byte` accessor, so a generation can store the state bytes exactly as written.
- **`modules/all`:** register the 4 new modules.
- **`config/config.go` keys:**

  | Key | Type | Scope | Default |
  |---|---|---|---|
  | `generations.enabled` | bool | user | `true` |
  | `generations.keep` | int | user | `30` |
  | `downloads.cache_dir` | string | user | `$XDG_CACHE_HOME/msw/downloads` (`dirDef`) |
  | `downloads.require_checksum` | bool | all | `false` |
  | `dconf.ignore` | list | user, repo | empty; added to the built-in ignore list |

---

## 1. `scripts` module (`internal/modules/scripts`)

```yaml
scripts:
  fc-cache: "fc-cache -f"                  # shorthand: run
  rustup:
    run: |
      curl --proto '=https' -sSf https://sh.rustup.rs | sh -s -- -y --no-modify-path
    creates: "~/.cargo/bin/rustup"
    undo: "~/.cargo/bin/rustup self uninstall -y"
  tpm-plugins:
    run_file: "scripts/tpm-install.sh"     # relative to the declaring file
    watch:
      - "files/tmux/tmux.conf"             # content change re-runs
    unless: "test -d ~/.tmux/plugins/tmux-sensible"
    shell: "bash"                          # default sh
    env:
      GITHUB_TOKEN: "${secret.github_token}"
    sudo: false
    onchange: true                         # default true
    dir: "~/"                              # default: directory of the root spec
    timeout: 600                           # 10m
    requires:
      - "git:~/.tmux/plugins/tpm"
```

- **Address and state.** The address is `scripts:<name>`. State holds:
  - `hash`: sha256 over shell, sudo, body, env names, non-sensitive env values, a keyed HMAC of sensitive values, and `watch` file contents.
  - `undo`, `undo_shell` and `undo_sudo`, so undo can run after the entry is gone.
  - `ran` (RFC3339).
- **Plan rule (review #3).** Guards decide the first run and repairs; changes decide re-runs. This keeps `watch` meaningful next to a guard.

  | Situation | Action |
  |---|---|
  | Not in state, a guard is satisfied | `adopt` "already done (creates exists)"; records the hash |
  | Not in state, no guard or a guard unsatisfied | `create` "run" |
  | In state, a guard is now unsatisfied | `update` "re-run", Drift ("creates missing" or "unless failed") |
  | In state, `hash` changed, `onchange: true` (default) | `update` "re-run: script changed", whatever the guards say |
  | In state, `hash` changed, `onchange: false` | Noop that records the new hash |
  | Otherwise | `noop` |
  | Removed from the spec | `delete` "undo" when state has `undo`, else `forget` |

  - `unless` runs at plan time as `<shell> -c <unless>`, with the entry's sudo setting. The docs say it must be read-only.
- **Ordering.** Scripts implement `modules.RunsLast`. Without `requires:` they run after every other resource in the run; with `requires:` they follow exactly what they list. The examples add `requires:` where they mean it.
- **Apply.**
  1. Write the body to a private temp dir (0700, file 0700) and run `[shell, file]` with `Dir`, `Env`, `Stream: true`, `Mutates: true`, `Timeout` and `Sudo`.
  2. `KeepLocale` is set, and streamed output passes through the redacting writer.
  3. A sensitive env value plus `sudo: true` is a validation error, because `runner.Cmd.Env` reaches argv through env(1).
  4. A sensitive env value that is still `ENC[...]` sets `Desired.Unknown` through `Spec.HasUnknown`; the generic planner rule handles it.
  5. A failure keeps the previous state.
- **Validation:**
  - Exactly one of `run` and `run_file`.
  - `creates` starts with `~/` or `/`.
  - `timeout` is 0 or more.
  - `shell` is not empty.
  - `requires` uses address syntax.
- **Tests (`scripts/module_test.go`):** they use a `runner.Fake` with an `OnFunc("sh")` / `OnFunc("bash")` that reads the script file and simulates side effects, plus a temp home. Cases:
  - First run, then re-apply with no change.
  - Body change re-runs; `onchange: false` does not.
  - `creates` already present adopts; `creates` removed re-runs.
  - `unless` exit 0 and 1.
  - `watch` content change re-runs even when a guard is satisfied.
  - A script without `requires` lands in the last wave after files and packages; with `requires` it follows only those; a service that requires a script gives no cycle.
  - Streamed output with a secret is masked, and `LC_ALL` is not forced.
  - Undo on removal; forget without undo.
  - Dry run.
  - Timeout and dir are passed through.
  - Sensitive env stays out of argv and logs (extend `internal/cli/canary_test.go`).
  - `sudo` combined with sensitive env is a validation error.

## 2. `downloads` module (`internal/modules/downloads`)

```yaml
downloads:
  lazygit:
    github: "jesseduffield/lazygit"
    version: "v0.44.1"                     # default "latest"
    asset: "lazygit_*_Linux_x86_64.tar.gz" # optional glob; default: os/arch heuristics
    extract: "lazygit"                     # glob in the archive; default: a file named <name>
    dest: "~/.local/bin/lazygit"           # default ~/.local/bin/<name>
    sha256: "..."                          # optional, of the downloaded asset
  fira-code:
    url: "https://github.com/ryanoasis/nerd-fonts/releases/download/v3.2.1/FiraCode.zip"
    extract: "*.ttf"
    dest: "~/.local/share/fonts/FiraCode/" # trailing / = directory mode
    on_change: "fc-cache -f"
  nvim:
    github: "neovim/neovim"
    version: "v0.10.2"
    asset: "nvim-linux-x86_64.tar.gz"
    dest: "~/.local/opt/nvim/"             # directory mode strips a single top dir
    links:
      "~/.local/bin/nvim": "bin/nvim"
```

- **Address and state.** The address is `downloads:<name>`.
  - State holds `version`, `url`, `asset`, `asset_sha256`, `dest`, `tree_sha256` (one hash over the sorted relative path and sha pairs), `file_count`, `links`, `backup` (takeover), `system` and `on_change`.
  - **Keep state small (review #19).** The full list of installed files and dirs msw created lives outside the repo, in `<stateDir>/downloads/<backupBase(statePath)>/<name>.yaml` (`kind: "download"`, 0600). The state file in git stays small even for nvim's roughly 2000 files. When that list is missing, removal rebuilds it from the cached asset.
- **Resolve.**
  - A `url` is used as is.
  - `github` + pinned version: `GET /repos/{o}/{r}/releases/tags/{tag}`, tried with and without a `v` prefix.
  - `github` + `latest`: `GET .../releases/latest`, called only when the item is not installed. After that only `msw update` (or `apply --update`) re-resolves it, through Upgrader. Plans use the state version, so they need no network.
  - The token comes from `MSW_GITHUB_TOKEN` / `GITHUB_TOKEN`, as in `internal/source/forge.go`. The API base is a `Mod` field so tests can point it at `httptest`.
- **Asset choice.**
  - With an `asset` glob, it must match exactly one asset.
  - The heuristics match OS aliases (linux; darwin/macos/apple-darwin/osx) and arch aliases (amd64/x86_64/x64; arm64/aarch64).
  - They drop checksum, signature, sbom, `.deb`, `.rpm`, `.apk` and `.pem` files, and prefer tar.gz over zip over raw.
  - An ambiguous match is an error that lists the candidates.
- **Checksum**, first that applies:
  1. `sha256` in the spec.
  2. GitHub's asset `digest`.
  3. A release checksums asset (`checksums.txt`, `*checksums*.txt`, `SHA256SUMS`, `<asset>.sha256`).

  If none applies: a notice when `downloads.require_checksum` is false, else an error. The asset sha is always recorded, and later downloads of the same url (repair, cache miss, rollback) are checked against the recorded `asset_sha256`.
- **Transport.** Downloads use their own HTTP client with dial, TLS and response-header timeouts but no total timeout, because `rt.HTTP` has a 2-minute total (`session.go:632`) that fails large assets on slow links. `Options.Offline` uses the cache only.
- **Plan.**

  | Situation | Action |
  |---|---|
  | Not installed | `create` "install v0.44.1" |
  | File-mode dest exists, not in state | `adopt+update` takeover; the original goes to `<dest>.msw-orig` and is restored on removal |
  | Directory-mode dest exists and is not empty, not in state | Blocked unless `force: true` |
  | Version, url or asset changed | `update` "upgrade a -> b"; a pinned version converges up or down. A version that sorts lower sets `Change.Downgrade`, so the existing confirmation and `--allow-downgrade` apply |
  | Installed files missing or modified | `update` "repair", Drift |
  | Removed from the spec | `delete`: files, links and empty created dirs go, the backup is restored, the `on_change` handler is queued |

- **Apply.**
  1. Download once into `downloads.cache_dir/<sha256(url)>` and verify the checksum.
  2. Extract with `internal/archive` into a temp dir and select files.
  3. Install: atomic per-file writes in user scope, `fsx` sudo `install` for dests outside home, then links. In directory mode, files the old version had and the new one lacks are removed.
  4. Queue `on_change`.
- **Upgrader.** `msw update downloads[:name]` re-resolves `latest` items, installs newer versions and writes the new record into `rt.State`. Observe exposes `Live.Attrs["version"]` so `runUpdate` prints "a -> b". `NeedsPrivilege` is true when any dest is a system path.
- **Rollback pins.** With `rt.Generation` set (see §8), a `latest` item uses the version from the generation's state blob as its pinned version.
- **Validation:**
  - Exactly one of `github` and `url`; https only.
  - `version` only with `github`.
  - `links` only in directory mode.
  - `mode` is quoted octal.
  - `sha256` is 64 hex digits.
- **Tests:**
  - An `httptest` fake GitHub API (latest, tags, assets with and without digest, checksums.txt) and assets built in the test (tar.gz with a top dir, zip, raw binary, gz).
  - Cases: install, re-plan noop, pin change upgrade and downgrade, `latest` only resolving on update, checksum mismatch error, unverified notice, `require_checksum` error, ambiguous asset error, takeover and restore, directory mode with links and stale file removal, drift repair, removal, offline with a cached asset, system dest through the fake sudo `install` (`testsys`).
  - `internal/archive` gets its own hardening tests: traversal, absolute paths, escaping symlinks in tar and zip, size limits, and xz through the tar CLI (skipped when `tar` lacks xz support).

## 3. `git` module (`internal/modules/git`)

```yaml
git:
  ~/.tmux/plugins/tpm:
    repo: "https://github.com/tmux-plugins/tpm"
    ref: "v3.1.0"            # tag or commit: pinned, converges on apply; branch: cloned, fast-forwarded by msw update
    depth: 1
    submodules: true
  ~/.oh-my-zsh: "https://github.com/ohmyzsh/ohmyzsh"   # shorthand: repo, default branch
```

- **Address and state.** The address is `git:<dest>`, cleaned like files dests. State holds `repo`, `ref`, `kind` (tag, commit, branch or default), `commit` and `created`.
- **Observe** with `git -C`: `rev-parse --is-inside-work-tree`, `rev-parse HEAD`, `remote get-url origin`, `status --porcelain`, `symbolic-ref -q --short HEAD`. On removal it also checks for unpushed commits with `log --branches --not --remotes -1`. Commands use `GIT_TERMINAL_PROMPT=0` and the binary from `rt.Binary("git")`.
- **Ref kind.** A 40-hex ref is a commit. Otherwise `git ls-remote --tags --heads <repo> <ref>` decides (peeled tags), cached per run. `ls-remote` is called only when the dest is not cloned, the ref changed against state, or HEAD drifted from the state commit. An unchanged pinned repo plans with no network.
- **Plan.**

  | Situation | Action |
  |---|---|
  | Dest missing | `create` "clone repo@ref" |
  | Dest exists but is not a git repo | Blocked |
  | Origin differs from `repo` (normalized URLs) | Blocked |
  | Not in state, origin matches | `adopt`, or `adopt+update` when a pinned ref differs |
  | Pinned and HEAD != target | `update` "checkout ref"; blocked when dirty |
  | Branch ref changed | `update` "switch to ref"; blocked when dirty |
  | Branch or default, otherwise | `noop` on apply |
  | Removed from the spec | `delete` only when `created` and safe, else `forget` with a note |

  **"Safe" (review #15):**
  - No untracked, modified or ignored files (`status --porcelain`, then `--ignored`). Ignored files count, because they can be secrets such as `.env`; review finding. No linked worktrees.
  - An empty stash (`stash list`).
  - No commits that are not on a remote (`log HEAD --branches --not --remotes -1`). This also catches commits on a detached HEAD.

  The check runs again right before deletion.

- **Apply.**
  - Clone: `git clone [--depth N] [--branch ref] [--recurse-submodules] repo dest`. A commit ref clones without `--branch`/`--depth`, then runs `checkout --detach sha`.
  - Pinned: `fetch [--depth N] origin <ref>`, then `checkout --detach <commit>`, then `submodule update --init --recursive` when `submodules` is set.
  - Delete: `os.RemoveAll` after re-checking that the clone is clean.
- **Upgrader.** `msw update git[:dest]` runs `pull --ff-only` on branch and default entries, reports old and new commit, and writes the new commit into `rt.State`.
- **Rollback pins.** With `rt.Generation` set, a branch or default entry targets the generation's state commit with `git checkout -B <branch> <commit>`. This needs the same "safe" check (blocked otherwise), and `msw update` fast-forwards it again later.
- **Edges.** A hard edge to `packages.system:git` or `packages.brew:git` when the spec installs it. User scope only: msw never uses sudo for git.
- **Validation:** `repo` is not empty; the dest starts with `~/` or `/`; `depth` is 0 or more; `depth` is not combined with a commit ref.
- **Tests.** Real git against local bare repos (`file://`), skipped when git is missing. Cases: clone, re-plan noop, tag pin change, commit pin, dirty block, origin mismatch block, adopt an existing clone, branch fast-forward through Upgrade, delete of a clean created clone, forget of a dirty one, forget of an adopted one, submodules. Fake-runner tests check the exact argv.

## 4. `edits` module: partial file management (`internal/modules/edits` + `internal/textedit`)

```yaml
edits:
  /etc/dnf/dnf.conf:
    format: "ini"
    set:
      main:
        max_parallel_downloads: 10
        defaultyes: true
  /etc/systemd/logind.conf:
    format: "ini"
    set:
      Login:
        HandleLidSwitch: "suspend"
    on_change: "systemctl kill -s HUP systemd-logind"
  /etc/default/grub:
    format: "kv"
    set:
      GRUB_TIMEOUT: "2"
    unset:
      - "GRUB_HIDDEN_TIMEOUT"
    on_change: "update-grub"
  ~/.config/Code/User/settings.json:
    set:                                   # format inferred from .json
      editor.fontSize: 14                  # dotted JSON keys are literal
      "[go]":
        editor.formatOnSave: true
  ~/.config/starship.toml:
    set:
      character:
        success_symbol: "[>](bold green)"
  ~/.bashrc:
    blocks:
      starship: |
        eval "$(starship init bash)"
    lines:
      - "set -o vi"
      - line: "export EDITOR=vim"
        match: "^export EDITOR="
```

- **Formats.**
  - The default is `text`, which allows lines and blocks only.
  - `ini`: sections are maps; top-level scalars sit before the first section.
  - `kv`: a flat map with `separator` (default `=`), `ignore_case`, `occurrence: first|last` (default `last`) and `insert_before` (a regexp; new keys go before the first matching line). This handles sshd-style "first value wins" files: `occurrence: "first"` plus `insert_before: "^Match\\s"`. The docs recommend a whole-file drop-in through `files` for `sshd_config.d`, because Debian and Fedora include the drop-ins first.
  - `toml`: nested maps become `[a.b]` tables.
  - `json`: JSONC tolerant; maps recurse and a non-map value is a leaf.
  - `.json`, `.toml` and `.ini` set the format automatically. Lines and blocks are allowed for every format except `json`.
- **Resources:**
  - One per leaf: `edits:<dest>#/<pointer>`, where pointer segments are JSON-pointer escaped (`~0`, `~1`).
  - One per unset path, with the desired value "absent".
  - `edits:<dest>#block:<name>`.
  - `edits:<dest>#match:<regexp>` for a line with `match` (review #16): changing the line's text is then an update of the same resource, and its `previous` keeps the original line. `edits:<dest>#line:<text>` for a plain line.
  - Selector limits: `[`, `]`, `?`, `*` are glob characters and `,` splits selectors on the CLI. The docs say to use a glob to pick such keys (`'edits:~/x.json#/*go*'`).
- **Secrets in edits.** `${secret.name}` (SOPS, pass or passage) and sensitive vars work in `set` values, block bodies and lines:

  ```yaml
  edits:
    ~/.npmrc:
      format: "kv"
      mode: "0600"
      set:
        "//registry.npmjs.org/:_authToken": "${secret.npm_token}"
    ~/.config/pip/pip.conf:
      format: "ini"
      set:
        global:
          index-url: "https://user:${secret.pypi_pass}@pypi.corp/simple"
  ```

  A resource is sensitive when its desired value node is (`Desired.Sensitive`). Its handling matches files' sensitive content:
  - **State.** No plaintext. `value` is replaced by `hmac`, the keyed HMAC from `rt.Secrets.HMAC`, and drift compares the HMAC of the live value with it.
  - **The previous value** is kept outside state and git. It may itself be a secret, such as a token the user had before. It goes into `<stateDir>/edits/<backupBase(statePath)>/<sha256(address)>` with mode 0600, the same exposure as files' `.msw-orig` takeover backups. State records only `previous_hmac` and `previous_exists`. On removal, msw restores from that backup. When the backup is missing, it removes the key and leaves a note.
  - **Plans, diffs and JSON output** show `(sensitive)`. `--show-sensitive` reveals the value. Every value is added to the redactor.
  - **Writes** go through the file content: the atomic temp file in user scope, or a 0600 temp file plus `install` in system scope. A value never reaches argv. `on_change` stays a plain command.
  - **Unknown values.** A value that is still `ENC[...]` (missing SOPS key, or pass unavailable) sets `Desired.Unknown`, and the generic planner rule skips or fails it.
  - **File mode.** A file msw creates for a sensitive edit gets 0600. A new `mode:` option on an edits entry enforces a mode on create and on every apply. Without `mode`, editing an existing world-readable file to hold a secret gives a notice ("~/.npmrc is world-readable and now holds a secret; set mode: \"0600\"").
  - **Containment.** Sensitive values are not allowed in `json` keys or in `match`. Keys are part of the address, which shows in plans and state.
- **Symlinks (review #14).**
  - A user-scope dest that is a symlink is resolved (`EvalSymlinks`) and its target is edited, so stowed or msw-symlinked dotfiles keep their link.
  - A system-scope symlink dest is blocked ("is a symlink; edit its target"), which covers `/etc/resolv.conf`.
- **State** holds `value` (or a block's `sha256`), `previous` (raw text or an absent marker), `format`, `separator`, `system` and `on_change`.
- **Plan.** `ThreeWay`, with equality decided by the format (JSON compared as parsed values, INI/KV as trimmed strings, TOML as parsed scalars or arrays).
  - Not in state and different: `adopt+update`, recording the live value as `previous`.
  - In state, and live differs from the state value: Drift, then `update`.
  - Removed from the spec: `delete` restores `previous`, or removes the key, block or line when it was absent before. When the live value no longer matches state (the user edited it), msw forgets with a note instead of overwriting.
  - A missing file is created with mode 0644 (root:root in system scope). Unset on a missing file is a noop.
  - A dest outside home is system scope: reads and writes go through `fsx` sudo and keep the live mode and owner.
- **Apply** groups changes by file:
  1. Read the file fresh.
  2. Apply edits in address order through `textedit`.
  3. Write once (atomic in user scope, `fsx` `install` with the live mode and owner in system scope).
  4. Queue `on_change`.
- **`internal/textedit`** is pure and only edits the text it needs to (no reformatting):
  - `Doc` interface: `Get(path) (raw string, ok bool)`, `Set(path, *ytree.Node) error`, `Unset(path) error`, `Bytes()`.
  - **INI and KV:** line-based. They keep comments, blank lines and key spacing style. Setting a key updates its last occurrence (KV: as `occurrence` says). A new key goes at the end of its section, before `insert_before`, or right after a commented default such as `#HandleLidSwitch=suspend` when one exists. A new section is appended.
  - **TOML:** line-based tables. Multi-line values are detected by bracket and quote balance and replaced as a whole span. Values are TOML-encoded. Array tables, inline tables and dotted-key targets fail with "unsupported TOML structure".
  - **JSON(C):** a tokenizer with comments and trailing commas builds a span tree.
    - Set replaces a value span, or inserts a member with the detected indentation and comma style.
    - Missing parents are created.
    - Unset removes the member and its comma.
    - Values are encoded with `encoding/json` and re-indented to the member's indent.
  - **Blocks and lines:**
    - Blocks sit between `# BEGIN msw <name>` and `# END msw <name>` (prefix from the `comment` option, default `#`) and are appended at the end.
    - A line is ensured present.
    - With `match` (a regexp), the first matching line is replaced and the original is kept for restore.
- **Validation:**
  - `set` and `unset` need a non-text format.
  - `separator` is only valid for `kv`.
  - Lines and blocks are not allowed in `json`.
  - Block names match `[A-Za-z0-9_.-]+`.
  - `match` compiles.
  - The dest starts with `~/` or `/`, has no `#` (the address splits on the first `#`), and is not a `files` dest.
  - A line has no newline.
  - `mode` is a quoted octal string.
  - No sensitive value in keys or `match`.
- **Tests.**
  - Golden tests per format: set an existing key, add a new one, nested keys, unset, comments kept, idempotent (setting the same value leaves bytes unchanged), commented-default insertion, `occurrence: first` + `insert_before: "^Match"`, VS Code settings with comments and trailing commas, TOML multi-line array, unsupported TOML error.
  - Module tests: adopt, drift, restore of the previous value, removal of an absent-before key, user edit forgotten on removal, file creation, a system file through `testsys` sudo, `on_change` handler, a user symlink dest edits the target, a system symlink is blocked, a match-line text change keeps the original for restore, and many keys in one file give one write per Apply call.
  - Sensitive edits:
    - State holds only `hmac`, `previous_hmac` and `previous_exists`. The previous secret is restored from the 0600 backup on removal.
    - Drift is detected by HMAC.
    - The plan shows `(sensitive)`, and `--show-sensitive` reveals it.
    - A created file is 0600, and a world-readable file gives the notice.
    - An `ENC[` value is skipped or fails.
    - A secret in a key or in `match` is a validation error.
    - The canary (`internal/cli/canary_test.go`) covers an edits secret in plan text, JSON, logs, state and generation objects.

## 5. `msw files add` (`internal/cli/cmd_files.go`, `internal/modules/files/add.go`)

`msw files add <path>... [--to <spec|layer>] [--as <source>] [--method copy|symlink|template] [--encrypt] [--ignore <glob>] [--force]`

- **Scope.** A path under home is user scope (dest `~/...`). Anything else is system scope (absolute dest, read through sudo when unreadable). A system entry records `mode`, `owner` and `group` when they are not 0644 root:root.
- **Source default**, under `<root spec dir>/files/`:
  - User: strip `~/`, strip a leading `.config/`, and drop the leading `.` of the first part. Examples: `~/.zshrc` becomes `files/zshrc`, `~/.config/alacritty/alacritty.toml` becomes `files/alacritty/alacritty.toml`, `~/.ssh/config` becomes `files/ssh/config`.
  - System: keep the full path under `files/` (`/etc/keyd/default.conf` becomes `files/etc/keyd/default.conf`). This never collides with user sources such as `files/ssh/config` (review #20).
  - `--as` overrides. `template` adds `.tmpl`.
  - `--encrypt` adds `.sops`. The content is encrypted from a private temp copy (`secrets.CLI.Encrypt`, not in place, with the repo's `.sops.yaml` rules) and only the ciphertext is written to the repo. A plaintext copy never lands there.
  - A source that is not world-readable (read through sudo, or mode without o+r) is written 0600 and gets a warning that suggests `--encrypt`.
  - Directories are copied as trees, skipping `.git` and `--ignore` globs, and get a `dir/: "~/dir/"` entry plus `ignore:`.
- **Spec entry.** It goes into `--to`, by default the root spec. The key is written relative to that file's directory (for example `../files/...` from `layers/`). The YAML is edited through `parseCommented` / `commentedDoc` (`internal/cli/cmd_config.go:240-330`) so comments stay, then formatted when `lint.fmt_after_write` is on.
- **Refusals:** remote specs, any SOPS target file (changing a value breaks the MAC, as `cmd_config.go:145` and `cmd_spec_mv.go:246` already refuse; review #5), dests already managed by `files` or `edits`, and existing sources (unless `--force`).
- **Warning.** Paths that look sensitive (`.ssh/`, `.netrc`, `.aws/credentials`, `.kube/config`, `*token*`, `*secret*`, `id_*`) warn unless `--encrypt` is given.
- **Output:** "Added ~/.zshrc as files/zshrc (copy) in fedora.yaml; msw plan adopts it."
- **Tests** (CLI env harness):
  - User file, directory with ignore, system file through the `testsys` sudo `cat`/`stat`, template, layer target with a `../` key, comments kept in the spec.
  - Then `msw plan` shows adopt only for copy and template. For symlink it shows the takeover to a link, and the original goes to `.msw-orig`.
  - Errors for already managed, existing source, remote spec and SOPS target.
  - `--encrypt` with a stub sops (`MSW_BIN_SOPS`): no plaintext file is left in the repo.
  - A root-only file is written 0600.

## 6 and 7. dconf: YAML decoding, `msw import` dconf, `msw record dconf`

- **`internal/gvariant/decode.go`:** `Decode(text, typ string) (*ytree.Node, error)`. It covers bool, ints and doubles (with type annotations), strings, `@as []`, arrays, string-keyed dicts, and tuples as sequences when the schema type is a tuple.
- **`toYAML(raw, typ)` (dconf package):** decodes, then checks the round trip with `gvariant.Encode` + `EqualAs` (or `Equal` without a schema type). It falls back to `{gvariant: "<raw>"}` on:
  - any round-trip mismatch;
  - variants, bytestrings and maybe values;
  - any value that the exported `spec.CheckDconfValue` (`validate.go:397`) rejects, such as dicts as maps or `a(ss)` as nested lists (review #4).

  Import and record output therefore always passes `msw validate`.
- **Schema defaults.** `internal/gvariant/schema.go` parses `<default>` per key and the vendor `*.gschema.override` keyfiles in the schema dirs. Overrides win, as in GLib. It adds `Schemas.Default(dir, key)`.
- **Import.** `(*dconf.Mod).Import` satisfies the existing `importer` interface (`internal/cli/cmd_update.go`).
  1. Run `dconf dump /`.
  2. Drop keys that match the built-in ignore list or `dconf.ignore`. The built-in list covers window state and sizes, file-chooser, recent and last-* keys, command history, app-picker layout, notification app entries, evolution-data-server, software-center timestamps and night-light coordinates.
  3. Drop keys equal to their schema default.
  4. Group by dir like `dconf dump`, then print a notice with the skipped count.
- **Record.** `msw record dconf [dir] [-o file | --into file] [--duration 5m] [--all]`:
  1. Run `dconf dump <dir>/` before.
  2. Stream `dconf watch <dir>/` through `os/exec` and echo each change live ("recorded /org/gnome/...: true"), until Ctrl-C (the root context), `--duration`, or the watch exiting.
  3. Run `dconf dump` again after. The diff of the two dumps is authoritative.
  4. A reset key becomes a removal from `--into`, or a comment in new output.
  5. The output is a layer document on stdout, a new file with `-o` (`--force` to overwrite), or a merge into an existing spec or layer with `--into` (through `commentedDoc`, keeping comments). `--into` refuses any SOPS file (review #5).

  It works without a spec unless `--into` is given: dconf binary, bus and schemas come from facts and the user config.
- **Tests:**
  - Decode table and round-trip fallbacks.
  - Schema default parsing.
  - Import with a fake runner dump (ignore list, defaults dropped, raw fallback).
  - Watch-stream parser.
  - Record core with fake watch and dump readers.
  - CLI `record --into` with a stub `dconf` script (`MSW_BIN_DCONF`) and `--duration 1s`, checking that comments are kept.

## 8. Generations: history, diff, rollback (`internal/generation`)

- **Store:** `<stateDir>/generations/<backupBase(statePath)>/`, mode 0700.
  - `objects/<sha256>`: content-addressed, 0600.
  - `NNNNNN.yaml` manifests: `kind: "generation"`, 0600.
- **Manifest fields:**
  - `number`, `created`, `msw_version`, `verb` (apply, destroy, rollback or bootstrap) and `rollback_of`.
  - `state`: path, lineage, serial and the blob of the state bytes as written (already encrypted when `state.encrypt` is on).
  - `spec`: ref, display, original absolute path and original root.
  - `git`: commit and dirty flag, best effort, informational only.
  - `remotes`: `RemoteInfo` with commits.
  - `inputs`: relative path or `/abs/...` path, blob and mode.
  - `changes`: address, action, label and result.
  - Counts.
  - `scope`:
    - `full`: a plain apply of the whole spec, all changes approved.
    - `partial`: targets, skips or a selected subset. The manifest records them.
    - `destroy`.
  - `vars`: the names only of `--var` flags.
- **Encrypted state (review #12).** With `state.encrypt` on, the manifest is written through `StateCodec` (like saved plans, `cmd_run.go:98`), so addresses never sit in plaintext. `list` decrypts and shows "(encrypted)" when the key is missing. Objects for SOPS inputs are ciphertext already. Plaintext inputs match what the repo holds anyway, and the store dir is 0700.
- **Inputs:**
  - The local `Spec.Loaded` files.
  - Local `Spec.Sources` (files sources, script `run_file`/`watch`). Directories are walked, skipping `.git`.
  - The local `msw.yaml`.

  Remote files are not copied: their commits are pinned through `source.PinsFor`. A plain-https remote without a commit marks the generation `reproducible: false`, and rollback to it is refused.
- **Record.** `applyPlan` (`internal/cli/cmd_run.go:329`) records a generation in a `defer` right after `Engine.Apply`, so failed and interrupted runs are recorded too. That happens when a store exists, it is not a dry run, and something was applied or failed. A recording error is a warning, never a failure. Old generations are pruned to `generations.keep`, then unreferenced objects are collected.
- **Housekeeping.** `generations rm` and `prune` take the state lock (`Store.Lock`). `msw spec mv` moves the generations dir alongside the backups (`cmd_spec_mv.go:182-187`, a new `generation.Move` next to `state.MoveBackups`).
- **Rollback and preview.**
  - `--generation N` on `plan`, `apply` and `check` sets `Flags.Generation`.
  - `Session.open` peeks the root spec's `name:` (decrypting a SOPS spec through the hooks) to find the state path without a full load, so rollback works even when the current spec is broken.
  - It then exports generation N into a private temp dir (0700). Inputs are recorded relative to their common ancestor directory (`spec.base` in the manifest), so the export keeps the original layout and the normal loader resolves relative includes and sources inside it. No loader changes are needed.
    - `Runtime.Origin` maps a path inside the export back to the original location. `files` uses it for symlink targets and `scripts` for the default working directory. Symlinks therefore point at the real repo, and the docs say symlinked content follows the repo.
    - Sources and layers referenced by absolute or `~/` paths still resolve to their live location; the guide says so.
  - **Session wiring (review #10):**
    - `Session` keeps `OrigSpecPath`. `StatePath()` uses it instead of `s.SpecPath`, including the `state.PathFor` fallback at `session.go:571`.
    - `RepoConfig` is set explicitly to the snapshot's `msw.yaml`, or to none, instead of walking up from the temp dir.
    - `savePlan` writes `OrigSpecPath` plus `generation: N` into the planfile.
    - `generation` joins the flags a saved plan locks (`cmd_run.go:189`).
    - Lint is skipped. State stays the real state file.
  - The pins in the manifest are passed to the resolver.
  - **What a rollback restores (review #11):**
    - Only `full` generations are rollback targets. A `partial` generation is refused with a hint listing the nearest full one, unless `--force`. A `destroy` generation is refused (use `msw destroy`).
    - `rt.Generation` carries the resources from the generation's state blob. downloads (`latest`) and git (branch or default) pin to the recorded version or commit, so floating entries really go back.
    - The recorded `--var` names must be given again, as `planfile.CheckVars` does.
- **Commands:**
  - `msw generations [list]`: number, date, verb, `+a ~u -d` counts, commit with `*` when dirty. Supports `--output json`.
  - `msw generations show N`
  - `msw generations diff A [B]`: B defaults to the current state. It shows resource adds, removals and attribute changes from the decoded state blobs, plus input file changes with unified diffs (`--inputs-only` / `--resources-only`).
  - `msw generations export N <dir>`: writes the inputs so you can recover or inspect them.
  - `msw generations rm N...` and `msw generations prune --keep K`
  - `msw rollback [N] [-y]`: N defaults to the generation before the latest. It plans and applies with approval, and records `verb: rollback, rollback_of: N`. It then prints: "the repo spec is unchanged; the next msw apply re-applies it; msw generations export N <dir> recovers the old files".
- **Tests:**
  - Unit: record/list/prune/GC, dedup across generations, materialize with an absolute-source remap, diff output, a manifest that passes yamllint.
  - CLI acceptance (testsys): apply v1, apply v2, then `rollback` restores v1 packages and files, then `apply` goes back to v2.
  - `plan --generation` works with a broken current spec.
  - A symlink entry points at the original repo path.
  - An encrypted state round-trips through the blob, and the manifest is encrypted.
  - Saved plan with a generation: it uses the original state path and a locked flag.
  - A failed apply still records a generation.
  - Rollback to a partial generation is refused.
  - A `latest` download and a branch git entry go back to the recorded version and commit.
  - `spec mv` moves the generations.
  - `prune` respects the lock.

## 9. Secrets from `pass` / `passage` (`internal/secrets/pass.go`)

```yaml
secrets:
  github_token:
    pass: "dev/github/token"     # first line by default
  smtp:
    passage: "mail/smtp"
    line: 2
  aws_user:
    pass: "aws/work"
    field: "login"               # value of a "login: ..." line
```

- **`PassResolver`** runs `<pass|passage> show <path>` through `os/exec`, never through `runner`, so stdout is never logged.
  - The binary comes from `config.ResolveBinary` (`MSW_BIN_PASS`, `binaries.pass`, then PATH).
  - Stdin and stderr are the terminal so pinentry and age plugin prompts work.
  - Results are cached per run, and every value goes to the hooks redactor.
  - It is wired in `app.NewHooks` and passed as `spec.Options.SecretResolver`.
- **When it runs.** Only for commands that need real values (see P0.3 `interp.go`). validate, graph, render, doctor, import and secret list never prompt.
- **Errors:**
  - A missing binary or missing entry is an error that names `secrets.<name>`.
  - A decryption failure (gpg or age error output, or exit 2) counts as a missing key and becomes the `ENC[msw:unavailable:pass]` sentinel. The generic `Desired.Unknown` rule (P0.3) then skips or fails every resource that uses it, so a placeholder never reaches a resource.
- **Prompts during plan.** Template `{{ secret "name" }}` resolves at plan time inside `rt.Hold` so prompts do not fight the progress line.
- **Commands.** `msw secret list` also lists refs (`secrets.github_token (pass: dev/github/token)`). `msw doctor` checks that pass or passage is installed when the spec uses them.
- **Validation:** exactly one of `pass` and `passage`; the path is not empty and does not start with `-`; `line` is 1 or more; `line` and `field` are not both set.
- **Tests:**
  - Stub `pass` and `passage` scripts: first line, `line`, `field`, missing entry, decryption failure becomes unknown, one call per path, `CheckEncrypted` and `secret check` accept refs, a ref inside a SOPS layer validates, layer and spec refs replace as a whole.
  - `msw validate` and `msw graph` never call the stub (it records its calls).
  - A repo `auth` from an unavailable ref is skipped or fails, and is never written.
  - Canary: a pass value never appears in plan text, JSON output, logs, state or generations.

---

## Docs and examples

- **`docs/guide.md`:**
  - New sections: Scripts, Downloads, Git repositories, Partial file edits, Adding files (`files add`), GNOME settings (recording and import), Generations and rollback, Secrets from pass/passage.
  - Updated: Plan and apply (`--generation`), Safety rails, Troubleshooting.
- **`docs/modules.md`:** table rows for `scripts`, `downloads`, `git` and `edits`; inferred edges; new safety rails (git dirty or origin block, downloads directory-mode block, edits leaving user edits alone).
- **`README.md`:** commands table (`generations`, `rollback`, `record dconf`, `files add`) and a modules line.
- **`docs/plan.md`:** mark the "Later" roadmap items (scripts, git) as done and link `docs/plan-extensions.md`.
- **`examples/workstation`:** a `layers/dev-tools.yaml` with downloads, git (tpm) and a script; edits of `dnf.conf` in `fedora.yaml`; pass refs in a comment. All of it passes `just lint-yaml`.

## Execution order (each step ends green: `gofmt -l`, `go vet ./...`, `go test ./...`, golangci-lint when installed)

1. Save the plan to `docs/plan-extensions.md`. Then P0.1 `fsx` (files tests unchanged and green), P0.2 `archive` (source tests green), and P0.3/P0.4 spec plumbing, schema, ranks and config.
2. §9 pass/passage. It is spec-level, and §1 uses secrets in env.
3. §1 scripts.
4. §3 git.
5. §2 downloads.
6. §4 `textedit`, then the edits module.
7. §5 `files add`.
8. §6/7 dconf decode, import and record.
9. §8 generations and rollback.
10. Docs and examples. Integration scenarios in `test/integration/scenarios_test.go`: scripts with creates, git from a bare repo inside the container, edits on `/etc/dnf/dnf.conf` or `/etc/ssh/sshd_config`, apply then rollback. Run `just itest-debian` and `just itest-fedora` if podman is up, and report the outcome.
11. Final full verification and a review pass over the diff.


## Verification

- `go test ./...`: every new package has unit tests. Module tests use `runner.Fake` + `testsys` + temp homes. git tests use real local bare repos. downloads tests use an `httptest` fake GitHub.
- `internal/cli` acceptance tests for each command: `files add`, `record dconf`, `generations`, `rollback`, `plan --generation`, and `import` with dconf.
- Idempotence: every module scenario re-plans to "No changes" after apply.
- Secret canary (`internal/cli/canary_test.go`): extended to pass values, scripts env and edits values, covering plan, `--output json`, logs, state, generation objects and the edits previous-value backups. Those backups may hold plaintext, so the test checks that they are 0600 and live outside the repo.
- `just lint` (gofmt, vet, golangci-lint, yamllint over examples and golden outputs).
- `just itest-debian` / `just itest-fedora` in podman, if available.
- `msw schema` output validates the new example layers (a yaml-language-server sanity check through a test that loads the schema and the examples).
- Manual on this Mac: `msw plan` / `apply` of a downloads entry (lazygit from real GitHub), a git entry (tpm) and a script, then `msw generations list`, `diff` and `rollback`. Manual on a GNOME box: `msw record dconf` and `msw import --modules dconf`.
