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
| `users` | `users:<user>/group/<g>`, `users:<user>/shell`, `users:<user>/remove_group/<g>` | Linux | keep group membership; restore the previous shell |
| `files` | `files:<dest>` | all | restore the takeover backup, else delete |
| `services` | `services:<unit>` | Linux with systemd | restore the previous enabled/running state |
| `dconf` | `dconf:<dir>/<key>` | GNOME with a session bus | write the previous value, else `dconf reset` |

## Inferred dependencies

- Packages wait for the repos of their backend, including `repos.release` on dnf; `repo: "<name>"` adds a hard edge to that repo.
- `users:<u>/group/<g>` requires `packages.system:<g>` when the spec installs it; otherwise the group must exist.
- `services:<unit>` requires `package:` or a package with the unit's name; otherwise the unit must exist.
- `dconf:/org/gnome/shell/extensions/<ext>/*` requires `packages.system:gnome-shell-extension-<ext>` when the spec installs it.
- `repos.copr` and dnf4 holds add the dnf plugins they need; `packages.brew` with `init: true` on Linux adds the build prerequisites; flatpak remotes with `init: true` add `packages.system:flatpak`.
- Anything else: `requires:` on the item, or the top-level `requires:` map of selectors.

Checks for things a pending change will create (a group from a package, a GSettings schema from an extension) run again right before apply.

## Safety rails

- Naming an Essential, required, important or `removal.protected` package in `remove:`, or dropping one from the spec, is blocked; a glob or `exclusive: true` keeps it with a notice.
- A removal is always blocked when it would also remove one of those packages, a held package or a package the spec installs. Other collateral removals ask in interactive mode and need `--allow-collateral` in auto mode, which also lifts `removal.max_collateral`.
- Removing the privilege tool msw runs with (`privilege.method`, sudo by default) is always blocked.
- A started service that exits within a second fails the apply; its previous state is still recorded, so dropping it restores that state.
- Reaching a pin by downgrading needs `--allow-downgrade` in auto mode.
- A file edited both live and in the repo is a conflict: auto mode fails unless `--on-conflict overwrite|keep`.
- Sensitive values (from SOPS) never reach state, plans, logs or `--output json`; state keeps an HMAC instead.
