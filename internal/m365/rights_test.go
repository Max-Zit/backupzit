package m365

import (
	"slices"
	"testing"
)

func TestExtraRights(t *testing.T) {
	// What the guide (doc_m365.html) tells people to grant.
	guide := []string{"User.Read.All", "Mail.Read", "Files.Read.All", "Calendars.Read", "Contacts.Read", "Sites.Read.All"}
	if x := ExtraRights(append(slices.Clone(guide), "Mail.ReadBasic.All", "Directory.Read.All", "Calendars.ReadBasic.All", "MailboxSettings.Read")); len(x) != 0 {
		t.Errorf("reading permissions named: %v", x)
	}
	bad := []string{"Calendars.ReadWrite", "Contacts.ReadWrite", "Directory.ReadWrite.All", "Files.ReadWrite.All", "Mail.ReadWrite", "Mail.Send",
		"RoleManagement.ReadWrite.Directory", "Sites.FullControl.All", "Sites.Manage.All", "Sites.Selected", "User.DeleteRestore.All", "full_access_as_app"}
	if x := ExtraRights(append(append(slices.Clone(guide), bad...), "Mail.Send")); !slices.Equal(x, bad) {
		t.Errorf("got %v", x)
	}
}
