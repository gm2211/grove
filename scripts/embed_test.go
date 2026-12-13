package scripts

import (
	"os"
	"strings"
	"testing"
)

func TestInstallWindowsEmbedded(t *testing.T) {
	b, err := os.ReadFile("install-windows.ps1")
	if err != nil || string(b) != InstallWindows {
		t.Fatal("embedded script differs from the file")
	}
	for _, never := range []string{"AutoAdminLogon", "DefaultPassword", "-Password", "ConvertTo-SecureString"} {
		if strings.Contains(InstallWindows, never) {
			t.Errorf("install-windows.ps1 mentions %q: it must never store a login password", never)
		}
	}
}
