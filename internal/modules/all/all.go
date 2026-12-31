// Package all lists every module in rank order.
package all

import (
	"msw/internal/modules"
	"msw/internal/modules/brew"
	"msw/internal/modules/dconf"
	"msw/internal/modules/downloads"
	"msw/internal/modules/edits"
	"msw/internal/modules/files"
	"msw/internal/modules/flatpak"
	gitmod "msw/internal/modules/git"
	"msw/internal/modules/pkgsystem"
	"msw/internal/modules/repos"
	"msw/internal/modules/scripts"
	"msw/internal/modules/services"
	"msw/internal/modules/system"
	"msw/internal/modules/users"
)

// Modules returns fresh module instances for one run.
func Modules() []modules.Module {
	return []modules.Module{
		system.New(),
		repos.New(),
		pkgsystem.New(),
		brew.New(),
		flatpak.New(),
		downloads.New(),
		gitmod.New(),
		users.New(),
		files.New(),
		edits.New(),
		services.New(),
		dconf.New(),
		scripts.New(),
	}
}
