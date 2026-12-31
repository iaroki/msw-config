# msw: workstation configuration tool, implementation plan

## Context

Workstations are provisioned today with bash bootstrap scripts plus Ansible (`../ansiblefiles`):

- `init_root.sh` installs python, git, vim and tmux with apt.
- `init_user.sh` creates a venv, pip-installs ansible, then runs `ansible-playbook debian.yaml`.
- `init_brew.sh` reads `brew.yaml` with `yq` and runs `brew install`. It cannot remove packages and does not bootstrap brew.
- `debian.yaml` runs the roles `update`, `packages` (apt), `system`, `user`, `flatpak`, `gnome` (about 80 dconf keys), plus `dotfiles` and `development`, which are empty.

Problems with this setup:

- There is no record of what was installed. A package dropped from a list stays forever.
- Removal works only through hand-written `remove:` lists.
- Brew is separate and has no shared lists.
- Python and Ansible are needed just to install packages.
- There is no plan or preview step, no drift detection, and no dependency awareness. Fedora and macOS are not handled.

Intended outcome: one Go binary, `msw`, that reads YAML **specs** (one per machine, composed from shared **layers**) and works like Terraform for a workstation:

- `plan` compares spec, state and live system.
- `apply` converges the system in dependency order and records the result in a readable, git-committed state file.
- You can target single modules or resources, like `terraform -target`.

Decisions already made:

- Binary name is `msw`. Targets are macOS, Debian and Fedora. Windows is ignored.
- The state file is committed next to its spec with a `.state` suffix: `debian.yaml` has `debian.state.yaml`.
- Removing an adopted package uninstalls it, after a collateral safety check.
- Shared include files are `kind: "layer"`. Every YAML file carries an explicit `kind`.
- Package pinning is optional. When a pin is set, msw converges to it, and `hold: true` locks it.
- All YAML follows your yamllint config (see "YAML conventions").
- A spec can be applied from a remote URL, for example a GitHub repo. Relative paths (layers, file sources, encrypted files) resolve inside the same remote snapshot.
- Sensitive data uses SOPS with age keys. You can encrypt single values, a secrets layer, whole specs and layers, or file sources. msw decrypts at runtime, and explicit commands output decrypted content.
- Modules can be skipped (`--skip`), the opposite of targeting.
- The state file can optionally be SOPS-encrypted (`state.encrypt`).
- msw's own behaviour lives in `kind: "config"` files: the user config `~/.config/msw/config.yaml` (machine-local) and the repo config `msw.yaml` (committed policy). Each key has a scope.

## Goals and non-goals

Goals:

- **Idempotent.** A second `apply` with no spec change gives an empty plan. This is the core acceptance invariant.
- **Three-way reconciliation** (spec, state, live) with explicit actions.
- **Resource dependency graph.** Cross-module order comes from dependencies, not hard-coded sequences: repo before package, package before service, group or shell, extension package before its dconf keys. msw validates dependencies at plan time and checks them again at apply time.
- **Targeting.** Apply or plan only selected modules or resources, with dependencies pulled in automatically.
- **System-aware.** apt on Debian, dnf on Fedora, brew on macOS and Linux. Unsupported modules are skipped with a reason.
- **Composable.** Layers, conditions, per-distro names, variables.
- **External package sources.** apt and dnf repositories (structured or inline), COPR, enabling distro-shipped repos, and `.deb`/`.rpm` from a URL.
- **Optional version pinning and holds.**
- **Remote sources.** `msw apply -s https://github.com/<you>/workstation/blob/main/debian.yaml` works on a fresh machine without git. Layers can also be included from other repos.
- **Secrets with SOPS (age).** Decryption is in-process, so `plan` and `apply` need no sops binary. Authoring delegates to the sops CLI. Plaintext never appears in plan output, logs or state unless you ask for it explicitly.
- **Targeting and skipping.** Select modules or resources, or skip them.
- **Git-friendly.** Plain YAML that passes your yamllint rules, deterministic order, no blobs, no churn without a real change.
- **Interactive and fully automatic modes**, plus maintenance helpers.
- **Single static binary.** `CGO_ENABLED=0` for linux/amd64, linux/arm64, darwin/arm64 and darwin/amd64.

Non-goals for v1: Windows, remote push over SSH, an expression language in specs.

## Core concepts

| Concept | Meaning |
|---|---|
| Spec | `kind: "spec"`. Root file for one machine (`debian.yaml`). It is applied and has a `.state.yaml` sibling. |
| Layer | `kind: "layer"`. Reusable partial config (shared brew list, GNOME tweaks). It is only included and has no state. |
| Module | One management area, your "modes": `system`, `repos.apt`, `repos.dnf`, `repos.copr`, `repos.enable`, `packages.system`, `packages.brew`, `packages.flatpak`, `users`, `files`, `services`, `dconf` |
| Resource | One managed thing, identified by an address `<module>:<id>`, for example `packages.system:vim`, `repos.apt:hashicorp`, `services:keyd`, `users:msytnyk/group/libvirt`, `files:~/.zshrc`, `dconf:/org/gnome/mutter/edge-tiling` |
| Selector | CLI target: a module prefix (`packages`), an address, or an address glob (`dconf:/org/gnome/desktop/wm/*`) |
| Dependency | Edge "A requires B". Inferred by rules or declared with `requires`. |
| Facts | Detected OS, distro, codename, version, arch, desktop, WSL, package managers, brew prefix, session bus, machine id |
| State | `<spec>.state.yaml`: the resources msw manages and their last-known attributes |
| Plan | Ordered change set. It can be saved (`kind: "plan"`) and applied later, with a staleness check. |
| Source | Where a spec or layer comes from: a local path, a GitHub or GitLab URL, `git::<url>//<path>?ref=`, or plain HTTPS. Remote sources resolve to an immutable snapshot (commit SHA). |
| Secret | A SOPS-encrypted value (in any spec or layer, usually a `secrets:` map), a fully encrypted spec or layer, or an encrypted file source. Decrypted only in memory and tagged *sensitive*. |

Every YAML file declares its `kind`: `spec`, `layer`, `state`, `plan` or `config`. The loader rejects a file without `kind` and a file of the wrong kind for the command. For example, `msw apply layers/gnome.yaml` fails with "layers cannot be applied; apply a spec that includes it". Passing a state file as a spec fails the same way.

## Spec repository layout (your config repo)

```
workstation/
  .yamllint                 # your rules, written by `msw init`
  .sops.yaml                # SOPS creation_rules (age recipients), written by `msw init`
  msw.yaml                  # repo config (kind: "config"): state encryption, lint, removal policy
  msw.schema.json           # from `msw schema`, used by yaml-language-server
  debian.yaml               # kind: "spec"
  debian.state.yaml         # kind: "state", committed
  fedora.yaml
  fedora.state.yaml
  macbook.yaml
  macbook.state.yaml
  layers/                   # kind: "layer", no state
    brew-cli.yaml
    brew-devops.yaml
    gnome.yaml
    flatpak-apps.yaml
    secrets.sops.yaml       # secrets: map, values encrypted
  files/                    # sources for the files module
    zsh/zshrc
    keyd/default.conf
    ssh/config.sops         # SOPS-encrypted file source
```

- Files ending in `.state.yaml` are never treated as specs or layers.
- The lock file lives outside the repo: `$XDG_RUNTIME_DIR/msw/<hash>.lock`, or `$TMPDIR` on macOS.
- Rolling state backups (last 5) go to `~/.local/state/msw/backups/`.

## YAML conventions (your yamllint config)

Every YAML file in this plan follows your rules. So does every file msw writes: state, saved plans, `render` and `import` output, the `init` scaffold, `fmt` output and config files. `lint.enforce` sets whether violations in your own specs and layers are ignored, warned about or block the run (see "msw configuration"). Rules that shape the formats:

| Rule | Consequence |
|---|---|
| `document-start: enable` | Every file has `---` (the schema modeline comment may come before it) |
| `quoted-strings: double` (required by default) | Every string value is double-quoted: `- "git"`, `hostname: "debian"`. Keys stay plain unless they need quoting. Ints and bools are unquoted. |
| `brackets: forbid: non-empty` | Lists are always block style. `[]` is allowed only when empty. So no `groups: [sudo, kvm]`. |
| `braces: forbid: non-empty` | Maps are always block style. `{}` is allowed only when empty. So no `when: { os: "darwin" }`; `msw fmt` expands such maps. |
| `truthy: true/false` | Only `true` and `false` are booleans. `yes`, `on` and the like are a validation error for bool fields. |
| `octal-values` | File modes are strings: `mode: "0644"` |
| `indentation` | 2 spaces. Sequences are indented under their key. |
| `line-length: 210`, `trailing-spaces`, `new-line-at-end-of-file`, `empty-lines`, `key-duplicates`, `comments` | Enforced by the writer and by strict duplicate-key detection in the loader |

Implementation:

- `internal/yamlout` is a small custom emitter over an ordered tree. It guarantees the style above for all generated files. Multi-line strings use literal `|` blocks.
- `msw fmt [files]` rewrites specs and layers into the same style while keeping comments (goccy/go-yaml AST):
  - quote string scalars
  - expand non-empty flow lists to block style
  - add `---` and normalize indentation
  - sort package lists unless `--no-sort`
- `msw fmt --check` exits 1 when a file would change. `msw validate` warns about such files.
- `msw init` writes `.yamllint` with exactly your rules.
- `just lint` runs `yamllint -c .yamllint` over testdata, golden outputs and example specs. A Go test does the same when yamllint is installed.

## Spec format

### Spec: the current `debian.yaml` translated

```yaml
# yaml-language-server: $schema=msw.schema.json
---
kind: "spec"
version: 1
name: "debian"
description: "Debian trixie laptop"

match:
  os: "linux"
  distro: "debian"

include:
  - "layers/brew-cli.yaml"
  - "layers/flatpak-apps.yaml"
  - path: "layers/gnome.yaml"
    when:
      desktop: "gnome"

vars:
  user: "msytnyk"
  terminal: "alacritty"

settings:
  packages:
    autoremove: true
    apt_cache_ttl: 3600  # 1h, skip "apt-get update" when the cache is newer
  removal:
    max_collateral: 5
    protected:
      - "gnome-core"
      - "gnome-shell"
      - "task-*-desktop"
      - "sudo"
      - "systemd"

system:
  hostname: "debian"
  timezone: "Europe/Kyiv"
  locale: "en_US.UTF-8"

repos:
  apt:
    hashicorp:
      uris: "https://apt.releases.hashicorp.com"
      suites: "${facts.codename}"
      components: "main"
      key_url: "https://apt.releases.hashicorp.com/gpg"
      key_fingerprint: "798AEC654E5C15428C8E42EEAA16FCBCA621E701"

packages:
  system:
    install:
      - "git"
      - "vim"
      - "tmux"
      - "podman"
      - "zsh"
      - "keyd"
      - "libvirt-daemon-system"
      - debian: "7zip"
        fedora: "p7zip-plugins"
      - name: "terraform"
        repo: "hashicorp"
        version: "1.9.*"
        hold: true
      - name: "corp-vpn-client"
        source: "https://downloads.example.corp/vpn/corp-vpn-client_amd64.deb"
        sha256: "3f1c..."
    remove:
      - "fcitx5"
      - "libreoffice*"
      - "*mozc*"
      - "gnome-tour"
      - "thunderbird"
      - "fonts-firacode"
  flatpak:
    remove:
      - "app.devsuite.Ptyxis"

users:
  - name: "${user}"
    shell: "/usr/bin/zsh"  # inferred: requires packages.system:zsh
    groups:
      - "sudo"
      - "kvm"
      - "keyd"  # inferred: requires packages.system:keyd (same name)
      - name: "libvirt"
        requires:
          - "packages.system:libvirt-daemon-system"

services:
  keyd:
    enabled: true
    running: true  # inferred: requires packages.system:keyd
    requires:
      - "files:/etc/keyd/default.conf"
  libvirtd:
    enabled: true
    package: "libvirt-daemon-system"

files:
  user:
    files/zsh/zshrc: "~/.zshrc"
    files/alacritty/: "~/.config/alacritty/"
    files/git/gitconfig.tmpl:
      dest: "~/.gitconfig"
      method: "template"
  system:
    files/keyd/default.conf:
      dest: "/etc/keyd/default.conf"
      mode: "0644"
      requires:
        - "packages.system:keyd"
      on_change: "systemctl restart keyd"
```

### Layer: one brew list shared by three machines

```yaml
# yaml-language-server: $schema=../msw.schema.json
---
kind: "layer"
version: 1
description: "Homebrew CLI tools shared by debian, fedora and macbook"

packages:
  brew:
    init: true
    taps: []
    install:
      - "lazygit"
      - "neovim"
      - "ripgrep"
      - "just"
      - "terragrunt"
      - "font-fira-code-nerd-font"
      - name: "terraform-ls"
        hold: true
      - name: "pass"
        when:
          os: "darwin"
    remove: []
```

### Layer: GNOME settings, grouped like `dconf dump`

```yaml
---
kind: "layer"
version: 1

requires:
  "dconf:/org/gnome/shell/extensions/just-perfection/*":
    - "packages.system:gnome-shell-extension-just-perfection"

dconf:
  /org/gnome/desktop/interface:
    show-battery-percentage: true
    clock-show-weekday: true
    enable-animations: false
  /org/gnome/desktop/input-sources:
    sources:
      gvariant: "[('xkb', 'us'), ('xkb', 'ru'), ('xkb', 'ua+winkeys')]"
    per-window: true
    show-all-sources: true
  /org/gnome/desktop/wm/keybindings:
    close:
      - "<Alt>q"
    switch-applications: []
  /org/gnome/settings-daemon/plugins/power:
    sleep-inactive-ac-type: "nothing"
    sleep-inactive-battery-timeout: 1800  # 30m
  /org/gnome/settings-daemon/plugins/media-keys/custom-keybindings/custom0:
    name: "terminal"
    command: "${terminal}"
    binding: "<Shift><Alt>Return"
  /org/gnome/shell/extensions/just-perfection:
    animation: 0
    workspace-popup: false
```

### Top-level keys

These keys are allowed:

- `kind`, `version`, `name`, `description`, `include`, `vars`, `secrets`, `settings`, `requires`
- `match`, in specs only
- `system`, `repos.{apt,dnf,copr,enable}`, `packages.{system,brew,flatpak}`, `users`, `files.{user,system}`, `services`, `dconf`
- `update`, `hooks.{pre_apply,post_apply}`

Unknown keys are an error.

### Package item forms (all package managers)

| Form | Meaning |
|---|---|
| `- "vim"` | Plain name |
| `- debian: "7zip"` plus `fedora: "p7zip-plugins"` | Per-distro name. A missing distro means the item is skipped there. |
| `- name: "terraform"` plus `version`, `hold`, `repo`, `source`, `sha256`, `when`, `requires` | Full form |

### Includes and merge rules

- An include is a path or glob, relative to the including file, or a map with `path` and `when`. Glob matches are sorted.
- Includes resolve depth-first. Cycles are an error, and the chain is shown. A file reached twice (diamond) is loaded once.
- Precedence: spec over later layers over earlier layers.
- Maps (`vars`, `settings`, `dconf`, `services`, `repos.*`, `requires`) deep-merge, and the higher-precedence key wins.
- `users` merge by `name`.
- Package lists are a union, deduped by resolved name, in first-seen order. When two items set different `version` values, the higher-precedence one wins and msw warns.
- `exclude:` in a package section drops an inherited item.
- The same name in `install` and `remove` is an error. `pass` in your current `debian.yaml` hits this.
- In `files`, identity is the dest. Two sources for one dest are an error unless the spec itself sets that dest.
- Every merged value keeps its provenance (`file:line`). `msw render --explain` prints it, and errors cite it.

### Conditions

```yaml
---
when:
  os: "linux"
  distro:
    - "debian"
    - "ubuntu"
  desktop: "gnome"
  hostname: "!work-*"
  wsl: false
```

- Keys combine with AND. A list means OR. `!` negates, and values are globs.
- `distro` also matches `ID_LIKE`.
- `spec` matches the spec being applied: its file name, the file name without `.yaml` or `.sops.yaml`, or its `name:`. It is not allowed in `match`.
- `when` is allowed on include entries, package items, file entries, user groups, blocks and at the top of a layer.
- `blocks:` is a list of maps, each with `when` and the sections it applies to, in a spec or layer. A block whose `when` holds merges into its own file, in order, and wins over the file body. A block cannot hold `include`, `match`, `name` or another block.
- `match` is allowed only in specs. A mismatch is a hard error.

### Variables

- `${name}` refers to `vars`. Built-ins: `${facts.home|user|hostname|distro|codename|version|arch|spec}` and `${env.NAME}`.
- Interpolation applies to string values only. Write `$${` for a literal `${`. An unknown variable is an error.
- Precedence: `--var k=v` over spec over layers.
- Templates (`method: "template"`) use Go `text/template` with `.Vars`, `.Facts` and `.Env`, and `missingkey=error`.

## Dependency graph

### Edges

Edges come from three sources.

**1. Built-in rules (always):**

- `packages.system:*` (install or update) requires every `repos.*` resource of the active backend. Repos converge first, and the cache refresh is forced after a repo change.
- An item with `repo: "x"` also gets the precise edge to `repos.apt:x` or `repos.dnf:x`. Selectors and removal order use this edge. If `repo` names a repo that is not declared for the current backend, validation fails.
- `repos.copr:*` requires the `dnf-plugins-core` implicit package (on dnf4).
- `packages.brew:*` requires `packages.brew:@bootstrap`. On Linux, the bootstrap requires the implicit build prerequisites in `packages.system`. A formula `owner/tap/name` requires `packages.brew.tap:owner/tap`.
- `packages.flatpak:*` requires `packages.flatpak.remote:<origin>`, which requires the implicit `packages.system:flatpak`.
- `hold: true` on dnf4 requires the versionlock plugin package, which is implicit.
- `dconf:*` requires a reachable session bus. This is checked as a precondition, not an edge.

**2. Inference rules (used only when unambiguous, shown in the plan as "inferred"):**

| Resource | Inferred dependency |
|---|---|
| `services:<unit>` | `package:` field. Otherwise a package with the same name in the spec. Otherwise the unit must already exist live (`systemctl list-unit-files`). |
| `users:<u>/group/<g>` | A package with the same name as the group. Otherwise the group must already exist live (`getent group`). |
| `users:<u>/shell` | A package named like the shell's basename. Otherwise the binary must exist live. |
| `dconf:/org/gnome/shell/extensions/<ext>/*` | Package `gnome-shell-extension-<ext>` if it is in the spec |

**3. Explicit `requires`:**

- On any full-form item: packages, groups, services, files, repos.
- In the top-level `requires:` map from selector to addresses. This works for resources without an item form, such as dconf keys.

### Validation (plan time)

- Every edge target must be in the desired set or present live. If not, validation fails with a fix hint. Example:

  ```
  users:msytnyk/group/libvirt: group "libvirt" does not exist and nothing in the spec provides it.
  Add requires: "packages.system:libvirt-daemon-system".
  ```

- A cycle is an error, and the cycle path is printed.
- A removal that would break a kept resource is blocked. Example: dropping `keyd` from packages while `services:keyd` stays.
- Some checks cannot be decided until a dependency is installed, for example a group created by a pending package. These are marked *deferred*. They run again at apply time right before the resource. If one still fails, that resource fails, and its dependents are skipped.

### Execution

- The graph runs in topological *waves*. Module rank is the tie-breaker: system, repos, packages.system, packages.brew, packages.flatpak, users, files, services, dconf.
- Within a wave, ready nodes of the same module and action form one batch: one `apt-get install a b c`.
- Removals follow reversed edges: stop and disable the service, remove the package, then delete the repo.
- A failed node marks all its dependents `skipped: dependency failed (<addr>)`. Independent branches continue.
- `--fail-fast` stops everything at the first failure instead.
- `files` `on_change` handlers are collected, deduped, and run after their file and its dependents in the same wave.
- State is written after each wave: atomic write, so a crash keeps finished work.

## Targeting and skipping

```
msw plan                                  whole spec (discovered by hostname)
msw apply packages                        every packages.* module, plus required repos and bootstraps
msw apply packages.brew services
msw apply services:keyd                   one resource, plus what it requires (packages.system:keyd, its config file)
msw apply "dconf:/org/gnome/desktop/wm/*"
msw apply services --no-deps              do not pull dependencies; fail if one is unsatisfied
msw apply --skip dconf --skip packages.flatpak     everything except these modules
msw apply packages -x packages.brew       target and skip combined
msw apply -x "dconf:/org/gnome/shell/extensions/*"
MSW_SKIP=dconf,services msw check
msw plan -s fedora.yaml repos             explicit spec via -s/--spec
msw state list services                   same selectors for state commands
msw update -x packages.flatpak            same selectors for update
```

Targeting:

- Positional arguments are selectors. The spec comes from `-s/--spec`, `MSW_SPEC`, the user config, or `<repo>/<hostname>.yaml`.
- A selector matches against **spec ∪ state**. So `msw apply packages` also uninstalls packages that you removed from the spec. That makes the targeting state-aware.
- Dependencies of selected resources are added to the run and shown as `(dependency)`. `--no-deps` turns this off.
- A selected removal that would break an unselected dependent is blocked, with a hint to widen the selection.

Skipping (`-x/--skip <selector>`, repeatable, alias `--exclude`):

- Skips take the same selector syntax: module prefix, address or glob.
- Skip sources are combined: CLI flags, `MSW_SKIP` (comma-separated), spec `settings.skip` (for example, a headless box skips `dconf` permanently), and user config `skip.<hostname>`.
- Skip wins over target, so `msw apply packages -x packages.brew` runs system and flatpak only.
- Skipped resources are not observed, changed or pruned. Their state entries stay untouched, so a skip never uninstalls anything.
- Dependencies across a skip:
  - If a running resource requires a skipped one that is already satisfied live, it proceeds.
  - If the skipped dependency is unsatisfied, the run fails at plan time: "services:keyd requires packages.system:keyd, which is skipped and not installed".
  - An implicit injection, such as brew prerequisites, into a skipped module follows the same rule.
- The plan header lists the active skips and their origin, so a permanent `settings.skip` is never invisible.

## Remote sources

### Reference forms

These forms work for `-s/--spec`, `include:` entries and the user config `specs:` map:

| Form | Fetch method |
|---|---|
| `debian.yaml`, `/abs/path/debian.yaml` | Local file |
| `https://github.com/<o>/<r>/blob/<ref>/<path>.yaml` | Resolve `<ref>` to a commit SHA (`GET /repos/<o>/<r>/commits/<ref>`), then download that commit's tarball (`codeload.github.com`) |
| `https://gitlab.com/<o>/<r>/-/blob/<ref>/<path>.yaml` (and self-hosted GitLab) | Resolve the commit through the GitLab API, then download the archive |
| `git::https://host/o/r.git//path/debian.yaml?ref=v1.2`, `git::ssh://git@host/o/r.git//...` | `git clone --depth 1` (or fetch the SHA) using your own git credentials and SSH keys |
| `https://any.host/dir/debian.yaml` | Per-file HTTPS fetch. Relative paths resolve with URL rules. Include globs and directory sources are **not** supported, and validation says so. |

### Behaviour

- **Snapshot model.** A repo-backed source is fetched once per run as a whole tree at one commit. The tree is extracted to `~/.cache/msw/sources/<host>/<owner>/<repo>/<sha>/` and loaded through the same `fs.FS` loader as local files. Because of that:
  - relative includes, globs, `files/` sources, templates and SOPS files resolve inside that snapshot
  - directory sources work
- **Immutable runs.**
  - The plan header shows `source: github.com/<o>/<r>@main (a1b2c3d)`.
  - The commit SHA is recorded in state and in saved plans. `apply plan.yaml` uses exactly that commit, even if the branch has moved.
  - `--refresh` re-resolves branch refs. Otherwise a cached resolution is reused for 300 s (5m).
  - `--offline` uses the newest cached snapshot for that ref, with a warning.
- **Mixing sources.**
  - A local spec can include remote layers: `- "https://github.com/<you>/layers/blob/v1/brew-cli.yaml"`. Paths relative to that layer resolve in its own snapshot.
  - A remote spec can include other remote sources.
  - A remote spec **cannot** reference absolute local paths. This is an error, because such a spec would behave differently on each machine.
- **Private repos.**
  - GitHub and GitLab tokens come from `MSW_GITHUB_TOKEN` / `GITHUB_TOKEN` and `MSW_GITLAB_TOKEN` / `GITLAB_TOKEN`.
  - `git::` sources use git's own credential helpers and SSH agent.
  - Tokens are never logged or written to state or cache metadata.
- **State for remote specs.** msw cannot write next to a remote file. State goes to `~/.local/state/msw/remote/<host>/<owner>/<repo>/<path>.state.yaml`, with the same format and guards.
  - `--state <file>` or a user config `state_paths:` entry overrides the location, for example to keep it in a local checkout.
  - `msw state export --to <file>` copies it out.
- **Restrictions on remote content.** `msw fmt`, `msw files pull` and `msw spec edit` refuse remote sources.
- **Safety.**
  - A remote spec is trusted code: packages, `on_change` commands and hooks run with sudo. Interactive mode always shows the resolved commit before asking.
  - The optional user-config `sources.allow` list (`github.com/<you>/*`) restricts which remotes msw fetches.
  - Archive extraction rejects absolute paths, `..` components and symlinks that point outside the snapshot. It enforces size and file-count limits.
  - Downloads use HTTPS only.
- **Maintenance.** `msw cache list|clean [--older-than 720h]` (30d) manages snapshots.

Fresh machine, no git needed:

```
mkdir -p ~/.local/bin
curl -fsSL -o ~/.local/bin/msw <release-url>/msw_linux_amd64 && chmod +x ~/.local/bin/msw
msw apply -s "https://github.com/<you>/workstation/blob/main/debian.yaml"
```

## Secrets (SOPS with age)

### Approach

msw uses SOPS, which is YAML-native: keys stay readable and only values are encrypted. age is the primary key type.

- **Decryption runs in-process** through `github.com/getsops/sops/v3/decrypt`. So `plan` and `apply` need no `sops` binary, which matters on a fresh machine and for remote specs.
- **Authoring commands delegate to the `sops` CLI**, which you already install with brew: encrypt, edit, set, rotate, updatekeys. msw follows `.sops.yaml` `creation_rules` exactly as sops does.
- msw has no separate secret format, recipient list or key store of its own.
- Trade-off: the sops library pulls cloud KMS SDKs, so the binary gets bigger. Phase 5 measures the size. If the size is unacceptable, the build tag `nosopslib` swaps in-process decryption for calling `sops decrypt`.

### Three ways to use it

**1. Fully encrypted specs and layers.** Any spec or layer can be a SOPS file. The loader detects a top-level `sops:` key and decrypts the file in memory before parsing.

- Whole-file encryption works. `kind` is then readable only after decryption.
- Recommended: `encrypted_regex`, so the structure stays readable in git and only sensitive keys are ciphertext.
- Naming: `debian.sops.yaml` is allowed, and its state is still `debian.state.yaml`. msw strips `.sops` and `.yaml` and adds `.state.yaml`.

**2. A secrets layer.** A `secrets:` map of named values, usually in `layers/secrets.sops.yaml`, is included like any layer and referenced as `${secret.name}`. A plaintext value in `secrets:` is a validation error, which stops accidental commits of plaintext.

**3. Encrypted file sources.** A `files` source that is a SOPS file is decrypted and written in its original format:

- structured: `*.sops.yaml`, `*.sops.json`, `*.sops.env`, `*.sops.ini`
- any other file: `sops encrypt --input-type binary`, for example `files/ssh/config.sops`
- detection: SOPS metadata, or `decrypt: "sops"`

Repo `.sops.yaml`, scaffolded by `msw init`:

```yaml
---
creation_rules:
  - path_regex: "files/.*\\.sops$"
    age: "age1qyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqs3290gq,age1yubikey1qwt50d05nh5vutpdzmlg5wn80xq5negm4uj9ghv0snvdd3yysf5yw3rhl3x"
  - path_regex: "\\.sops\\.yaml$"
    encrypted_regex: "^(secrets|password|token|auth)$"
    age: "age1qyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqs3290gq,age1yubikey1qwt50d05nh5vutpdzmlg5wn80xq5negm4uj9ghv0snvdd3yysf5yw3rhl3x"
```

`layers/secrets.sops.yaml` as committed: the structure is readable and the values are encrypted.

```yaml
---
kind: "layer"
version: 1
secrets:
  corp_repo_password: "ENC[AES256_GCM,data:Zm9vYmFy...,iv:...,tag:...,type:str]"
  corp_api_token: "ENC[AES256_GCM,data:YmF6cXV4...,iv:...,tag:...,type:str]"
sops:
  age:
    - recipient: "age1qyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqs3290gq"
      enc: |
        -----BEGIN AGE ENCRYPTED FILE-----
        ...
        -----END AGE ENCRYPTED FILE-----
  encrypted_regex: "^(secrets|password|token|auth)$"
  lastmodified: "2026-12-26T12:00:00Z"
  mac: "ENC[AES256_GCM,data:...,type:str]"
  version: "3.10.2"
```

A spec that consumes the secrets:

```yaml
---
kind: "spec"
version: 1
include:
  - "layers/secrets.sops.yaml"

repos:
  apt:
    corp:
      uris: "https://repo.example.corp/debian"
      suites: "trixie"
      components: "main"
      key_url: "https://repo.example.corp/key.asc"
      auth:
        login: "msytnyk"
        password: "${secret.corp_repo_password}"  # written to /etc/apt/auth.conf.d/msw-corp.conf, 0600

files:
  user:
    files/ssh/config.sops: "~/.ssh/config"  # SOPS binary file: decrypted, default mode 0600
    files/netrc.tmpl:
      dest: "~/.netrc"
      method: "template"  # uses {{ secret "corp_api_token" }}; the result is sensitive
      mode: "0600"
```

### Sensitivity tracking

- When a SOPS file loads, msw records the paths of every scalar that was `ENC[...]`. Those decrypted values are tagged **sensitive** in the merged spec.
- The tag spreads through `${...}` interpolation, `{{ secret }}` and template rendering. A file rendered from a sensitive value is itself sensitive, and so is a decrypted file source.
- Sensitive values are allowed only in fields that never reach a command line:
  - file content (sources, templates, `content:`)
  - repo `auth` fields (apt `/etc/apt/auth.conf.d/msw-<name>.conf`, dnf `username`/`password` in the `.repo` file, written 0600)
- A sensitive value in any other field is a validation error. This includes package names, hostnames, `on_change`, hooks and dconf values, because `dconf write` takes the value on argv. Secrets on argv would show up in `ps` and in logs.

### Keys

- msw uses the standard SOPS lookup: `SOPS_AGE_KEY_FILE`, `SOPS_AGE_KEY`, `SOPS_AGE_SSH_PRIVATE_KEY_FILE`, then the default sops key file.
- `--identity <file>` and the user config `secrets.sops_age_key_file` set `SOPS_AGE_KEY_FILE` for the run.
- age plugin identities (`age-plugin-yubikey`) work through sops' plugin support when the plugin is on `PATH`.
- PGP and cloud KMS keys also work, because the library supports them. They are not a goal and not tested.

### Rendering and outputting decrypted content

```
msw decrypt <file|url> [-o out]               one spec, layer or SOPS file source, decrypted in-process, original format
msw render [-s spec] --decrypt [-o out]       merged spec with plaintext secrets (default render shows "(sensitive)")
msw plan --show-sensitive                     reveal sensitive values and diffs in the plan
msw files diff <dest> --show-sensitive        reveal the diff of a sensitive file
```

- Decrypted output to a TTY prints a warning on stderr.
- `-o` files are written 0600.
- Remote URLs work too: the file is fetched from the snapshot and decrypted locally.
- None of these commands need the `sops` binary.

### Authoring commands (delegate to the `sops` CLI)

```
msw secret encrypt <file> [--in-place]   sops encrypt with the repo .sops.yaml, then style-only fmt
msw secret edit <file>                   sops edit, then style-only fmt
msw secret set <file> <name>             prompt for the value (no echo), sops set with the value on stdin
msw secret rotate [files]                sops rotate -i on every SOPS file in the spec closure
msw secret updatekeys [files]            sops updatekeys after recipients change in .sops.yaml
msw secret list [-s spec]                SOPS files and encrypted key paths, never values
msw secret check                         every file matched by a .sops.yaml rule is encrypted; no plaintext in secrets:
```

`msw secret check` is meant for a git pre-commit hook.

### yamllint and SOPS output

SOPS writes its own YAML style: no `---` and unquoted `ENC[...]` scalars. That violates your rules. Two consequences:

- After every authoring command, msw runs `fmt` in **style-only** mode. It adds `---`, double-quotes string scalars and normalizes indentation. It never reorders or retypes values, so the SOPS MAC stays valid.
- `msw fmt` never sorts lists inside SOPS files.
- A test proves this: encrypt, fmt, then decrypt must succeed with a valid MAC and identical plaintext.

### Guarantees

- Plaintext lives only in memory. A temp file, when one is needed (system-scope install), is 0600 in a private 0700 dir and is removed afterwards.
- Plan output, `--output json` and logs show `(sensitive)`. File diffs (`files diff`, `plan --diff`) mask template secrets and sensitive vars as `(sensitive:name)`; SOPS sources and sensitive inline content say `content differs (sensitive)`. `--show-sensitive` shows everything.
- State never holds plaintext or a plain hash of it. Instead it records:
  - `source_sha256` of the ciphertext, to detect source changes
  - `hmac` of the plaintext, keyed with a per-machine random key at `~/.local/state/msw/hmac.key` (0600, never in the repo), to detect live edits and conflicts
  - If the key is lost, msw falls back to comparing live content with the desired content directly.
- Without a decryption key:
  - a fully encrypted spec or layer cannot load, and the error has a hint
  - for partially encrypted files, the sensitive resources show as `unknown (cannot decrypt)`
  - `apply` fails for those resources unless `--skip-sensitive` is given, which is useful on a new machine's first run
- Remote specs work unchanged: ciphertext comes with the snapshot and is decrypted locally. Encrypted values can live in a public repo.
- `msw validate` warns about plaintext-looking values: keys named `*password*`, `*token*` or `*secret*` that are neither SOPS-encrypted nor `${secret.*}` references.

## State file

`debian.state.yaml`, nested by module so there are no colon-laden keys and git diffs stay small:

```yaml
---
# Managed by msw. Change it with "msw state ...", not by hand.
kind: "state"
version: 1
lineage: "2b9f6c1e-8d0a-4f4e-9a51-7b3c0e2d9f10"
serial: 17
spec: "debian.yaml"
host:
  hostname: "debian"
  machine: "sha256:4be1c0..."  # hashed machine-id, never the raw value
  os: "linux"
  distro: "debian 13"
last_apply: "2026-12-26T12:40:00Z"
resources:
  dconf:
    /org/gnome/desktop/interface/enable-animations:
      value: "false"
      previous: "true"
  files:
    "~/.zshrc":
      method: "copy"
      src: "files/zsh/zshrc"
      sha256: "9f2c..."
      mode: "0644"
      backup: "~/.zshrc.msw-orig"
    "~/.ssh/config":
      method: "copy"
      src: "files/ssh/config.sops"
      sensitive: true
      source_sha256: "c0ff..."
      hmac: "hmac-sha256:7d1e..."
      mode: "0600"
  packages.brew:
    neovim:
      kind: "formula"
      origin: "created"
      version: "0.11.5"
  packages.system:
    terraform:
      origin: "created"
      version: "1.9.8-1"
      pin: "1.9.*"
      held: true
      repo: "hashicorp"
    vim:
      origin: "adopted"
      version: "2:9.1.1230-2"
  repos.apt:
    hashicorp:
      file: "/etc/apt/sources.list.d/msw-hashicorp.sources"
      sha256: "51ab..."
      keyring: "/etc/apt/keyrings/msw-hashicorp.gpg"
      key_fingerprint: "798AEC654E5C15428C8E42EEAA16FCBCA621E701"
  services:
    keyd:
      enabled: true
      running: true
      previous:
        enabled: false
        running: false
```

- Keys are sorted. `serial` goes up and `last_apply` changes only when resources change.
- A remote spec adds a `source` map with `url`, `ref` and `commit` to the header. Its state lives under `~/.local/state/msw/remote/` unless `--state` says otherwise (see "Remote sources").
- Versions are recorded on purpose: after `msw update`, the git diff of the state shows exactly what was upgraded.
- Writes are atomic (temp, fsync, rename), and a rolling backup is kept outside the repo.
- Guards refuse to continue in these cases:
  - the hashed machine id differs. The message suggests a per-host spec that includes shared layers.
  - the lineage changes between plan and apply
  - the state `version` is newer than msw supports. Older versions are migrated in `internal/state/migrate.go`.

### Optional encryption (`state.encrypt: true`)

The state never holds secrets: sensitive files are stored only as a ciphertext hash and a keyed HMAC. Still, it reveals installed software, file paths, dconf values and versions. With `state.encrypt: true` (repo config or spec `settings`), msw writes the state as a SOPS file.

**Format:**

- SOPS encrypts values, not keys. Resource addresses (package names, file paths, dconf paths) and the module structure stay readable. Every attribute value is ciphertext: versions, hashes, `previous` values, backup paths.
- So a git diff still shows *which* resources changed, but not how.
- `kind`, `version`, `lineage` and `serial` stay plaintext. The default `state.unencrypted_regex` is `"^(kind|version|lineage|serial)$"`. This lets msw detect the file type, check the lock and lineage guard, and report a stale plan before asking for a key.
- Recipients come from the repo `.sops.yaml` rule that matches the state path, as with the sops CLI. Remote-spec state under `~/.local/state/msw/remote/` uses `.sops.yaml` from the snapshot, or `--state` with a local repo.

**Writing:**

- State is written on every apply, possibly on a machine without the `sops` binary. So encryption is **in-process**, through the sops library packages (`sops`, `aes`, `age`, `keyservice`, `stores/yaml`). The `nosopslib` build tag falls back to `sops encrypt`.
- **Stable re-encryption keeps the state git-friendly.** A plain re-encrypt gives every value a fresh IV, so every apply would rewrite the whole file. Instead, msw keeps the file's existing data key, and for every leaf whose plaintext and key path are unchanged, it copies the previous `ENC[...]` string verbatim.
  - Only changed leaves get new ciphertext with a fresh random IV from SOPS. msw never chooses IVs itself.
  - `mac` and `lastmodified` are recomputed. A one-resource change therefore diffs as that resource's lines plus two metadata lines.
  - Copying ciphertext through reveals only that a value did not change, which the git history already shows.
  - `msw state rotate` (a new data key and a full re-encrypt) is the explicit way to refresh everything.
- Output goes through `yamlout`, so encrypted state passes yamllint like plaintext state.

**Switching:**

- Changing `state.encrypt` shows `state: will be encrypted` (or decrypted) in the plan header. The next state write converts the file.
- `msw state encrypt` and `msw state decrypt` convert immediately, without an apply.

**Operating:**

- Every command that reads state then needs the key, including `plan` and `check`. A missing key fails fast with a hint. In auto mode the key must not prompt. A YubiKey with a touch policy will block unattended runs such as a `msw check` timer.
- `msw state list|show` decrypt in-process for display.
- Rolling backups are stored encrypted, as written.
- Saved plan files follow the same setting. With state encryption on, `plan --out` writes a SOPS-encrypted plan.

## Reconciliation

### Three-way action table (per address)

| In spec | In state | Live | Action |
|---|---|---|---|
| yes | no | absent | create |
| yes | no | present, matches | adopt (state write only) |
| yes | no | present, differs | adopt + update (files: back up the original first) |
| yes | yes | absent | recreate (drift) |
| yes | yes | present, differs | update. If live also differs from state, it is drift. For files, when both the source and live changed, it is a conflict. |
| yes | yes | matches | no-op (refresh the recorded version) |
| no | yes | present | delete per the removal policy |
| no | yes | absent | forget |
| `remove:` list | n/a | present | remove (explicit absence, untracked) |

msw observes only addresses from spec, state and `remove:` patterns. An opt-in `exclusive: true` per package manager gives `brew bundle --cleanup` behaviour.

### Removal policy

| Kind | When dropped from spec |
|---|---|
| packages, created or adopted | Uninstall after the collateral check. Release the hold first. |
| packages, implicit | Keep installed, drop from state |
| `repos.apt`, `repos.dnf` | Delete the source file and keyring, refresh the cache. This runs after dependent packages are removed. |
| `repos.copr` | `dnf copr remove` |
| `repos.enable` | Restore the previous enabled flag |
| brew taps | Untap when no installed formula uses the tap |
| flatpak remotes | Forget |
| files | Restore the backup, otherwise delete. A symlink is removed only if it points to our source. |
| dconf | Restore `previous`, otherwise `dconf reset` |
| services | Restore the previous enabled and running state |
| system singletons | Forget |
| user groups | Forget. Explicit `remove_groups:` removes membership. |

### Collateral safety check

- apt: `apt-get -s remove --purge`, parse `Remv` lines.
- dnf: `dnf remove --assumeno`, parse the transaction.
- brew: `brew uses --installed --recursive`.

The check blocks when any of these holds:

- a collateral package is Essential or has priority required or important
- a collateral package matches `settings.removal.protected`
- the collateral count is over `max_collateral`

The plan shows "also removes: ...". This covers your `#- evolution  # removes gnome` case. Interactive mode asks. Auto mode fails unless `--allow-collateral`. A blocked removal exits with code 3.

### Version pinning and holds

- `version` is optional. It can be an exact value or a glob, matched against the manager's version string, and the epoch is optional.
- When a version is set, msw converges to it. A pin mismatch shows as `~ update` or `~ downgrade`. Downgrades ask in interactive mode and need `--allow-downgrade` in auto mode.
- `hold: true` locks the package. Without `version`, it holds whatever version is installed.
- Unpinned packages float.
- During `msw update`, pinned packages are excluded from the upgrade, so update never fights the pin.

| Manager | `version` | `hold` | Exclusion during update |
|---|---|---|---|
| apt | Glob resolved against `apt-cache madison`, then `apt-get install pkg=<ver>` | `apt-mark hold/unhold`, observed with `apt-mark showhold` | Temporary hold, released afterwards |
| dnf | `dnf install 'pkg-<ver>'` or `dnf downgrade` | `dnf versionlock add/delete` (plugin injected as implicit when needed) | `--exclude=pkg` |
| brew | Not supported: validation error that suggests a versioned formula (`postgresql@16`) | `brew pin/unpin` (formulae only) | Pinned formulae are skipped natively |
| flatpak | Not supported. Use `branch:`. An optional `commit:` deploys with `flatpak update --commit`. | `flatpak mask` | Masked refs are skipped natively |

## Modules

### `repos.*`: external package sources

```yaml
---
repos:
  apt:
    hashicorp:
      uris: "https://apt.releases.hashicorp.com"
      suites: "${facts.codename}"
      components: "main"
      architectures: "amd64"
      key_url: "https://apt.releases.hashicorp.com/gpg"
      key_fingerprint: "798AEC654E5C15428C8E42EEAA16FCBCA621E701"
    corp:
      source: |
        Types: deb
        URIs: https://repo.example.corp/debian
        Suites: trixie
        Components: main
      key: |
        -----BEGIN PGP PUBLIC KEY BLOCK-----
        ...
        -----END PGP PUBLIC KEY BLOCK-----
  dnf:
    hashicorp:
      baseurl: "https://rpm.releases.hashicorp.com/fedora/$releasever/$basearch/stable"
      gpgkey: "https://rpm.releases.hashicorp.com/gpg"
      key_fingerprint: "798AEC654E5C15428C8E42EEAA16FCBCA621E701"
    corp:
      source: |
        [corp]
        name=Corp
        baseurl=https://repo.example.corp/fedora/$releasever
        gpgcheck=1
        gpgkey=https://repo.example.corp/key.asc
  copr:
    - "atim/starship"
  enable:
    - "fedora-cisco-openh264"
```

**apt:**

- msw writes deb822 `/etc/apt/sources.list.d/msw-<name>.sources` with `Signed-By: /etc/apt/keyrings/msw-<name>.gpg`.
- The key comes from `key_url` (HTTPS) or inline `key:` text. Public keys are fine in git.
- msw parses the key with `ProtonMail/go-crypto` and verifies `key_fingerprint`. Validation warns when the fingerprint is missing.
- The key is written as a binary keyring, so no `gpg` binary is needed.
- Inline `source:` content is used verbatim. msw adds `Signed-By` when a key is given.

**dnf:**

- msw writes `/etc/yum.repos.d/msw-<name>.repo`, from structured fields or inline `source:`.
- With `key_fingerprint`, msw verifies the key and runs `rpm --import` first, so dnf never prompts.
- msw then runs `dnf makecache --repo <name>`.

**COPR:**

- `dnf copr enable -y owner/project`.
- Observed through the `_copr:...` repo file.

**enable:**

- Toggles repos the distro ships: `dnf config-manager setopt <id>.enabled=1` on dnf5, or `--set-enabled` on dnf4.
- Observed with `dnf repolist --enabled`.

**Package from a URL:**

- `source:` on a package item. `name` is required, so msw can observe the package.
- apt: download, verify the optional `sha256`, then `apt-get install -y ./file.deb`.
- dnf: `dnf install -y <url>`. This covers repo release RPMs like RPM Fusion: `name: "rpmfusion-free-release"`, `source: "https://mirrors.rpmfusion.org/free/fedora/rpmfusion-free-release-${facts.version}.noarch.rpm"`.

**General:**

- Repo sections for the other backend are skipped with a reason. A layer can carry apt and dnf variants side by side.
- Any repo change forces a cache refresh before the next package batch.

### `packages.system`: apt and dnf

- The backend is picked from `ID` / `ID_LIKE`. msw detects `dnf5` against `dnf`.
- Observe with one bulk call:
  - apt: `dpkg-query -W -f='${Package}\t${db:Status-Abbrev}\t${Version}\t${Essential}\t${Priority}\n'` plus `apt-mark showhold`
  - dnf: `rpm -qa --qf '%{NAME}\t%{EPOCH}:%{VERSION}-%{RELEASE}\n'` plus the versionlock list
- Install:
  - apt: `DEBIAN_FRONTEND=noninteractive apt-get install -y -q`. The cache is refreshed when older than `apt_cache_ttl` or after a repo change. Adopted auto-marked packages get `apt-mark manual`.
  - dnf: `dnf install -y`. Groups like `@development-tools` work.
- Remove: `apt-get remove --purge -y` or `dnf remove -y`, then autoremove if the setting is on.
- Globs in `remove:` are expanded against the installed set at plan time.
- Update: `apt-get update && apt-get upgrade -y` (`full-upgrade` optional) or `dnf upgrade -y --refresh`. Pinned packages are excluded.

```go
type Backend interface {
    Name() string
    Installed(ctx context.Context) (map[string]Pkg, error)
    Refresh(ctx context.Context) error
    Install(ctx context.Context, reqs []PkgReq) error // name, version, source
    Remove(ctx context.Context, names []string, purge bool) error
    SimulateRemove(ctx context.Context, names []string) ([]Pkg, error)
    Hold(ctx context.Context, names []string, on bool) error
    ResolveVersion(ctx context.Context, name, pattern string) (string, error)
    Autoremove(ctx context.Context) error
    Upgrade(ctx context.Context, exclude []string) error
}
```

### `packages.brew`: macOS and Linux

- Locate brew in `PATH`, then `/opt/homebrew`, `/usr/local` and `/home/linuxbrew/.linuxbrew`. msw always calls the absolute path.
- **Bootstrap** (`init: true` and brew missing):
  - Linux: implicit prerequisites. Debian: `build-essential procps curl file git`. Fedora: `@development-tools procps-ng curl file git`.
  - macOS: check `xcode-select -p`. Interactive mode runs `xcode-select --install` and waits. Auto mode fails with instructions.
  - Download `install.sh` with `net/http` and run it with `NONINTERACTIVE=1`. An optional `settings.brew.installer_ref` pins a commit.
  - Print the `shellenv` hint once.
- Brew always runs as the user and never through sudo. Your current role uses `become: true`, which brew rejects.
- Observe: one call to `brew info --json=v2 --installed` (formulae with `installed_on_request`, pinned status, and casks), plus `brew tap` and `brew trust --json=v1`.
- Install: classify unknown names with one `brew info --json=v2 <names>`, then run `brew install --formula|--cask`. `owner/tap/name` taps automatically.
- Trust: a desired tap that brew does not trust gets `brew trust --tap`, before any install from it. A tap msw adds only for `owner/tap/name` items is left untrusted when each of those items is trusted by name. Untap also runs `brew untrust --tap`.
- Install env: `HOMEBREW_NO_AUTO_UPDATE=1`, `HOMEBREW_NO_ENV_HINTS=1`.
- Remove: `brew uninstall`, then `brew autoremove` if the setting is on.
- Update: `brew update && brew upgrade`, with `--greedy` optional.

### `packages.flatpak`: Linux

- `init: true` injects `flatpak` as an implicit system package and makes sure the remotes exist. Flathub is the default.
- Add a remote: `flatpak remote-add --if-not-exists --<scope>`.
- `scope: "system"|"user"`, default `system`. System scope runs through sudo.
- Observe: `flatpak list --app --columns=application,installation,origin,branch,active`, plus `flatpak mask`.
- Install: `flatpak install -y --noninteractive --<scope> <remote> <ids>`.
- Remove: `flatpak uninstall -y --noninteractive`, plus `--unused` if the setting is on.
- Update: `flatpak update -y --noninteractive`.

### `files`: user and system scope

- Short form `src: "dest"`. Long form: `src:` with a map of `dest`, `method`, `mode`, `owner`, `group`, `decrypt`, `on_change`, `requires`, `when`.
- A SOPS source (detected from its metadata, or `decrypt: "sops"`) is decrypted in memory. A template that uses a sensitive value is sensitive too. Sensitive files default to mode `0600` and use the secret-safe state fields (see "Secrets (SOPS with age)").
- `src` is relative to the declaring file, so layers carry their own files.
- Methods:
  - `copy` (default): content tracked by sha256
  - `symlink`: stow-like
  - `template`: the rendered content is hashed
- A directory source expands to one resource per file. `.git` is ignored, and `ignore:` globs add more.
- User-scope writes are atomic: temp file, chmod, rename.
- System-scope writes: render to a private temp file, then `sudo install -D -m MODE -o OWNER -g GROUP tmp dest`.
- Takeover: an existing unmanaged dest moves to `<dest>.msw-orig`, recorded in state and restored on removal.
- Conflict: live was edited and the source also changed. Interactive mode offers overwrite, keep, diff or pull. Auto mode uses `--on-conflict=fail|overwrite|keep`, default `fail`.
- `msw files diff <dest>` shows a unified diff. `msw files pull <dest>` copies the live file back to the repo source (copy method only).

### `dconf`: GNOME

- Needs the `dconf` binary and a session bus: `DBUS_SESSION_BUS_ADDRESS`, falling back to `/run/user/$UID/bus`. Otherwise the module is skipped with a reason.
- YAML to GVariant (`internal/gvariant`):
  - bool becomes `true` or `false`
  - int becomes int32, float becomes double
  - string becomes `'...'`
  - a string list becomes `['a', 'b']`, `[]` becomes `@as []`
  - a map with only `gvariant: "..."` is passed through raw
- Schema-aware typing: parse `*.gschema.xml` from system and extension schema dirs. msw then encodes `uint32` and other types correctly and warns on unknown keys. This catches your current `.../input-sources/sources/per-window` typo; the real key is `.../input-sources/per-window`. Keys of extensions that are not installed yet are deferred.
- Observe: one `dconf dump <dir>/` per group.
- Compare through a GVariant normalizer that handles whitespace, quote style, `@as []` and type prefixes. Without it, `[ '<Alt>q' ]` against `['<Alt>q']` would drift forever.
- Apply: `dconf write`. On removal: restore `previous`, or `dconf reset`.

### `system`: Linux, systemd

- `hostname`: `hostnamectl set-hostname`, with an optional `/etc/hosts` `127.0.1.1` sync on Debian.
- `timezone`: `timedatectl set-timezone`. Validation checks `/usr/share/zoneinfo`.
- `locale`:
  - Debian: `/etc/locale.gen`, `locale-gen`, `update-locale`.
  - Fedora: implicit `glibc-langpack-<lang>`, then `localectl set-locale`.
- Optional `keymap` with `localectl set-x11-keymap`.

### `users`

- groups: read `id -nG`, add with `sudo usermod -aG`. msw prints a re-login notice.
- shell: read `getent passwd`, set with `sudo usermod -s`. The shell must be listed in `/etc/shells`.
- Dependencies are inferred or declared, as described in "Dependency graph".

### `services`: systemd

- System or user scope.
- Read `systemctl is-enabled` and `is-active`. Write with `enable|disable [--now]`, `start` and `stop`.
- The previous state is recorded and restored on removal.

### `update` (imperative)

- `msw update [selectors]` upgrades each manager in `update.managers` (default: all supported). Pins are excluded and holds are respected.
- It then refreshes state versions and prints old and new versions.
- `msw apply --update` runs it first, which replaces your `update` role.

## Privilege model

- Run msw as the user. Root is refused, except with `--allow-root`, which skips user-scope modules and is used in container tests.
- sudo is requested only when the run contains system-scope changes.
- Interactive mode runs `sudo -v` once on the TTY, with a keepalive every `privilege.keepalive` (default 60 s). Commands then run as `sudo -n <cmd>`. `privilege.method: "doas"` swaps the mechanism.
- Auto mode uses `sudo -n` from the start and fails fast if a password is needed.
- Commands, exit codes and timings are logged to `log.dir` (default `~/.local/state/msw/logs/<timestamp>-<spec>.log`) at `log.level`. Secret values and tokens are redacted.

## CLI

```
msw init [dir]                        scaffold repo: example spec, layers/, files/, .yamllint, .sops.yaml, schema, .gitignore
msw facts
msw validate [-s spec]                schema, merge conflicts, dependency graph, unknown dconf keys, style warnings
msw render [-s spec] [--explain]
msw plan [selectors] [flags]          --out plan.yaml saves the plan
msw apply [selectors|plan.yaml] [flags]
msw check [selectors]                 drift check, exit 2 if anything differs
msw refresh [selectors]               sync state with live, no system changes
msw update [selectors] [-y]
msw graph [selectors] [--dot]         dependency graph as text tree or Graphviz
msw import [--modules ...] [--out f]  live system to spec/layer YAML (onboarding)
msw bootstrap                         brew, flatpak, remotes only
msw state list|show|rm|import|mv|export [selectors|addr]
msw state encrypt|decrypt|rotate       convert or re-key an encrypted state file
msw config show|get|set|path|validate
msw decrypt <file|url> [-o out]       decrypted spec, layer or SOPS file (in-process)
msw secret encrypt|edit|set|rotate|updatekeys|list|check
msw cache list|clean                  remote source snapshots
msw files diff|pull <dest>
msw spec list|new <name>|edit|tree|mv [from] [to]
msw fmt [files] [--check] [--no-sort]
msw doctor
msw destroy [selectors]               double confirmation
msw schema | version | completion zsh|bash|fish
```

Flags:

- `-s/--spec <path|url>`, `--state <file>`, `-x/--skip <selector>` (repeatable), `--no-deps`, `--var k=v`
- `--refresh`, `--offline` (remote sources)
- `--identity <file>`, `--skip-sensitive`, `--show-sensitive`; `render --decrypt` (secrets)
- `-y/--auto-approve`, `--dry-run`, `--fail-fast`, `--on-conflict`, `--allow-collateral`, `--allow-downgrade`
- `--config <file>`, `-q`, `-v`/`-vv`, `--output-level <level>`, `--output text|json`, `--color auto|always|never`, `--detailed-exitcode`

Interactive mode is the default on a TTY:

- msw shows the plan, then asks `Apply 12 changes? [y/N/s]`. `s` opens a multi-select. Dependencies of selected changes are re-added automatically.
- It prompts for file conflicts, collateral removals and downgrades.

Auto mode is enabled by `-y`, by no TTY, or by `MSW_AUTO=1`. There are no prompts. Unresolved decisions fail, and sudo runs non-interactively.

Exit codes:

- 0: success, no changes
- 1: error
- 2: changes or drift present
- 3: blocked by a safety rail

Plan output:

```
repos.apt
  + hashicorp                    create      deb822 source + keyring
packages.system (apt)
  + terraform                    install     1.9.8-1 (pin 1.9.*), hold
  + htop                         install
  - vim                          uninstall   removed from spec (adopted)
        also removes: vim-runtime
  = curl                         adopt       already installed
users
  + msytnyk/group/libvirt        add         after packages.system:libvirt-daemon-system
services
  ~ keyd                         enable+start (dependency of selection)
dconf
  ~ /org/gnome/desktop/interface/enable-animations   true -> false
packages.brew
  ! lazygit                      reinstall   drift: missing on system

Plan: 4 to create, 2 to change, 1 to remove, 1 to adopt, 1 drift repair.
```

A saved plan has `kind: "plan"` and records the spec hash, the state lineage and serial, the selectors and the changes. `apply plan.yaml` refuses it when any of these moved.

## msw configuration

msw's own behaviour is set in `kind: "config"` files. The files share one settings schema. Each key has a **scope** that says where it may appear, so a committed repo file can never override machine-only facts such as binary paths or the source allowlist.

### Files and precedence

Later entries win:

1. Built-in defaults.
2. **User config:** `~/.config/msw/config.yaml`, machine-local and never committed. `--config <file>` or `MSW_CONFIG` overrides the path.
3. **Repo config:** `msw.yaml` at the root of the spec repo, committed, for shared policy. msw finds it by walking up from the spec's directory to the git root. For a remote spec, it is the `msw.yaml` at the snapshot root.
4. `settings:` in layers, then in the spec.
5. `MSW_*` environment variables, for example `MSW_OUTPUT_LEVEL=debug` or `MSW_STATE_ENCRYPT=true`.
6. CLI flags.

This is the git model: the user file holds personal defaults, and the repo file is the more specific one. Because of key scopes, the order matters only for shared keys.

### User config (`~/.config/msw/config.yaml`)

```yaml
---
kind: "config"
version: 1

repo: "~/dev/personal/workstation"
specs:
  debian: "debian.yaml"
  fedora: "https://github.com/<you>/workstation/blob/main/fedora.yaml"
state_paths:
  fedora: "~/dev/personal/workstation/fedora.state.yaml"  # override for a remote spec
skip:
  macbook:
    - "dconf"

output:
  level: "info"  # error | warn | info | debug | trace; -q = warn, -v = debug, -vv = trace
  format: "text"  # text | json
  color: "auto"  # auto | always | never
  show_unchanged: false
  timestamps: false
  progress: true  # spinner with the running task on a terminal

log:
  enabled: true
  dir: "~/.local/state/msw/logs"
  level: "debug"
  retention: "720h"  # 30d

interactive: "auto"  # auto (TTY detection) | always | never (same as -y)

privilege:
  method: "sudo"  # sudo | doas
  keepalive: 60  # 60s

binaries:  # skip PATH and known-location lookup
  sops: "/opt/homebrew/bin/sops"
  brew: "/home/linuxbrew/.linuxbrew/bin/brew"
  dnf: "/usr/bin/dnf5"
  yamllint: "/opt/homebrew/bin/yamllint"

secrets:
  enabled: true  # false: never decrypt; sensitive resources are skipped as with --skip-sensitive
  sops_age_key_file: "~/.config/sops/age/keys.txt"
  on_missing_key: "fail"  # fail | skip

sources:
  allow:
    - "github.com/<you>/*"
  cache_dir: "~/.cache/msw/sources"
  ref_ttl: 300  # 5m

state:
  backups: 5
```

### Repo config (`msw.yaml`)

```yaml
---
kind: "config"
version: 1

state:
  encrypt: true

lint:
  enforce: "error"  # off | warn | error
  engine: "builtin"  # builtin | yamllint
  config: ".yamllint"
  fmt_after_write: true

secrets:
  require_encrypted: true  # plaintext in secrets: is an error

removal:
  max_collateral: 5
  protected:
    - "gnome-core"
    - "sudo"
    - "systemd"

packages:
  autoremove: true
  apt_cache_ttl: 3600  # 1h
```

### Key scopes

| Key group | User config | Repo config | Layer / spec `settings` |
|---|---|---|---|
| `repo`, `specs`, `state_paths`, `skip.<hostname>` | yes | no | no (specs use a plain `skip:` list) |
| `output`, `log`, `interactive`, `privilege`, `binaries` | yes | no | no |
| `secrets.enabled`, `secrets.sops_age_key_file`, `secrets.on_missing_key` | yes | no | no |
| `sources.*` | yes | no | no |
| `state.backups` | yes | no | no |
| `state.encrypt`, `state.unencrypted_regex` | yes (default) | yes | spec only |
| `lint.*` | yes (default) | yes | no |
| `secrets.require_encrypted` | no | yes | yes |
| `removal.*`, `packages.*`, `brew.*`, `apply.*` | yes | yes | yes |

A key outside its scope is a validation error. For example, `binaries` in `msw.yaml` fails, because a committed file must not redirect which binaries run with sudo on every machine.

### Specific settings

**`binaries`:**

- Explicit paths are used before PATH lookup and the known brew locations. `MSW_BIN_<NAME>` overrides one entry, for example `MSW_BIN_SOPS`.
- msw checks that every override exists and is executable at startup.
- `msw doctor` prints each resolved binary and where its path came from.

**`lint`:**

- `enforce` sets what happens when a local spec or layer breaks the style rules on load: `off`, `warn` (default) or `error`, which blocks `validate`, `plan` and `apply`.
- `engine: "builtin"` is a Go checker for the rules in your `.yamllint`: document-start, quoted-strings, brackets, braces, truthy, octal-values, indentation, line-length, trailing-spaces, new-line-at-end-of-file, empty-lines, key-duplicates, comments, colons and hyphens. It reads the options from the file named in `lint.config`. A rule it does not implement produces one warning that suggests `engine: "yamllint"`.
- `engine: "yamllint"` runs the external binary (`binaries.yamllint`).
- Files msw writes always conform, whatever the setting.
- For remote specs, violations are only warnings, because you cannot fix them locally.

**`output` and `log`:**

- `output.level` sets console verbosity. `-q`, `-v`, `-vv` and `--output-level` override it.
- `output.format: "json"` gives machine-readable output. `--output json` sets it per run.
- The log file has its own `log.level`, so the console can stay quiet while the log keeps debug detail.
- Logs older than `log.retention` are deleted at startup.
- Redaction applies to both outputs.

**`interactive`:**

- `auto` uses TTY detection, as before.
- `never` makes every run behave as if `-y` were passed. Use it for a dedicated automation user.

### Commands

```
msw config show [--origin]                 effective settings; --origin shows the file, env or flag behind each value
msw config get <key>
msw config set <key> <value> --user|--repo  comment-preserving edit, scope-checked, lint-conformant output
msw config path                            config files in use, in precedence order
msw config validate                        schema and scope check of every config file in effect
```

`msw init` also writes a starter `msw.yaml`, and `msw doctor` includes `config show --origin`.

## Go project layout (`msw-conf`)

```
msw-conf/
  cmd/msw/main.go
  internal/
    cli/            cobra commands, selectors parsing, exit codes
    config/         settings schema, user and repo config discovery, key scopes, precedence with origins, get/set
    lint/           built-in checker for the .yamllint rule subset; external yamllint engine
    facts/          os-release (ID, ID_LIKE, VERSION_CODENAME, VERSION_ID), desktop, WSL, brew, bus, machine id
    spec/           types.go, load.go (over fs.FS), merge.go (provenance), when.go, interp.go, validate.go, render.go
    source/         ref parsing; local, github, gitlab, git, http fetchers; commit resolution; cache; safe extract
    secrets/        SOPS detect + in-process decrypt, ENC path capture, sensitivity tags, sops CLI wrapper, HMAC, redaction
    schema/         JSON Schema from spec types (+ embed)
    yamlout/        lint-conformant emitter; fmt.go (comment-preserving rewrite)
    resource/       Address, Selector, Desired, Live, Change, Result, Action
    graph/          DAG build (rules, inference, requires), validation, cycles, waves, selection closure
    engine/         planner.go, preflight.go, applier.go, planfile.go
    state/          model.go, store.go, lock.go, guard.go, migrate.go
    exec/           Runner (local, sudo keepalive, dry-run, fake), command log
    gvariant/       encoder + parser/normalizer
    keys/           OpenPGP key fetch, fingerprint verify, dearmor
    modules/
      registry.go
      system/ users/ services/
      repos/        apt.go dnf.go copr.go enable.go
      pkgsystem/    backend.go apt.go dnf.go
      brew/         brew.go bootstrap.go
      flatpak/
      files/        copy.go symlink.go template.go conflict.go
      dconf/        dconf.go schemas.go
    ui/             plan renderer, diff, prompts
  test/
    images/         debian.Containerfile fedora.Containerfile (user "tester", NOPASSWD sudo, dbus, dconf-cli)
    integration/    *_test.go (build tag integration, podman)
  testdata/         fixtures, golden outputs, yamllint.yaml
  docs/             plan.md, spec-reference.md (generated), modules.md
  .yamllint  .golangci.yml  .goreleaser.yaml  justfile  go.mod
```

Key interfaces:

```go
type Module interface {
    Name() string
    Rank() int
    Supported(f facts.Facts) (ok bool, reason string)
    Desired(s *spec.Spec, f facts.Facts) (Desired, error)                 // resources, absents, implicit injections
    Edges(d Desired, f facts.Facts) []graph.Edge                          // built-in + inferred dependencies
    Observe(ctx context.Context, rt *Runtime, q Query) (map[resource.Address]resource.Live, error)
    Compare(d resource.Desired, l resource.Live) (equal bool, diff []resource.AttrDiff)
    Precheck(ctx context.Context, rt *Runtime, a resource.Address) error   // deferred checks at apply time
    Removal(r state.Resource) resource.Action
    Preflight(ctx context.Context, rt *Runtime, cs []resource.Change) ([]resource.Warning, error)
    Apply(ctx context.Context, rt *Runtime, cs []resource.Change) []resource.Result
}

type Runner interface {
    Run(ctx context.Context, c Cmd) (Output, error) // Cmd{Argv, Env, Sudo, Stdin, Dir}
}
```

Dependencies (pure Go):

- `spf13/cobra`
- `goccy/go-yaml` (positions, strict duplicate keys, comment-preserving AST)
- `invopop/jsonschema`
- `ProtonMail/go-crypto`
- `github.com/getsops/sops/v3` (`decrypt` package; `nosopslib` build tag falls back to the sops CLI)
- `charmbracelet/huh` and `charmbracelet/lipgloss`
- `pmezard/go-difflib`
- `gofrs/flock`
- `golang.org/x/sync/errgroup`
- `google/uuid`
- `log/slog`

Go 1.27 is installed. Set `go 1.26` in `go.mod`.

## Migration from `ansiblefiles`

| Ansible | msw |
|---|---|
| `init_root.sh`, `init_user.sh` | gone: download one binary, then `msw apply` |
| `init_brew.sh`, `brew.yaml` | `layers/brew-cli.yaml` with `init: true` |
| role `update` | `msw update` / `msw apply --update` |
| roles `packages`, `system`, `user`, `flatpak` | `packages.system`, `system`, `users`, `packages.flatpak` |
| role `gnome` | `layers/gnome.yaml` |
| role `configs`, empty `dotfiles` | `files:` |
| Fedora playbook RPM URLs (RPM Fusion, vagrant) | package items with `source:` |
| Fedora playbook service disabling | `services:` with `enabled: false` |

Issues `msw validate` will report in your current files:

- `pass` and `pass-otp` are in both `install` and `remove`.
- dconf keys `.../input-sources/sources/per-window` and `.../sources/show-all-sources` use the wrong path.
- `/org/gnome/mutter/attach-modal-dialogs` appears twice.
- `docker-ls` appears twice in `brew.yaml`.
- `fzf` is in both the apt and brew lists. This is a cross-manager warning.
- Group `libvirt` has no provider. A `requires` on `libvirt-daemon-system` is needed.
- The brew role uses `become: true`. msw runs brew as the user.

Fresh machine: either `msw apply -s <github-url>` (see "Remote sources"), or clone the repo and run `msw apply` inside it. Secrets need the SOPS age key file or YubiKey first. Otherwise use `--skip-sensitive` on the first run.

## Roadmap

Each phase ends with a working binary and its acceptance check.

**Phase 0: skeleton**

- go.mod, cobra root, `version`, justfile, golangci-lint, goreleaser snapshot, `.yamllint`.
- Accept when: static binaries build for 4 targets and `just lint test` passes.

**Phase 1: specs, facts, YAML writer**

- Config system: user and repo config, key scopes, precedence with origins, env and flags, `binaries` resolution, `output` and `log` levels; `msw config show|get|path|validate`.
- Kinds, loader over `fs.FS` (layers, globs, cycles; remote fetchers plug in later without loader changes), merge with provenance, `when`/`match`, vars, validation, `render --explain`, schema, facts, `yamlout`.
- Commands: `facts`, `validate`, `render`, `schema`.
- Accept when: your configs are translated into a spec and layers; `validate` reports the issues above; render output is byte-stable and passes yamllint.

**Phase 2: engine, graph, state, system packages**

- Address and selectors, state store (lock, atomic write, guards, backups), dependency graph (rules, `requires`, validation, waves, selection closure, failure propagation), planner, applier, runner, apt and dnf backends with pinning and holds, collateral preflight.
- Commands: `plan`, `apply`, `refresh`, `graph`, `state list|show|rm`.
- Accept when, in Debian and Fedora containers:
  - the vim add, re-apply (empty plan) and remove scenario passes
  - a pin converges and the hold is visible in the package manager
  - `msw apply packages.system:htop` touches nothing else
  - `--skip packages.system` leaves both packages and their state entries untouched, and a skipped unsatisfied dependency fails at plan time
  - a protected collateral removal is blocked

**Phase 3: repos and package sources**

- apt deb822 plus keys, dnf repo files, COPR, enable, URL packages, repo-change cache refresh, reverse-order repo removal.
- Accept when:
  - HashiCorp repo plus pinned `terraform` installs in one apply on Debian and Fedora
  - removing both from the spec uninstalls the package before deleting the repo
  - COPR `atim/starship` works on Fedora

**Phase 4: brew and flatpak**

- Brew bootstrap, formulae and casks, taps, pin; flatpak init, remotes, scopes, mask; `bootstrap` command.
- Accept when:
  - a Debian container without brew gets brew plus the list from one apply
  - a macOS brew-only spec converges and other modules show `skipped`

**Phase 5: files and secrets**

- copy, symlink, template, directories, backups, conflicts, handlers, `files diff|pull`.
- SOPS:
  - in-process decryption of specs and layers (full or partial), `secrets:` map and SOPS file sources
  - ENC path capture and sensitivity propagation, `${secret.*}` and `{{ secret }}`, repo `auth`
  - HMAC state, redaction, style-only fmt for SOPS files
  - optional state encryption with stable re-encryption, `msw state encrypt|decrypt|rotate`, encrypted saved plans
- Commands: `msw decrypt`, `render --decrypt`, `--show-sensitive`, `msw secret ...` (delegating to sops). Measure binary size and decide on `nosopslib`.
- Accept when:
  - drift and conflict scenarios behave as specified, and removal restores backups
  - an encrypted `~/.ssh/config`, a corp apt repo with `auth` and a fully encrypted spec all converge
  - `msw decrypt` and `render --decrypt` output matches `sops decrypt`
  - a grep over plan output, `--output json`, logs and state finds no plaintext
  - without a key, the run fails, or skips the sensitive resources with `--skip-sensitive`
  - `msw secret encrypt` output passes yamllint and still decrypts (MAC valid)
  - with `state.encrypt: true`, changing one package changes only that resource's lines plus `mac` and `lastmodified` in the state diff, and `sops decrypt` on the state file matches `msw state show`

**Phase 6: remote sources**

- Reference parsing, GitHub and GitLab tarball fetchers with commit resolution, `git::` fetcher, plain HTTPS fetcher, snapshot cache, safe extraction, remote state location, `--refresh` / `--offline`, `sources.allow`, `cache` commands, `state export`.
- Accept when:
  - `msw apply -s <url>` against a local `httptest` server, and against a real public GitHub repo, loads relative layers, `files/` dirs and SOPS files from the snapshot
  - a saved plan applies the same commit after the branch moved
  - path-traversal archives are rejected

**Phase 7: desktop and system**

- dconf (encoder, normalizer, schema typing, deferred extension keys), system, users, services, inference rules.
- Accept when:
  - a fresh container gets the keyd chain (package, config file, service, group) from one apply in the right order
  - `msw apply services:keyd` alone pulls in package and file
  - the GNOME layer re-plans empty under `dbus-run-session`

**Phase 8: UX and maintenance**

- `update`, `import`, `check`, saved plans, select mode, prompts, `doctor`, `spec` commands, `fmt`, built-in lint engine with `lint.enforce`, `config set`, `destroy`, `--output json`, completions, `init`.
- Accept when: `msw import` on your laptop gives a spec whose plan is adopt-only.

**Phase 9: hardening and v1.0**

- Integration matrix (Debian trixie and Fedora latest in podman; macOS by hand), docs, migration of your three machines, retirement of the workstation roles in `ansiblefiles`, `v1.0.0`.

**Extensions** (done; design in [plan-extensions.md](plan-extensions.md))

- `scripts:` escape hatch (`creates`, `unless`, hash triggers, `undo`)
- `git:` repos module
- `downloads:` from GitHub releases or URLs
- `edits:` partial file management (ini, kv, toml, json, blocks, lines)
- `msw files add`, `msw record dconf`, dconf in `msw import`
- generations with history, diff and rollback
- secrets from `pass` / `passage`

**Later**

- macOS `defaults` module
- GNOME sugar (`gnome.extensions.enabled`, custom keybindings)
- `msw check` timer or launchd agent
- remote apply over SSH
- `self-update`

## Verification

- **Unit tests:**
  - merge, condition and interpolation tables
  - planner rows, one test per row of the three-way table
  - graph tests: inference, cycles, deferred checks, selection closure, reverse removal order, failure propagation
  - pin resolution per backend
  - GVariant round-trips and state migrations
  - golden outputs
  - source ref parsing and URL normalization (GitHub, GitLab, `git::`, plain HTTPS)
  - relative path resolution inside snapshots
  - extraction hardening: `..`, absolute paths, escaping symlinks, size limits
- **Secrets tests:**
  - fixtures encrypted with a test age key: full-file, `encrypted_regex`, binary file source, each SOPS format
  - ENC path capture, and sensitivity propagation through vars, templates and merge
  - fmt style-only round-trip keeps the MAC valid
  - stable re-encryption: unchanged leaves keep their exact ciphertext, changed leaves get new ciphertext, MAC valid, round-trip with the sops CLI
- **Config tests:**
  - precedence table: defaults, user, repo, layer, spec, env, flag, each with the reported origin
  - a scope violation in each file type fails, for example `binaries` in `msw.yaml`
  - `binaries` overrides are used; a missing or non-executable override fails
  - built-in lint agrees with `yamllint -c .yamllint` on a corpus of passing and failing fixtures
  - HMAC stability
  - a canary plaintext is searched for in plan text, `--output json`, logs, state and temp dirs after a run, and must not be found
  - `${secret.*}` in a forbidden field fails validation
- **Remote tests:** an `httptest` server serves fake GitHub API and codeload endpoints, with a tarball fixture. Tests cover commit pinning, saved-plan replay after the branch moves, `--offline` fallback, and token redaction.
- **Command tests:** the fake runner asserts exact argv, for example `apt-get install -y -q terraform=1.9.8-1`, and parses fixture outputs (`dpkg-query`, `apt-cache madison`, `brew info --json=v2`, `flatpak list`, `dconf dump`).
- **Integration tests** (`just itest-debian`, `just itest-fedora`):
  - podman containers run as user `tester` with passwordless sudo
  - scenarios: add, re-apply, remove, drift, conflict, collateral block, repo plus pinned package, keyd dependency chain, targeted apply, brew bootstrap
  - after every apply the harness requires `msw plan --detailed-exitcode` to exit 0 (idempotence)
- **YAML:** `yamllint -c .yamllint` passes on all examples, golden outputs, generated state and plan files, and `msw init` output.
- **Manual:**
  - Debian laptop: `msw import`, then `msw plan` (adopt only), then `msw apply` (zero system changes). Then run the vim and keyd scenarios.
  - macOS: a brew-only spec converges.
  - Remote: `msw plan -s https://github.com/<you>/workstation/blob/main/debian.yaml` on the laptop matches the plan from the local checkout at the same commit.
  - Secrets: a SOPS file decrypts with the YubiKey age plugin.

## After approval

Save this plan as `docs/plan.md` in `msw-conf`. Implement Phase 0, then stop for review before Phase 1. Nothing is committed without your confirmation.
