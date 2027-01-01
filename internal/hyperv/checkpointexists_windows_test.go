package hyperv

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
)

// The script of checkpointExists, run by PowerShell with stand-ins for the
// Hyper-V commands: without an answer of Hyper-V it is an error, never "moved"
// or "none".
func TestCheckpointExistsNeedsAnAnswer(t *testing.T) {
	if _, err := exec.LookPath("powershell.exe"); err != nil {
		t.Skip("no PowerShell")
	}
	const id = "5a86f77b-3849-4ca5-b1d6-292ce1c9d647"
	const vm = `[pscustomobject]@{ Id = [guid]'` + id + `' }`
	const fine = `function Get-VMHost { [CmdletBinding()]param() 'host' }; `
	const down = `function Get-VMHost { [CmdletBinding()]param() Write-Error 'the service does not run' }; `
	original := ps
	defer func() { ps = original }()
	for name, c := range map[string]struct {
		stub  string
		ok    bool
		moved bool
		fails bool
	}{
		"there":         {fine + `function Get-VM { [CmdletBinding()]param($Id) ` + vm + ` }; function Get-VMSnapshot { [CmdletBinding()]param($VM, $Name) [pscustomobject]@{Name='backupzit_1'}, [pscustomobject]@{Name='mine'} }; `, true, false, false},
		"none":          {fine + `function Get-VM { [CmdletBinding()]param($Id) ` + vm + ` }; function Get-VMSnapshot { [CmdletBinding()]param($VM, $Name) [pscustomobject]@{Name='mine'} }; `, false, false, false},
		"moved":         {fine + `function Get-VM { [CmdletBinding()]param($Id) if ($Id) { Write-Error 'not found' } }; `, false, true, false},
		"service down":  {down + `function Get-VM { [CmdletBinding()]param($Id) Write-Error 'the service does not run' }; `, false, false, true},
		"query fails":   {fine + `function Get-VM { [CmdletBinding()]param($Id) ` + vm + ` }; function Get-VMSnapshot { [CmdletBinding()]param($VM, $Name) Write-Error 'WMI' }; `, false, false, true},
		"only by ID no": {fine + `function Get-VM { [CmdletBinding()]param($Id) if ($Id) { Write-Error 'WMI' } else { ` + vm + ` } }; `, false, false, true},
	} {
		ps = func(ctx context.Context, script string) ([]byte, error) {
			cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "$ErrorActionPreference='Stop'; "+c.stub+script)
			cmd.Env = os.Environ()
			return cmd.Output()
		}
		ok, err := checkpointExists(t.Context(), id, "backupzit_1")
		switch {
		case c.moved != errors.Is(err, errMoved), c.fails != (err != nil && !errors.Is(err, errMoved)), ok != c.ok:
			t.Errorf("%s: %v %v", name, ok, err)
		}
	}
}
