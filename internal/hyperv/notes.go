package hyperv

import "strings"

// onCSV reports whether a folder is on a Cluster Shared Volume (they are
// mounted under C:\ClusterStorage on every node).
func onCSV(dir string) bool {
	return strings.Contains(strings.ToLower(strings.ReplaceAll(dir, "/", `\`))+`\`, `\clusterstorage\`)
}

// tpmNote turns the TPM: line of the restore script into a note. A VM
// restored as a new VM gets a new vTPM (#100): what the guest sealed to the
// old one has to be set up again.
func tpmNote(line string) string {
	why := strings.TrimSpace(strings.TrimPrefix(line, "TPM:new:"))
	if why == "" {
		why = "Hyper-V gives a VM created anew its own vTPM; the vTPM of the backup is kept only by a restore in place of the existing VM"
	}
	return "The VM got a new, empty vTPM (" + why + "). Keys the guest kept in its vTPM are gone: BitLocker asks for its recovery key, Windows Hello PINs must be set up again, and a computer joined to Microsoft Entra ID or enrolled in Intune must be joined again (its device key is lost)"
}
