// Package all lists every module in rank order.
package all

import (
	"msw/internal/modules"
	"msw/internal/modules/brew"
	"msw/internal/modules/dconf"
	"msw/internal/modules/files"
	"msw/internal/modules/flatpak"
	"msw/internal/modules/pkgsystem"
	"msw/internal/modules/repos"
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
		users.New(),
		files.New(),
		services.New(),
		dconf.New(),
	}
}
