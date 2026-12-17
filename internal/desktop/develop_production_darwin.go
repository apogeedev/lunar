//go:build darwin && desktop && production

package desktop

import "github.com/wailsapp/wails/v3/pkg/application"

func addDevelopMenu(*Host, *application.Menu) {}
