package hyperv

import "testing"

func TestIsShare(t *testing.T) {
	for folder, want := range map[string]bool{
		`\\srv\share\vms`:         true,
		`\\?\UNC\srv\share\vms`:   true,
		`\\?\unc\srv\share`:       true,
		`//srv/share/vms`:         true,
		`\\?\C:\Hyper-V\VMs`:      false,
		`\\.\C:\Hyper-V`:          false,
		`C:\Hyper-V\VMs`:          false,
		`D:\`:                     false,
		`C:\ClusterStorage\Vol1`:  false,
		`\\?\Volume{1234}\VMs`:    false,
		`\\.\pipe\something-else`: false,
	} {
		if got := isShare(folder); got != want {
			t.Errorf("isShare(%q) = %v, want %v", folder, got, want)
		}
	}
}
