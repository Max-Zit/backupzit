package server

import "net/http"

// docPages is the in-console user guide, in reading order.
var docPages = []struct{ Slug, Title string }{
	{"start", "Getting started"},
	{"install", "Installing the server"},
	{"agents", "Agents"},
	// Right after Agents: installing, enrolling and the permissions of a Mac
	// follow on from the agents page, before storage and jobs.
	{"macos", "macOS agents"},
	{"storage", "Storage targets"},
	{"jobs", "Backup jobs & schedules"},
	{"restore", "Restoring"},
	{"images", "Disk images & bare-metal recovery"},
	{"linux-system", "Linux system backup & P2V"},
	{"proxmox", "Proxmox VE virtual machines"},
	{"hyperv", "Hyper-V virtual machines"},
	{"vmware", "VMware ESXi virtual machines"},
	{"sql", "Databases (SQL Server, PostgreSQL, MySQL)"},
	{"m365", "Microsoft 365 (Exchange Online, OneDrive, SharePoint)"},
	{"gws", "Google Workspace (Gmail, Drive, Calendar, shared drives)"},
	{"ransomware", "Ransomware protection"},
	{"monitoring", "Monitoring, reports & calendar"},
	{"notifications", "Notifications"},
	{"users", "Users, roles & LDAP"},
	{"api", "REST API"},
	{"cli", "Command line reference"},
	{"security", "Security & best practices"},
	{"troubleshooting", "Troubleshooting & FAQ"},
}

func (s *Server) handleDocs(w http.ResponseWriter, r *http.Request, user string) {
	page := r.PathValue("page")
	if page == "" {
		page = "start"
	}
	title := ""
	var prev, next any
	for i, p := range docPages {
		if p.Slug == page {
			title = p.Title
			if i > 0 {
				prev = docPages[i-1]
			}
			if i < len(docPages)-1 {
				next = docPages[i+1]
			}
		}
	}
	if title == "" {
		http.NotFound(w, r)
		return
	}
	s.render(w, r, "doc_"+page, pageData{Title: requestLanguage(r).T("User guide") + " · " + requestLanguage(r).T(title), Nav: "docs", User: user,
		Data: map[string]any{"Page": page, "Pages": docPages, "Title": title, "Prev": prev, "Next": next}})
}
