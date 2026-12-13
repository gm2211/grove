// Package scripts embeds the install scripts grove itself runs on other machines.
package scripts

import _ "embed"

// InstallWindows is scripts/install-windows.ps1, which `grove setup --remote` runs on a Windows
// PC over its OpenSSH server.
//
//go:embed install-windows.ps1
var InstallWindows string
