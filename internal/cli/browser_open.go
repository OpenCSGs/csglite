package cli

import (
	"fmt"
	"os/exec"
	"runtime"
)

var openBrowserFunc = openSystemBrowser

func openSystemBrowser(rawURL string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", rawURL).Start()
	case "linux":
		return exec.Command("xdg-open", rawURL).Start()
	case "windows":
		return exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", rawURL).Start()
	default:
		return fmt.Errorf("automatic browser launch is unsupported on %s", runtime.GOOS)
	}
}
