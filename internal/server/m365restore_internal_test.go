package server

import (
	"context"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// The page shows a sign-in only while the run waits, and never sends people
// to an address that is not Microsoft's.
func TestM365SignInView(t *testing.T) {
	now := time.Now()
	later, before := now.Add(time.Minute), now.Add(-time.Minute)
	s := &Server{clock: func() time.Time { return now }}
	run := Run{ID: 7, AgentID: 3, Kind: api.KindM365Restore, Status: api.StatusRunning}
	const ok = "https://microsoft.com/devicelogin"
	for _, c := range []struct {
		in   api.M365SignIn
		show bool
	}{
		{api.M365SignIn{Code: "ABCD-1234", URL: ok, Until: &later}, true},
		{api.M365SignIn{Code: "ABCD-1234", URL: "https://login.microsoft.com/device", Until: &later}, true},
		{api.M365SignIn{Code: "ABCD-1234", URL: ok, Until: &before}, false},
		{api.M365SignIn{Code: "ABCD-1234", URL: ok}, false},
		{api.M365SignIn{Code: "<b>", URL: ok, Until: &later}, false},
		{api.M365SignIn{Code: "ABCD-1234", URL: "https://microsoft.com.evil.example/devicelogin", Until: &later}, false},
		{api.M365SignIn{Code: "ABCD-1234", URL: "http://microsoft.com/devicelogin", Until: &later}, false},
		{api.M365SignIn{Code: "ABCD-1234", URL: "https://microsoft.com@evil.example/", Until: &later}, false},
		{api.M365SignIn{Code: "ABCD-1234", URL: "javascript:alert(1)", Until: &later}, false},
		{api.M365SignIn{Account: "a@b.c"}, true},
	} {
		s.live.set(3, []api.RunProgress{{RunID: 7, M365SignIn: &c.in}}, now)
		if got := s.m365SignIn(run); (got != nil) != c.show {
			t.Errorf("%+v: %+v", c.in, got)
		}
	}
	other := run
	other.AgentID = 4
	done := run
	done.Status = api.StatusFailed
	if s.m365SignIn(other) != nil || s.m365SignIn(done) != nil {
		t.Error("shown for another agent's or a finished run")
	}
}

// APIRunJSON is a run with its progress as the REST API tells it (tests).
func (s *Server) APIRunJSON(ctx context.Context, id int64) any {
	run, err := s.store.GetRun(ctx, id)
	if err != nil {
		return err
	}
	a := toAPIRunJSON(run, true)
	a.Progress = s.apiProgressOf(ctx, run)
	return a
}
