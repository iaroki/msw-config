# Modules

Every resource has an address `<module>:<id>`. Modules plan in rank order; the dependency graph decides the apply order. "Removal" says what happens when an entry leaves the spec but is still in state.

| Module | Address | Platforms | Removal |
|---|---|---|---|
| `system` | `system:hostname\|timezone\|locale\|keymap` | Linux with systemd | forget |
| `repos.apt` | `repos.apt:<name>` | apt | delete source, keyring and auth file |
| `repos.dnf` | `repos.dnf:<name>` | dnf, dnf5 | delete the repo file |
| `repos.copr` | `repos.copr:<owner/project>` | dnf, dnf5 | `dnf copr remove` |
| `repos.enable` | `repos.enable:<id>` | dnf, dnf5 | restore the previous enabled flag |
| `repos.release` | `repos.release:<name>` | dnf, dnf5 | `dnf remove` of the release package |
| `packages.system` | `packages.system:<name>` | apt, dnf, dnf5 | uninstall (created or adopted, hold released first); implicit ones are forgotten; an item with `replaces` swaps back to its primary old package |
| `packages.brew` | `packages.brew:<name>`, `packages.brew.tap:<tap>`, `packages.brew:@bootstrap` | macOS, Linux | uninstall; untap and untrust when unused |
| `packages.flatpak` | `packages.flatpak:<app>`, `packages.flatpak.remote:<name>` | Linux | uninstall apps; forget remotes |
| `downloads` | `downloads:<name>` | all | delete installed files, links and created directories; restore the takeover backup |
| `git` | `git:<dest>` | all | delete the clone if msw created it and nothing would be lost, else forget |
| `users` | `users:<user>/group/<g>`, `users:<user>/shell`, `users:<user>/remove_group/<g>` | Linux | keep group membership; restore the previous shell |
| `files` | `files:<dest>` | all | restore the takeover backup, else delete |
| `edits` | `edits:<dest>#/<key path>`, `#block:<name>`, `#line:<text>`, `#match:<regexp>`, `#mode` | all | restore the previous value, or remove what did not exist; forget a value changed by hand |
| `services` | `services:<unit>` | Linux with systemd | restore the previous enabled/running state |
| `dconf` | `dconf:<dir>/<key>` | GNOME with a session bus | write the previous value, else `dconf reset` |
| `scripts` | `scripts:<name>` | all | run `undo` when set, else forget |

## Inferred dependencies

- Packages wait for the repos of their backend, including `repos.release` on dnf; `repo: "<name>"` adds a hard edge to that repo.
- `users:<u>/group/<g>` requires `packages.system:<g>` when the spec installs it; otherwise the group must exist.
- `services:<unit>` requires `package:` or a package with the unit's name; otherwise the unit must exist.
- `dconf:/org/gnome/shell/extensions/<ext>/*` requires `packages.system:gnome-shell-extension-<ext>` when the spec installs it.
- `repos.copr` and dnf4 holds add the dnf plugins they need; `packages.brew` with `init: true` on Linux adds the build prerequisites; flatpak remotes with `init: true` add `packages.system:flatpak`.
- `git:<dest>` requires `packages.system:git` or `packages.brew:git` when the spec installs it.
- Scripts without `requires:` run after every other resource in the run; with `requires:` they follow exactly what they list.
- Anything else: `requires:` on the item, or the top-level `requires:` map of selectors.

Checks for things a pending change will create (a group from a package, a GSettings schema from an extension) run again right before apply.

## Safety rails

- Naming an Essential, required, important or `removal.protected` package in `remove:`, or dropping one from the spec, is blocked; a glob or `exclusive: true` keeps it with a notice.
- A removal is always blocked when it would also remove one of those packages, a held package or a package the spec installs. Other collateral removals ask in interactive mode and need `--allow-collateral` in auto mode, which also lifts `removal.max_collateral`.
- Removing the privilege tool msw runs with (`privilege.method`, sudo by default) is always blocked.
- A started service that exits within a second fails the apply; its previous state is still recorded, so dropping it restores that state.
- Reaching a pin by downgrading needs `--allow-downgrade` in auto mode.
- A file edited both live and in the repo is a conflict: auto mode fails unless `--on-conflict overwrite|keep`.
- Sensitive values (from SOPS, pass or passage) never reach state, plans, logs or `--output json`; state keeps an HMAC instead.
- A git clone with local changes, another origin, or a dest that is not a repository blocks the plan. A delete needs no modified, untracked or ignored files, no stash, no linked worktrees and no unpushed commits; a rollback that moves a branch clone needs the same check. Switching to a branch fails rather than drop local commits on it.
- A non-empty directory-mode download dest blocks the plan unless `force: true`. A checksum mismatch fails the install; with `downloads.require_checksum: true`, so does a missing checksum.
- An edit never overwrites a value you changed by hand when its entry is dropped. A system symlink dest blocks the plan; a user symlink is followed. Values replaced by an `unset`, a `match` line or a secret-looking key are backed up `0600` outside the repo, never in state.
- A dest managed by both `files` and `edits`, or inside a git clone or a directory-mode download, is a validation error.
