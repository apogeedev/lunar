//go:build darwin && desktop && !production

package desktop

import "github.com/wailsapp/wails/v3/pkg/application"

// addDevelopMenu adds what helps to work on the page. Neither item needs the
// page's scripts, which may be what is broken.
func addDevelopMenu(h *Host, menu *application.Menu) {
	develop := menu.AddSubmenu("Develop")
	develop.Add("Reload").SetAccelerator("CmdOrCtrl+r").OnClick(func(*application.Context) { h.Window.ForceReload() })
	develop.Add("Show Web Inspector").SetAccelerator("CmdOrCtrl+OptionOrAlt+i").OnClick(func(*application.Context) { h.Window.OpenDevTools() })
}
