package hyperv

import "strings"

// onCSV reports whether a folder is on a Cluster Shared Volume (they are
// mounted under C:\ClusterStorage on every node).
func onCSV(dir string) bool {
	return strings.Contains(strings.ToLower(strings.ReplaceAll(dir, "/", `\`))+`\`, `\clusterstorage\`)
}

// tpmNote turns the TPM: line of the restore script into a note. A VM
// brought back by importing the configuration saved with the backup keeps
// its vTPM; a VM restored as a new VM gets a new vTPM (#100): what the
// guest sealed to the old one has to be set up again.
func tpmNote(line string) string {
	if strings.HasPrefix(line, "TPM:kept") {
		return "The VM came back by importing the configuration saved with the backup: its vTPM is the one of the backup. Keys the guest kept in it still work: BitLocker does not ask for its recovery key, Windows Hello keeps its PINs, and a computer joined to Microsoft Entra ID or enrolled in Intune keeps its registration (the VM kept its ID, so its BIOS GUID and serial numbers are the same)"
	}
	why := strings.TrimSpace(strings.TrimPrefix(line, "TPM:new:"))
	if why == "" {
		why = "Hyper-V gives a VM created anew its own vTPM; the vTPM of the backup is kept only by a restore in place of the existing VM"
	}
	return "The VM got a new, empty vTPM (" + why + "). Keys the guest kept in its vTPM are gone: BitLocker asks for its recovery key, Windows Hello PINs must be set up again, and a computer joined to Microsoft Entra ID or enrolled in Intune must be joined again (its device key is lost)"
}
