# msw user guide

msw configures a workstation from YAML, the way Terraform configures infrastructure. You describe the machine in a **spec**, msw compares it with the live system and its **state file**, shows a **plan**, and **applies** only what differs. It manages system packages (apt, dnf), Homebrew, Flatpak, package repositories, users and groups, dotfiles and system files, single keys in files it does not own, release downloads, git clones, scripts, systemd services, GNOME dconf settings and basic system settings (hostname, timezone, locale). Every apply is recorded as a generation you can compare and roll back to.

Contents:

1. [Install](#install)
2. [Concepts](#concepts)
3. [First run](#first-run)
4. [Writing specs](#writing-specs)
5. [Modules](#modules)
6. [Plan and apply](#plan-and-apply)
7. [Targeting and skipping](#targeting-and-skipping)
8. [State](#state)
9. [Generations and rollback](#generations-and-rollback)
10. [Secrets](#secrets)
11. [Remote specs](#remote-specs)
12. [Configuration](#configuration)
13. [Formatting and linting](#formatting-and-linting)
14. [Safety rails](#safety-rails)
15. [Troubleshooting](#troubleshooting)

The module reference with addresses and removal behaviour is in [modules.md](modules.md).

## Install

Build from source with Go 1.26 or newer:

```bash
git clone git@github.com:iaroki/msw-config.git && cd msw-config
just build                 # ./bin/msw
install -m 0755 bin/msw ~/.local/bin/msw
```

`just build-all` cross-compiles static binaries for linux and darwin, amd64 and arm64, into `dist/`. The binary has no runtime dependencies. It calls the tools it manages (`apt-get`, `dnf`, `brew`, `flatpak`, `systemctl`, `dconf`) and `sudo` for system changes.

Shell completion: `msw completion zsh > "${fpath[1]}/_msw"` (also `bash`, `fish`).

## Concepts

| Term | Meaning |
|---|---|
| Spec | `kind: "spec"`. The root file for one machine, for example `debian.yaml`. It is what you apply. |
| Layer | `kind: "layer"`. A reusable part (a shared brew list, GNOME settings). It is only included, never applied directly. |
| State | `<spec>.state.yaml` next to the spec. What msw manages and the last-known attributes. Commit it. |
| Module | A management area: `system`, `repos.apt`, `repos.dnf`, `repos.copr`, `repos.enable`, `packages.system`, `packages.brew`, `packages.flatpak`, `users`, `files`, `services`, `dconf`. |
| Address | One resource: `<module>:<id>`, for example `packages.system:vim`, `files:~/.zshrc`, `services:keyd`, `dconf:/org/gnome/mutter/edge-tiling`. |
| Selector | A CLI filter: a module prefix (`packages`), an address, or a glob (`dconf:/org/gnome/desktop/wm/*`). |
| Facts | What msw detects about the machine: OS, distro, version, codename, arch, desktop, WSL, package managers, hostname. `msw facts` prints them. |

msw only touches what the spec or the state mentions. A package you install by hand is ignored until you add it to the spec (unless you opt into `exclusive: true`, see [Packages](#packages)).

For every address msw compares three things: the spec (desired), the state (what msw did last time) and the live system:

| In spec | In state | Live | Action |
|---|---|---|---|
| yes | no | absent | create |
| yes | no | present | adopt: record it, change only what differs |
| yes | yes | absent or changed | repair drift |
| no | yes | present | remove (per the removal policy in [modules.md](modules.md)) |
| no | yes | absent | forget |
| `remove:` list | any | present | remove |

## First run

Scaffold a spec repository for this machine:

```bash
msw init ~/workstation
cd ~/workstation
```

`init` asks for the spec name; the default is the hostname, and `--name` sets it without asking. It writes:

| File | Purpose |
|---|---|
| `<name>.yaml` | the spec for this machine, with a `match:` for its OS |
| `layers/base.yaml` | a starter layer the spec includes |
| `files/` | sources for managed files |
| `msw.yaml` | repo config: lint, removal policy, state encryption, and `machines.<name>.hostname` for this machine |
| `.yamllint`, `.sops.yaml`, `.gitignore` | lint rules, SOPS recipients (with a rule that encrypts only the hostnames in `msw.yaml`), ignores |

Run `init` again on another machine to add its spec and `machines` entry to the same repo.
| `msw.schema.json` | JSON schema for editor completion |

If you already have a configured machine, import what you installed instead of typing it:

```bash
msw import -o layers/imported.yaml
```

The import lists only what you installed yourself: system packages marked manual that nothing else depends on (minus the base system), top-level Homebrew formulae and casks with their taps and pins, and Flatpak apps. Review the file, then include it from the spec:

```yaml
include:
  - "layers/base.yaml"
  - "layers/imported.yaml"
```

Now look at the plan. On a machine that already matches, every line is an adopt:

```bash
msw plan
msw apply
```

msw finds the spec from `-s <path|url>`, then `MSW_SPEC`, then `specs.<hostname>` in the user config, then the `machines` entry for the hostname in `msw.yaml`, then `<repo>/<hostname>.yaml` (with `repo:` from the user config), then `./<hostname>.yaml`. For `machines`, msw reads the `msw.yaml` of `repo:`, then the one of the working directory (both found by walking up to the git root).

### Machines and spec names

Several machines can share one repo and its `msw.yaml`. `machines` maps each hostname to a spec, so a spec can keep its name when the hostname changes:

```yaml
machines:
  home:                       # home.yaml, state in home.state.yaml
    hostname: "www"
  work:
    hostname: "dukebook"
    spec: "hosts/work.yaml"   # default: <name>.yaml next to msw.yaml
```

The hostname is a value, not a key, because SOPS encrypts values only. To hide the hostnames, encrypt `msw.yaml` with the `.sops.yaml` rule from `msw init` (`path_regex: "(^|/)msw\\.yaml$"`, `encrypted_regex: "^hostname$"`):

```bash
msw secret encrypt msw.yaml --in-place
msw secret edit msw.yaml        # later changes; msw config set --repo refuses an encrypted msw.yaml
```

msw decrypts `msw.yaml` in memory, so every command run in that repo then needs your age key.

When an apply changes `system.hostname` and the spec can no longer be found by the new hostname, msw prints what to change: the `machines` entry, or a rename.

`msw spec mv <from> <to>` renames a spec and its state file. Both names are required:

```bash
msw spec mv www home            # www.yaml -> home.yaml, www.state.yaml -> home.state.yaml
msw spec mv www home --dry-run  # list the changes only
```

`from` is a spec name or path; `to` is the new name, without a directory. The spec stays in its directory, so its includes still resolve. Files that git tracks move with `git mv`. The state backups move too. `name:` follows when it matched the file name. The command also updates `machines` entries in a plaintext `msw.yaml`, and `specs.*` and `state_paths.<name>` in the user config. `skip.<hostname>` follows only when `to` is this machine's hostname. For an encrypted `msw.yaml`, it prints the edit to make with `msw secret edit`.

On a fresh machine where Homebrew or Flatpak are missing, `msw bootstrap` installs only the package managers and Flatpak remotes, so you can check the full plan afterwards.

## Writing specs

Every file starts with `---` and declares its `kind` and `version`. Strings are double-quoted, lists are block style (see [Formatting and linting](#formatting-and-linting)).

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
  - path: "layers/gnome.yaml"
    when:
      desktop: "gnome"

vars:
  user: "alice"
  terminal: "alacritty"

settings:
  packages:
    autoremove: true
  skip:
    - "packages.flatpak"

packages:
  system:
    install:
      - "git"
      - "zsh"
      - debian: "7zip"
        fedora: "p7zip-plugins"
```

Top-level keys: `kind`, `version`, `name`, `description`, `match` (specs only), `include`, `vars`, `secrets`, `settings`, `requires`, `when` (layers only), `blocks`, `system`, `repos`, `packages`, `users`, `files`, `services`, `dconf`, `update`, `hooks`. Unknown keys are an error.

### Includes and merging

- An include is a path or glob relative to the including file, a URL (see [Remote specs](#remote-specs)), or a map with `path` and `when`.
- Precedence: the spec wins over layers, and a later layer wins over an earlier one.
- Maps (`vars`, `settings`, `services`, `dconf`, `repos.*`, `requires`) merge deeply; `users` merge by `name`.
- Package lists are a union. `exclude:` in a package section drops an inherited item. The same name in `install` and `remove` is an error.
- Every file is interpolated before it is merged, so duplicates, `exclude:` and conflicts compare resolved names. When two files list one package with different versions, the higher-precedence one wins with a warning.
- Lists that merge as a union: package `install`, `remove` and `exclude`, brew `taps`, `repos.copr`, `repos.enable`, hooks, `settings.skip` and `update.managers`. Any other list, such as `settings.removal.protected` or a dconf list value, is replaced by the higher-precedence file.
- Two layers that put different sources on one file destination are an error, unless the spec itself sets that destination.
- `msw render --explain` prints the merged spec with the `file:line` behind every value.

### Conditions

`match:` in a spec must hold, otherwise the run fails (it stops you applying the macbook spec on the Fedora box). `when:` skips an include, a layer, a block, a package item, a file entry, a user, a user group, a service or a repo when it does not hold.

```yaml
when:
  os: "linux"
  distro:
    - "debian"
    - "ubuntu"
  desktop: "gnome"
  hostname: "!work-*"
  wsl: false
  spec: "debian.yaml"
```

Keys combine with AND, a list means OR, values are globs, and `!` negates. `distro` also matches `ID_LIKE`, so `debian` matches Ubuntu. `spec` is the spec being applied: its file name (`mbpmacos.yaml`), the file name without `.yaml` or `.sops.yaml` (`mbpmacos`), or its `name:`. It lets a shared layer hold what only one spec wants. `spec` is not allowed in `match`.

`blocks:` puts one condition on a group of settings instead of a `when:` on every item. Each block has a `when:` and any of `vars`, `secrets`, `settings`, `requires`, `system`, `repos`, `packages`, `users`, `files`, `services`, `dconf`, `update` and `hooks`:

```yaml
blocks:
  - when:
      spec: "mbpmacos.yaml"
    packages:
      brew:
        install:
          - "asmvik/formulae/skhd"
          - "asmvik/formulae/yabai"
    files:
      user:
        files/skhd/skhdrc: "~/.config/skhd/skhdrc"
  - when:
      os: "linux"
      desktop: "gnome"
    services:
      keyd:
        enabled: true
```

- Blocks whose `when` holds merge into their file in order, and a block wins over the rest of the file: a package item replaces the file's item of the same name, and a file entry replaces the file's entry for the same dest.
- Items inside a block can still carry their own `when:`.
- A block cannot hold `include` (use an include with `path` and `when`), `match`, `name` or another block.

### Variables

`${name}` refers to `vars`. Built-ins: `${facts.home}`, `${facts.user}`, `${facts.hostname}`, `${facts.distro}`, `${facts.codename}`, `${facts.version}`, `${facts.arch}`, `${facts.spec}`, `${env.NAME}` and `${secret.name}`. `facts.spec` is the spec being applied, as its file name without `.yaml` or `.sops.yaml` (`macbook` for `macbook.yaml`); layers see the spec that includes them. `--var name=value` overrides a variable for one run. Write `$${` for a literal `${`. An unknown variable is an error. Map keys are never interpolated; only values are.

### Dependencies

msw orders work by a dependency graph. Most edges are inferred: packages wait for their repos, a service waits for the package with its name, a user group waits for the package that creates it, GNOME extension settings wait for the extension package. Add the rest with `requires:` on an item, or in the top-level map for resources without an item form:

```yaml
services:
  keyd:
    enabled: true
    requires:
      - "files:/etc/keyd/default.conf"

requires:
  "dconf:/org/gnome/shell/extensions/just-perfection/*":
    - "packages.system:gnome-shell-extension-just-perfection"
```

`msw graph` prints the graph (`--dot` for Graphviz). A missing dependency is reported at plan time with a hint.

## Modules

### System

Linux with systemd only.

```yaml
system:
  hostname: "debian"
  timezone: "Europe/Kyiv"
  locale: "en_US.UTF-8"
  keymap: "us"
```

### Repositories

```yaml
repos:
  apt:
    hashicorp:
      uris: "https://apt.releases.hashicorp.com"
      suites: "${facts.codename}"
      components: "main"
      key_url: "https://apt.releases.hashicorp.com/gpg"
      key_fingerprint: "D55C0D1AC78A8D8126CB631CFC9CA96ACA026560"
  dnf:
    hashicorp:
      baseurl: "https://rpm.releases.hashicorp.com/fedora/$releasever/$basearch/stable"
      gpgkey: "https://rpm.releases.hashicorp.com/gpg"
      key_fingerprint: "D55C0D1AC78A8D8126CB631CFC9CA96ACA026560"
  copr:
    - "atim/starship"
  enable:
    - "fedora-cisco-openh264"
  release:
    rpmfusion-free:
      package: "rpmfusion-free-release"
      url: "https://mirrors.rpmfusion.org/free/fedora/rpmfusion-free-release-${facts.version}.noarch.rpm"
      key_fingerprint: "E9A4 91A3 DE24 7814 E7E0 67EA E06F 8ECD D651 FF2E"
    rpmfusion-nonfree:
      package: "rpmfusion-nonfree-release"
      url: "https://mirrors.rpmfusion.org/nonfree/fedora/rpmfusion-nonfree-release-${facts.version}.noarch.rpm"
      key_fingerprint: "79BD B88F 9BBF 7391 0FD4 095B 6A2A F961 9484 3C65"
```

- apt repos become deb822 files `/etc/apt/sources.list.d/msw-<name>.sources` with a keyring in `/etc/apt/keyrings/`. The key comes from `key_url` or an inline `key:`, and msw checks `key_fingerprint` before trusting it.
- dnf repos become `/etc/yum.repos.d/msw-<name>.repo`. Inline `source:` works for both when you need full control.
- Private repos take an `auth` map with `login` and `password`; put the password in a secret (see [Secrets](#secrets)).
- The section for the other package manager is skipped and need not be complete, so one layer can carry apt and dnf variants.
- `release` installs a repo that ships as a release package (RPM Fusion, EPEL-style repos). msw downloads `url`, checks that the package is the named `package` and that its signature verifies against `key_fingerprint`, imports that key into rpm and installs the file with dnf. Nothing is installed when the check fails. The key comes from the package itself (its `/etc/pki/rpm-gpg/` files) unless `key_url` names it; only a key with the given fingerprint is trusted. The fingerprints above are the RPM Fusion keys for Fedora 33 and later, from <https://rpmfusion.org/keys>.
- A release repo counts as present when its exact package is installed and the repos of its `.repo` files are enabled. A disabled one is repaired by enabling those repos, so a hand-made setup is adopted without reinstalling. After a change msw refreshes their metadata.
- Packages from a release repo name it in `requires:` (for example `"repos.release:rpmfusion-free"`). Until the repo exists their availability is shown as "resolved after repo setup" and checked again right before their transaction.
- Dropping a release repo removes its package with `dnf remove`. That is blocked while a package the spec installs still comes from one of its repos.
- A release package that `packages.system` used to install is handed over to `repos.release` without being reinstalled. apt skips `repos.release`.

### Packages

```yaml
packages:
  system:
    install:
      - debian: "build-essential"
        fedora: "@development-tools"
      - name: "corp-vpn"
        source: "https://downloads.example.com/corp-vpn_amd64.deb"
        sha256: "<sha256 of the file>"
      - name: "terraform"
        repo: "hashicorp"
        version: "1.9.*"
        hold: true
      - "vim"
    remove:
      - "libreoffice*"
      - "thunderbird"
  brew:
    init: true
    taps:
      - "hashicorp/tap"
    install:
      - "hashicorp/tap/terraform-ls"
      - "neovim"
      - name: "pass"
        when:
          os: "darwin"
  flatpak:
    init: true
    install:
      - "org.mozilla.firefox"
```

- Item forms: a plain name, a per-distro map (a missing distro skips the item there), or the full form with `name`, `version`, `hold`, `repo`, `source`, `sha256`, `when`, `requires`, and on dnf `replaces`, `weak_deps`, `exclude_packages`.
- On dnf, `@name` installs a comps group and `@^name` an environment group.
- A name that another package provides (`vim` is `vim-enhanced` on Fedora) is matched to the installed provider. Items with `replaces` are matched by exact name only, so a package that merely provides `ffmpeg` never counts as `ffmpeg`.
- Plan checks that every package to install exists in the enabled repos and that dnf can resolve it, so a misspelled name (`gstreamer1-plugins-libav` instead of `gstreamer1-plugin-libav`) is blocked at plan time instead of failing the apply.
- Homebrew loads formulae and casks of a third-party tap only once it is trusted (`brew trust`). msw trusts every tap in `taps:` and every tap an `owner/tap/name` item needs, before it installs from it; the plan shows `tap+trust` or `trust`. A formula already installed from a tap that is not trusted yet is adopted, not installed again. A tap whose items you trusted one by one (`brew trust --formula`) is left as it is. Untapping a tap also removes its trust. A brew without `brew trust` loads every tap, and msw skips the step.

#### Replacing packages (dnf)

```yaml
packages:
  system:
    install:
      - name: "ffmpeg"
        replaces:
          - "ffmpeg-free"
          - "lib*-free"
        requires:
          - "repos.release:rpmfusion-free"
      - name: "intel-media-driver"
        replaces:
          - "libva-intel-media-driver"
        requires:
          - "repos.release:rpmfusion-nonfree"
      - name: "@multimedia"
        weak_deps: false
        exclude_packages:
          - "PackageKit-gstreamer-plugin"
          - "libva-intel-media-driver"
        requires:
          - "packages.system:ffmpeg"
          - "packages.system:intel-media-driver"
```

- `replaces` lists packages the item takes the place of, by exact RPM name or glob. The first exact name is the primary old package.
- Old installed and target missing: one atomic `dnf swap <old> <new> --allowerasing`, shown as `~ ffmpeg (replaces ffmpeg-free)` with every erased package listed under it. Target already installed: adopted. Neither installed: installed with `--allowerasing`. Both installed: the old package is removed.
- Globs only permit removals within that transaction; they never remove anything on their own. `--allowerasing` is used only for items with `replaces`.
- Each swap is simulated at plan time. Anything it would erase that `replaces` does not match is collateral (see [Safety rails](#safety-rails)).
- A failed swap leaves state unchanged and reports dnf's error; the next run plans it again. If the old package comes back later, the plan shows the swap again.
- Dropping the item swaps back to the primary old package. Anything else the swap back erases, such as libraries the replacement brought in (RPM Fusion's `ffmpeg-libs`), is collateral.
- `weak_deps: false` installs without weak dependencies (`--setopt=install_weak_deps=False`). `exclude_packages` passes `--exclude=` for that item's transaction only; it is separate from the section's `exclude:` list. Excluded group packages are not drift. Items with different options never share a transaction.
- A package both in `install` and matched by another item's `replaces`, two items that replace each other, and `replaces` on a group are validation errors. These options are dnf-only: on apt, skip the item with `when:`.
- `version` is an exact version or a glob; msw installs or downgrades to reach it. `hold: true` locks the package (`apt-mark hold`, `dnf versionlock`, `brew pin`, `flatpak mask`). Brew does not support `version`; use a versioned formula such as `postgresql@16`.
- `remove:` uninstalls packages even though msw never installed them. Globs match installed packages.
- A package you drop from `install` is uninstalled if msw installed or adopted it. Packages pulled in as dependencies are kept.
- Adopting a package marks it as manually installed (`apt-mark manual`, `dnf mark install` or `dnf mark user` on dnf5, `brew tab --installed-on-request`) when the package manager had it as a dependency, so autoremove keeps it.
- `exclusive: true` on a section makes the list authoritative: installed top-level packages that you installed yourself and that are not listed are removed (like `brew bundle --cleanup`). Dependencies and the base system are never candidates. Off by default.
- A glob in `remove:` or `exclusive: true` never removes an Essential, required, important or `removal.protected` package: msw keeps it and says so. Naming such a package exactly is blocked (see [Safety rails](#safety-rails)).
- `packages.brew.init: true` installs Homebrew if it is missing. Brew never runs through sudo.
- `packages.flatpak.init: true` installs flatpak and the Flathub remote. Other remotes go under `remotes`, as a map of name to `url`; `scope: "user"` installs per user. A listed remote that exists but is disabled is enabled.

### Users

```yaml
users:
  - name: "${facts.user}"
    shell: "/usr/bin/zsh"
    groups:
      - "dialout"
      - name: "docker"
        requires:
          - "packages.system:docker.io"
    remove_groups:
      - "games"
```

Group changes take effect after you log in again; msw says so. A group must already exist, or come from a package of the same name or one named in the group's `requires:` (like `docker` above); otherwise the plan says which `requires:` to add. Dropping a group from the spec only forgets it; `remove_groups` removes membership.

### Files

```yaml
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
      on_change: "systemctl restart keyd"
```

- The key is the source path, relative to the file that declares it, so layers carry their own files. The short form is `source: "dest"`.
- A source can also be absolute, start with `~/`, or use environment variables: `$HOME/dotfiles/zshrc`, `${env.XDG_CONFIG_HOME}/nvim/`. An unset variable is an error and `$$` is a literal `$`. Any other `${...}` stays as written, because keys are not interpolated. Remote specs accept only relative sources.
- `method`: `copy` (default), `symlink`, or `template` (Go `text/template` with `.Vars`, `.Facts`, `.Env` and `{{ secret "name" }}`). Facts use Go field names: `{{ .Facts.Hostname }}`, `{{ .Facts.Spec }}`.
- A directory source manages every file in it; `ignore:` adds glob exclusions.
- `user` files are written as you; `system` files through sudo, with `mode`, `owner` and `group`.
- An existing file that msw takes over is moved to `<dest>.msw-orig` and restored when you drop the entry.
- If both the live file and the source changed since the last apply, that is a conflict. `msw plan` shows it as `resolve`; interactive `apply` then asks: overwrite, keep, diff, or pull the live file back into the source. Auto mode fails unless `--on-conflict overwrite|keep`.
- `msw files diff <dest>` shows the difference; `msw files pull <dest>` copies a live edit back to the source. `--diff` on `plan`, `apply` or `check` prints the same diff under every file that changes.
- In those diffs a template's secrets and sensitive vars appear as `(sensitive:name)`, on both the live and the new side. A live value in a line of the same shape that no longer matches the secret shows as `(sensitive:name, changed)`; other live text is shown as is. SOPS sources and sensitive inline `content` only say `content differs (sensitive)`. `--show-sensitive` shows the real values.
- `on_change` runs once after the file changes.

**Adding files you already have.** `msw files add` copies live files into the repo and writes the entries for you:

```bash
msw files add ~/.zshrc ~/.config/alacritty         # files/zshrc, files/alacritty/
msw files add /etc/keyd/default.conf                # files/etc/keyd/default.conf, system scope
msw files add ~/.gitconfig --method template        # files/gitconfig.tmpl
msw files add ~/.ssh/config --encrypt               # files/ssh/config.sops, encrypted before it lands in the repo
msw files add ~/.config/nvim --to layers/dev.yaml --ignore "lazy-lock.json"
```

- The source path drops `~/`, a leading `.config/` and the leading dot; system files keep their full path under `files/`. `--as` picks another source path.
- The entry goes into the root spec, or the local layer named by `--to`, with its comments kept. A system file records `mode`, `owner` and `group` when they are not the defaults; a file only root can read is read through sudo.
- `--method symlink` replaces the live file with a link on the next apply; the original is kept as `<dest>.msw-orig`.
- Paths that look secret (`.ssh/`, `.netrc`, `*token*` and similar) get a warning unless you pass `--encrypt`. A file that is not world-readable is written `0600` in the repo.
- msw refuses remote specs, SOPS files as `--to`, dests that `files` or `edits` already manage, and existing sources unless `--force`. Afterwards `msw plan` shows adopt only.

### Services

```yaml
services:
  keyd:
    enabled: true
    running: true
  syncthing:
    scope: "user"
    enabled: true
    running: true
  libvirtd:
    enabled: true
    package: "libvirt-daemon-system"
```

The unit must exist or come from a package in the spec (`syncthing` above needs the `syncthing` package). `enabled` means enabled at boot (`enabled-runtime` counts as disabled). Static, indirect, generated and alias units cannot be enabled, so `enabled:` on them is an error; use `running:` only. A unit that exits within a second of starting fails the apply; msw still records its previous state. Dropping a service restores its previous enabled and running state.

### GNOME settings (dconf)

```yaml
dconf:
  /org/gnome/desktop/interface:
    enable-animations: false
    clock-show-weekday: true
  /org/gnome/desktop/wm/keybindings:
    close:
      - "<Alt>q"
    switch-applications: []
  /org/gnome/desktop/input-sources:
    sources:
      gvariant: "[('xkb', 'us'), ('xkb', 'ua')]"
```

Groups look like `dconf dump`. YAML values become GVariant; installed GSettings schemas decide exact types and catch typos in key names. Schemas are found as GLib finds them: `GSETTINGS_SCHEMA_DIR`, then `XDG_DATA_HOME` and `XDG_DATA_DIRS`, plus GNOME Shell extension schema directories. A map with only `gvariant: "..."` passes a raw value, which must match the schema type. Plans and state show type annotations where the plain text would be ambiguous (`uint32 300`, `@as []`), and a live value of the wrong type is drift that msw rewrites. Needs a GNOME session bus; otherwise the module is skipped with a reason. Dropping a key restores the value it had before msw changed it.

**Recording settings.** Finding the key behind a switch in GNOME Settings is tedious, so let msw watch:

```bash
msw record dconf                                   # change settings, then Ctrl-C; prints a layer
msw record dconf /org/gnome/desktop -o layers/gnome.yaml --duration 5m
msw record dconf --into layers/gnome.yaml          # merge into an existing file, keeping comments
```

msw dumps dconf before and after, so the result holds the final values, not every intermediate step. A key you reset to its default becomes a removal with `--into`, or a comment in new output. Window sizes, recent files, history and similar noise are left out; `--all` keeps them and `dconf.ignore` in the config adds patterns. `--into` refuses SOPS files. No spec is needed except for `--into`.

**Importing settings.** `msw import` includes the dconf keys you changed from their schema defaults, with the same ignore list, next to the packages you installed:

```bash
msw import --modules dconf -o layers/gnome.yaml
```

Values become plain YAML where they round-trip exactly; anything else, such as variants or tuples, is written as `gvariant: "..."`.

### Downloads

Binaries, fonts and tarballs from GitHub releases or any HTTPS URL:

```yaml
downloads:
  lazygit:
    github: "jesseduffield/lazygit"
    version: "v0.44.1"
    asset: "lazygit_*_Linux_x86_64.tar.gz"
    extract: "lazygit"
    sha256: "0f6b...e1"
  fira-code:
    url: "https://github.com/ryanoasis/nerd-fonts/releases/download/v3.2.1/FiraCode.zip"
    extract: "*.ttf"
    dest: "~/.local/share/fonts/FiraCode/"
    on_change: "fc-cache -f"
  nvim:
    github: "neovim/neovim"
    version: "v0.10.2"
    asset: "nvim-linux-x86_64.tar.gz"
    dest: "~/.local/opt/nvim/"
    links:
      "~/.local/bin/nvim": "bin/nvim"
```

- `github` or `url` (HTTPS only). `version` defaults to `latest`; a tag with or without the `v` prefix works.
- `asset` is a glob that must match exactly one release asset. Without it, msw picks the asset for this OS and architecture and skips checksums, signatures, SBOMs and distro packages. When several assets fit, the error lists them.
- `extract` is a glob of files to take from an archive (`.tar.gz`, `.tar.bz2`, `.tar.xz`, `.tar.zst`, `.zip`, `.gz`). It defaults to a file named like the entry. A plain binary asset is installed as is.
- `dest` defaults to `~/.local/bin/<name>`. A trailing `/` is directory mode: the whole archive is unpacked there with its single top directory stripped, and `links` add symlinks into it. A dest outside your home is written through sudo.
- `mode` (quoted octal) sets the file mode; binaries default to `0755`.
- **Checksums.** msw checks `sha256` from the spec, else GitHub's asset digest, else a checksums file in the release (`checksums.txt`, `SHA256SUMS`, `<asset>.sha256`). With none of those it installs with a notice and records the sha256 it saw; later downloads of the same URL must match it. `downloads.require_checksum: true` turns the notice into an error.
- **Versions.** A pinned version converges on `apply`, up or down; a downgrade asks first, as for packages. A `latest` entry resolves once, when it is installed. After that, plans need no network, and `msw update downloads` (or `apply --update`) moves it to a newer release.
- An existing file at a file-mode dest is moved to `<dest>.msw-orig` and restored when you drop the entry; an existing `<dest>.msw-orig` blocks the plan instead of being overwritten. A non-empty directory-mode dest blocks the plan unless `force: true`.
- Changing `dest` moves the install: the old place is cleaned up and its original restored, and the new place gets the same take-over and non-empty checks.
- Directory mode keeps the symlinks inside the archive (`bin/npm -> ../lib/...`); with `extract`, or in file mode, a symlink is installed as the file it points to.
- Installed files that were deleted or changed are drift: `apply` reinstalls them. Dropping the entry removes the files, links and the directories msw created, and runs `on_change`.
- Assets are cached in `~/.cache/msw/downloads` (`downloads.cache_dir`); `--offline` installs from the cache only. `MSW_GITHUB_TOKEN` or `GITHUB_TOKEN` raises GitHub's API rate limit.

### Git repositories

```yaml
git:
  ~/.tmux/plugins/tpm:
    repo: "https://github.com/tmux-plugins/tpm"
    ref: "v3.1.0"
    depth: 1
  ~/.oh-my-zsh: "https://github.com/ohmyzsh/ohmyzsh"
  ~/src/dotfiles:
    repo: "git@github.com:alice/dotfiles.git"
    ref: "main"
    submodules: true
```

- The key is the destination. The short form is `dest: "repo"`, which follows the default branch.
- `ref` is a tag, a commit or a branch. A tag or commit is a pin: `apply` checks it out, and moves the clone back when HEAD drifts. A branch or the default branch is cloned once; `msw update git` fast-forwards it (`pull --ff-only`). Changing `ref` to another branch switches to it.
- `depth` makes a shallow clone; it cannot be combined with a commit ref. `submodules: true` clones and updates submodules.
- An existing clone with the same origin is adopted. A dest that is not a git repository, a clone of a different origin, and a clone with local changes all block the plan.
- Dropping an entry deletes the clone only if msw created it and nothing would be lost: no modified, untracked or ignored files (an ignored `.env` counts), no stash, no linked worktrees, no commits missing from a remote. Otherwise msw forgets it and says why.
- Switching to a branch never drops local commits: if the local branch has commits that are not on the remote, the apply fails and says so.
- msw runs git as your user, never through sudo, with `GIT_TERMINAL_PROMPT=0`; private repos use your SSH agent or credential helper. A `git` package in the spec is installed first.

### Partial file edits

`edits` changes single keys, blocks or lines in files that something else owns, such as `/etc/dnf/dnf.conf` or VS Code's `settings.json`. Use `files` when msw should own the whole file.

```yaml
edits:
  /etc/dnf/dnf.conf:
    format: "ini"
    set:
      main:
        max_parallel_downloads: 10
        defaultyes: true
  /etc/default/grub:
    format: "kv"
    set:
      GRUB_TIMEOUT: "2"
    unset:
      - "GRUB_HIDDEN_TIMEOUT"
    on_change: "update-grub"
  ~/.config/Code/User/settings.json:
    set:
      editor.fontSize: 14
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

- **Formats.** `ini` (sections are maps, keys before the first section are top-level scalars), `kv` (flat `key=value`), `toml` (nested maps become tables), `json` (comments and trailing commas are kept; dotted keys are literal key names). `.ini`, `.toml`, `.json` and `.jsonc` set the format; any other file is `text`, which takes only `blocks` and `lines`.
- **kv options.** `separator` (default `=`; `" "` for sshd-style files), `ignore_case`, `occurrence: "first"|"last"` (which duplicate counts, default `last`), and `insert_before` (a regexp; new keys go before the first matching line, for example `"^Match\\s"`). In sshd the first value wins and drop-ins in `sshd_config.d` are read first, so a whole-file drop-in through `files` is usually simpler.
- `unset` removes keys; nested keys use `/` (`"section/key"`). In `kv` the entry is the literal key.
- `blocks` are kept between `# BEGIN msw <name>` and `# END msw <name>` markers (`comment:` changes the `#`). `lines` makes sure a line is present; with `match` (a regexp), the first matching line is replaced instead.
- Only the edited text changes: comments, order and spacing stay. A new key goes at the end of its section, or right after a commented-out default such as `#HandleLidSwitch=suspend`.
- **Ownership.** msw records each value and what was there before. Dropping an entry restores the previous value, or removes a key, block or line that did not exist. A value you changed by hand since is left alone and forgotten.
- The value an `unset`, a `match` line, or a key whose name looks secret (`password`, `token`, `auth`, `secret`, `api_key` and similar) replaces is kept in a `0600` file under `~/.local/state/msw/edits/`, not in state, and plans show it as `(sensitive)`. Other previous values stay readable in state.
- A missing file is created (`0644`, or `0600` when it holds a secret); `mode: "0600"` enforces a mode. A dest outside your home is read and written through sudo, keeping its owner and mode. A user-scope symlink is followed and its target is edited; a system symlink blocks the plan.
- **Secrets.** `${secret.name}` and sensitive vars work in `set` values, blocks and lines. State keeps only a keyed HMAC, plans show `(sensitive)`, and the value that was there before is kept in a `0600` file under `~/.local/state/msw/edits/` for the restore. A line with a secret needs `match:`, and keys cannot hold secrets, because both appear in the resource address. When a world-readable file gets a secret, msw suggests `mode: "0600"`.
- Each key, block and line is its own resource: `edits:/etc/dnf/dnf.conf#/main/defaultyes`, `edits:~/.bashrc#block:starship`, `edits:~/.bashrc#match:^export EDITOR=`. Select a key with special characters with a glob: `'edits:~/x.json#/*go*'`.

### Scripts

Commands for what no module covers. Each script has guards, so it runs once and again only when needed:

```yaml
scripts:
  fc-cache: "fc-cache -f"
  rustup:
    run: |
      curl --proto '=https' -sSf https://sh.rustup.rs | sh -s -- -y --no-modify-path
    creates: "~/.cargo/bin/rustup"
    undo: "~/.cargo/bin/rustup self uninstall -y"
  tpm-plugins:
    run_file: "scripts/tpm-install.sh"
    watch:
      - "files/tmux/tmux.conf"
    unless: "test -d ~/.tmux/plugins/tmux-sensible"
    env:
      GITHUB_TOKEN: "${secret.github_token}"
    requires:
      - "git:~/.tmux/plugins/tpm"
```

- `run` (inline) or `run_file` (relative to the declaring file). `shell` defaults to `sh`; `dir` defaults to the directory of the root spec and must exist when set; `timeout` is in seconds; `sudo: true` runs it as root.
- **Guards.** `creates` (a path) and `unless` (a command that exits 0 when the work is done) decide the first run: when a guard is already satisfied, msw adopts the script without running it. Later, a guard that stops holding (the file is gone, `unless` fails) re-runs the script as drift. `unless` runs during `plan`, so keep it read-only.
- **Changes.** msw hashes the script, its shell, `env` and the content of `watch` files. A change re-runs the script even when a guard holds; `onchange: false` only records the new hash.
- **Order.** Without `requires`, scripts run after everything else in the run. With `requires`, a script runs right after what it lists.
- **Removal.** Dropping a script runs its `undo` command, when it has one, and forgets it otherwise.
- `env` values may hold secrets: they reach the script through its environment, never its command line, and its output is masked. A script with secret `env` cannot use `sudo`. Output is streamed live and keeps your locale.

### Hooks and update settings

```yaml
hooks:
  pre_apply:
    - "echo starting"
  post_apply:
    - "fc-cache -f"
update:
  managers:
    - "packages.system"
    - "packages.brew"
  full_upgrade: false
  greedy: false
```

## Plan and apply

```bash
msw plan                        # what would change
msw apply                       # show the plan, ask, then converge
msw apply -y                    # auto mode: no prompts
msw check                       # exit 2 if the system drifted from the spec
msw refresh                     # record live versions in state; changes nothing
msw update                      # upgrade packages, keeping pins and holds
msw update packages.system:git  # upgrade only these packages
msw update downloads git        # newer releases for latest downloads, fast-forward branch clones
msw apply --update              # upgrade first, then converge
```

Plan output marks each change: `+` create, `~` change, `-` remove, `=` adopt, `!` drift repair, `x` blocked or failed. Hidden reasons (dependencies, collateral removals, pins) are printed under the line.

**Progress:** on a terminal, `plan`, `apply`, `check` and `refresh` keep a line at the bottom with a spinner, the running step (`observing packages.system`, `packages.system: install git, htop +3`, `on_change: systemctl restart keyd`) and its elapsed time. `apply` ends with the total time: `Apply complete: 4 applied, 0 failed, 0 skipped in 1m12s.` Set `output.progress: false` in the user config (or `MSW_OUTPUT_PROGRESS=false`) to turn the line off.

**Interactive mode** is the default on a terminal. `apply` asks `Apply N changes? [y/N/s]`; `s` lets you pick changes by number (`1,3-5`), and their dependencies are added back. It also asks about file conflicts, collateral removals and downgrades.

**Auto mode** (`-y`, no terminal, `MSW_AUTO=1`, or `interactive: "never"` in the user config) never prompts. Anything that would need a decision fails, and sudo runs with `-n`.

**Saved plans** let you review now and apply later:

```bash
msw plan --out plan.yaml
msw apply plan.yaml
```

`apply plan.yaml` reuses the spec, state file, targets, skips, `--no-deps` and `--skip-sensitive` recorded in the plan, so don't repeat those flags. `--var` values are not saved: pass the same `--var` flags again. `apply` refuses a saved plan if the spec, the remote commit or the state changed since.

**Other useful flags:** `--dry-run` prints commands without running them, `--fail-fast` stops at the first failure (otherwise independent work continues and dependents of a failure are skipped), `--output json` for scripts, `-v` / `-vv` for more detail, `--detailed-exitcode` on `plan` to exit 2 when there are changes, `--diff` to show file content diffs in the plan.

Exit codes: 0 success, 1 error, 2 changes or drift (`check`, `plan --detailed-exitcode`), 3 blocked by a safety rail.

**Privilege:** run msw as your user. It asks for sudo once, and only when the plan has system changes; adopting resources needs none. A few plan-time reads need root (dnf4 removal simulation, root-only files), and msw asks for sudo then. Running as root is refused unless `--allow-root`.

**Generations:** each apply is recorded; `--generation N` on `plan`, `apply` and `check` uses the files generation N recorded. See [Generations and rollback](#generations-and-rollback).

**Removing everything:** `msw destroy [selectors]` removes or forgets everything in state, per the removal policy, after a double confirmation: yes/no, then this machine's hostname. Auto mode needs both `-y` and `--confirm <hostname>`.

## Targeting and skipping

Positional arguments to `plan`, `apply`, `check`, `refresh`, `update`, `graph`, `destroy` and `state` commands are selectors:

```bash
msw apply packages                         # every packages.* module, plus repos they need
msw apply packages.brew services
msw apply services:keyd                    # one resource plus what it requires
msw apply "dconf:/org/gnome/desktop/wm/*"
msw apply services --no-deps               # do not pull in dependencies
msw apply -x dconf -x packages.flatpak     # everything except these
MSW_SKIP=dconf,services msw check
```

- Selectors match the spec and the state, so `msw apply packages` also removes packages you deleted from the spec.
- Skips come from `-x`, `MSW_SKIP`, `settings.skip` in the spec, and `skip.<hostname>` in the user config. The plan header lists them. A skip wins over a target and never uninstalls anything.
- If a selected resource needs a skipped one that is not satisfied, the plan fails and says which.

## State

The state file sits next to the spec (`debian.yaml` keeps `debian.state.yaml`) and belongs in git: after `msw update`, its diff shows exactly what was upgraded. It records which resources msw manages, how they got there (created or adopted), versions, file hashes and the values to restore on removal. It never holds secret values.

A state file is bound to one machine. msw refuses a state written on another machine; give each machine its own spec that includes shared layers.

```bash
msw state list [selectors]       # managed addresses
msw state show <address>         # recorded attributes
msw state rm <address>           # stop managing; changes nothing on the system
msw state mv <from> <to>         # rename an address
msw state import <address>       # adopt a live resource without a full apply
msw state export --to <file>     # copy the state elsewhere
```

Writes are atomic, and the last 5 versions are kept in `~/.local/state/msw/backups/`. Runs take a lock, so two msw processes cannot apply the same spec at once.

**Encrypted state.** The state reveals installed software, paths and settings. With `state.encrypt: true` in `msw.yaml`, msw writes it as a SOPS file using the recipients of the `.sops.yaml` rule that matches the state file, so add one, for example `path_regex: "\\.state\\.yaml$"` with your `age:` recipients. Addresses stay readable so git diffs show which resources changed; every value is encrypted, and unchanged values keep their ciphertext so diffs stay small. `msw state encrypt|decrypt` converts the file now, `msw state rotate` re-encrypts everything with a new data key. Every command that reads state then needs your age key.

## Generations and rollback

Every `apply`, `destroy`, `bootstrap` and `rollback` that changes something, or fails part-way, records a generation: a copy of the spec, its layers, every local file source, `msw.yaml` and the state it produced. Generations live in `~/.local/state/msw/generations/`, outside the repo, and identical files are stored once. They do not depend on git, so uncommitted changes are recorded too.

```bash
msw generations                      # number, date, verb, +created ~changed -removed, git commit
msw generations show 12              # what it changed and which files it recorded
msw generations diff 11 12           # resources added, removed and changed, then file diffs
msw generations diff 11              # resources: generation 11 against the current state
msw generations export 11 /tmp/g11   # write its files into a directory
msw plan --generation 11             # preview going back
msw rollback                         # apply the generation before the latest
msw rollback 11 -y
msw generations prune --keep 10
msw generations rm 3 4
```

- A rollback plans against the recorded files and applies them with the usual approval. Downloads that follow `latest` go back to the version recorded then, and branch clones to the commit recorded then (only when the clone has nothing to lose). It does not change the repo: the next `msw apply` converges to the current spec again. Edit the repo, or export the old files, to keep the old configuration.
- Symlinked files point at the repo, not at the recorded copy, so their content follows the repo. Sources and layers given as absolute or `~/` paths are read from where they are now; only relative paths use the recorded copies.
- Only a generation that applied the whole spec is a rollback target. One made with targets, `-x` skips or a partial approval is refused unless `--force`; msw names the nearest full one. A `destroy` generation is refused.
- `--var` values are not recorded; give the same `--var` flags again. A generation that used a remote layer without a pinned commit cannot be restored.
- `--generation` works when the current spec does not load, and with saved plans (`plan --generation N --out plan.yaml`).
- With `state.encrypt: true` the generation manifests are encrypted like the state. SOPS files are recorded as ciphertext; other files hold what the repo holds.
- The newest 30 are kept (`generations.keep`); `generations.enabled: false` turns recording off. `msw spec mv` moves the history with the state file.

## Secrets

msw uses [SOPS](https://github.com/getsops/sops) with [age](https://github.com/FiloSottile/age) keys. Decryption runs inside msw, so `plan` and `apply` do not need the `sops` binary; the authoring commands (`msw secret ...`) call `sops`.

1. Create a key where SOPS looks for it: `~/.config/sops/age/keys.txt` on Linux, `~/Library/Application Support/sops/age/keys.txt` on macOS (unless `XDG_CONFIG_HOME` is set). `msw init` prints the exact command, for example `mkdir -p ~/.config/sops/age && age-keygen -o ~/.config/sops/age/keys.txt`.
2. Put the public key (`age1...`) into `.sops.yaml` in place of the placeholder `msw init` wrote.
3. Create a secrets layer, encrypt it, then set values:

   ```bash
   printf -- '---\nkind: "layer"\nversion: 1\nsecrets: {}\n' > layers/secrets.sops.yaml
   msw secret encrypt --in-place layers/secrets.sops.yaml
   msw secret set layers/secrets.sops.yaml corp_token   # prompts for the value, no echo
   ```

   ```yaml
   # layers/secrets.sops.yaml after encryption: names readable, values encrypted
   ---
   kind: "layer"
   version: 1
   secrets:
     corp_token: "ENC[AES256_GCM,data:...,type:str]"
   sops:
     ...
   ```

4. Include it and reference values as `${secret.name}`, or `{{ secret "name" }}` in templates:

   ```yaml
   include:
     - "layers/secrets.sops.yaml"
   files:
     user:
       files/netrc.tmpl:
         dest: "~/.netrc"
         method: "template"
   ```

Secrets may only end up in file content, `edits` values, script `env` and repo `auth` fields. Anything that would put a secret on a command line (package names, hooks, dconf values) is a validation error. Files with secret content get mode `0600` by default, and plans, logs and `--output json` show `(sensitive)` instead of the value. File diffs (`files diff`, `plan --diff`) mask template secrets as `(sensitive:name)`. `--show-sensitive` reveals values in a plan or a diff.

Which values count as sensitive: everything under `secrets:`, repo `auth` and file `content`. In a file whose `.sops.yaml` rule sets `encrypted_regex` or `encrypted_suffix`, every encrypted value is sensitive too. A whole-file encrypted layer can therefore carry package names that stay usable.

A plaintext `secrets:` entry is a validation error; set `secrets.require_encrypted: false` (in `msw.yaml`, a layer or the spec's `settings`) to allow it while you set things up.

Other ways to use SOPS:

- **Encrypted file sources:** any file under `files/` can be a SOPS file (`files/ssh/config.sops`); msw writes the decrypted content.
- **Fully encrypted specs or layers:** `debian.sops.yaml` still keeps its state in `debian.state.yaml`.

Commands:

```bash
msw secret encrypt <file> [--in-place]   # sops encrypt with .sops.yaml rules, then restyle
msw secret edit <file>                   # sops edit
msw secret set <file> <name>             # set one value in an encrypted file, from a prompt or stdin
msw secret list                          # encrypted files and key paths, never values
msw secret check                         # everything .sops.yaml says to encrypt is encrypted (pre-commit hook)
msw secret updatekeys                    # after changing recipients in .sops.yaml
msw secret rotate                        # new data keys for every SOPS file in the spec
msw decrypt <file|url> [-o out]          # print a decrypted file
msw render --decrypt                     # merged spec with plaintext secrets; fails without a key
```

**From pass or passage.** A secret can come from your password store instead of a SOPS file:

```yaml
secrets:
  github_token:
    pass: "dev/github/token"    # first line by default
  smtp:
    passage: "mail/smtp"
    line: 2
  aws_user:
    pass: "aws/work"
    field: "login"              # value of a "login: ..." line
```

- msw runs `pass show` or `passage show` once per entry and run, only for commands that need real values (`plan`, `apply`, `check`, `rollback`, `destroy`, `update`, `decrypt`, `render --decrypt`). `validate`, `graph`, `render`, `secret list` and `doctor` never call it, so they never prompt.
- pinentry and age plugin prompts use your terminal. The output never goes to logs, and every value is redacted.
- A missing entry is an error. When the store cannot decrypt (no key, cancelled pinentry), every resource that uses the secret is skipped under `--skip-sensitive`, or the plan fails; a placeholder never reaches a file or a command.
- References are not secret, so they may sit in a plaintext layer. A layer and the spec replace an entry as a whole.
- `MSW_BIN_PASS` / `binaries.pass` (and the `passage` equivalents) pick the binary.

Key lookup follows SOPS: `SOPS_AGE_KEY_FILE`, `SOPS_AGE_KEY`, `SOPS_AGE_SSH_PRIVATE_KEY_FILE`, then `~/.config/sops/age/keys.txt` (macOS: `~/Library/Application Support/sops/age/keys.txt`). `--identity <file>` or `secrets.sops_age_key_file` in the user config sets the file. On a new machine without the key, `--skip-sensitive` applies everything except resources that need decryption.

## Remote specs

A spec or layer can come from a URL. msw downloads the whole repository at one commit, so relative includes, globs, file sources and SOPS files resolve inside that snapshot:

```bash
msw apply -s "https://github.com/alice/workstation/blob/main/debian.yaml"
msw apply -s "https://gitlab.com/alice/workstation/-/blob/main/debian.yaml"
msw apply -s "git::ssh://git@github.com/alice/workstation.git//debian.yaml?ref=v1.2"
```

Plain `https://host/path/spec.yaml` URLs also work, file by file, without globs or directory sources. A local spec can include remote layers too.

- The plan header shows the resolved commit, and saved plans and state record it.
- Branch refs are re-resolved after 5 minutes (`sources.ref_ttl`, seconds) or with `--refresh`; `--offline` uses the newest cached snapshot.
- Private repos: `MSW_GITHUB_TOKEN` / `GITHUB_TOKEN`, `MSW_GITLAB_TOKEN` / `GITLAB_TOKEN`; `git::` URLs use your git credentials and SSH agent.
- State for a remote spec lives in `~/.local/state/msw/remote/...`; `--state <file>` or `state_paths.<spec name>` in the user config (the spec's `name:`, or its file name without `.yaml`) puts it somewhere else.
- `sources.allow` in the user config restricts which remotes msw fetches, for example `github.com/alice/*`. A remote spec runs commands with sudo on your machine, so only use sources you trust.
- `msw cache list|clean` manages downloaded snapshots.

## Configuration

msw's own settings live in `kind: "config"` files. Later sources win:

1. built-in defaults
2. user config `~/.config/msw/config.yaml` (or `--config`, `MSW_CONFIG`): machine-local, never committed
3. repo config `msw.yaml` at the root of the spec repo: shared policy, committed
4. `settings:` in layers, then in the spec
5. `MSW_*` environment variables, for example `MSW_OUTPUT_LEVEL=debug`
6. command-line flags

Each key has a scope: a committed file cannot set machine-only keys such as `binaries` or `sources.allow`. Directory defaults follow XDG: logs in `$XDG_STATE_HOME/msw/logs` (`~/.local/state/msw/logs`), downloaded specs in `$XDG_CACHE_HOME/msw/sources` (`~/.cache/msw/sources`).

User config example:

```yaml
---
kind: "config"
version: 1
repo: "~/workstation"
specs:
  work-laptop: "work.yaml"
skip:
  work-laptop:
    - "dconf"
output:
  level: "info"
  color: "auto"
interactive: "auto"
privilege:
  method: "sudo"
  keepalive: 60  # 1m
secrets:
  sops_age_key_file: "~/.config/sops/age/keys.txt"
sources:
  allow:
    - "github.com/alice/*"
generations:
  keep: 30
downloads:
  cache_dir: "~/.cache/msw/downloads"
dconf:
  ignore:
    - "/org/gnome/shell/extensions/dash-to-dock/*-position"
```

Repo config (`msw.yaml`) example:

```yaml
---
kind: "config"
version: 1
machines:
  home:
    hostname: "www"
state:
  encrypt: true
lint:
  enforce: "error"
removal:
  max_collateral: 5
  protected:
    - "gnome-core"
    - "systemd"
packages:
  autoremove: true
  apt_cache_ttl: 3600  # 1h
downloads:
  require_checksum: true
```

Commands:

```bash
msw config show --origin        # every effective value and where it came from
msw config get removal.max_collateral
msw config set output.level debug --user
msw config set state.encrypt true --repo
msw config set machines.home.hostname newname --repo
msw config path                 # config files in use
msw config validate
```

`msw config show` lists every key that has a value or a default; `msw config show --origin` also says where each value came from.

## Formatting and linting

msw writes and expects one YAML style: `---` at the top, double-quoted strings, block lists and block maps, 2-space indentation, modes as strings (`mode: "0644"`), only `true`/`false` as booleans. Flow collections such as `when: { os: "linux" }` or `[a, b]` are not allowed unless empty (`{}`, `[]`); `msw fmt` expands them.

```bash
msw fmt                 # restyle the spec and every local layer it includes, keeping comments
msw fmt *.yaml layers/  # restyle these files and directories; works for specs of other machines too
msw fmt --check         # exit 1 if a file would change (CI, pre-commit)
msw fmt --no-sort       # keep package list order
msw validate            # schema, merge conflicts, dependency graph, unknown dconf keys, style
msw schema > msw.schema.json
```

`lint.enforce` in `msw.yaml` decides whether style problems are ignored (`off`), reported (`warn`, default) or block `validate`, `plan` and `apply` (`error`). The built-in checker reads the rules from `.yamllint`; `lint.engine: "yamllint"` uses the external yamllint instead. SOPS files are not linted: sops writes its own comments. The `.yamllint` from `msw init` also ignores `*.sops.yaml` for the comments rule, for when you run yamllint yourself.

With the schema in place, editors that use yaml-language-server complete and check keys through the `# yaml-language-server: $schema=msw.schema.json` line at the top of each file (`../msw.schema.json` in `layers/`).

## Safety rails

- **Protected packages.** Removing an Essential package, one with priority required or important (on Fedora: core packages such as `systemd`, `glibc`, `dnf`, `rpm`, `kernel*`, plus dnf's protected packages), or a package in `removal.protected` is blocked (exit 3) when you name it in `remove:` or drop it from the spec. A glob or `exclusive: true` that matches one keeps it and prints a notice.
- **Collateral removals.** Before uninstalling, msw simulates the removal and lists what else would go. It is always blocked when that includes a protected package as above, a held package, or a package the spec installs. Otherwise interactive mode asks; auto mode needs `--allow-collateral`, which also lifts the `removal.max_collateral` limit. The packages of a dnf group you remove are listed but do not count as collateral. The same rules apply to what a `replaces` swap erases beyond its `replaces` list, and to what removing a release repo package takes, except other release packages removed in the same run.
- **Release repo keys.** A release package whose signature does not verify against `key_fingerprint` stops before anything is installed.
- **The privilege tool.** Removing `sudo` (or `doas`) while msw uses it is always blocked.
- **Downgrades** to reach a pinned version ask, or need `--allow-downgrade` in auto mode.
- **File conflicts** never overwrite your edits silently (see [Files](#files)).
- **Breaking removals.** Removing a package that a kept service or group still needs is blocked at plan time.
- **Wrong machine.** A spec whose `match:` fails, or a state from another machine, stops the run.
- **Git clones.** A clone with local changes, a different origin, or a dest that is not a repository blocks the plan. msw deletes a clone only if it created it and nothing would be lost.
- **Downloads.** A non-empty directory-mode dest blocks the plan unless `force: true`; a file-mode dest is kept as `<dest>.msw-orig`. A checksum mismatch stops the install.
- **Edits.** A value you changed by hand is never restored over your change; msw forgets it instead. A system symlink dest blocks the plan.
- **Overlaps.** A dest in both `files` and `edits`, or one inside a git clone or a directory-mode download, is a validation error.

## Troubleshooting

- `msw doctor` checks facts, binaries, sudo, age keys, state and config, and prints what it found.
- `msw validate` explains spec problems with `file:line`.
- `msw render --explain` shows which file set each value.
- `-v` prints commands as they run; `-vv` adds traces. Every run is also logged to `~/.local/state/msw/logs/` with secrets redacted (`log.*` settings).
- `msw apply --dry-run` prints the commands it would run without running them.
- "state belongs to another machine": the spec was applied elsewhere; give this machine its own spec.
- "sudo: a password is required" in auto mode: run once interactively, or configure passwordless sudo for the automation user.
- A blocked change (exit 3) explains the rail and the flag that overrides it.
- An apply broke something: `msw generations diff <last-good>` shows what changed, `msw rollback <last-good>` goes back, and `msw generations export` recovers the old files.
- `msw doctor` also checks `git`, `pass`/`passage` and `tar`/`xz`/`zstd` when the spec uses git clones, password-store secrets or downloads.
