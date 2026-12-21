package server_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// 0.79: /api/v1/zit/info, last_test on jobs and category on runs (FullZit).
func TestZitInfoAndLastTest(t *testing.T) {
	x := newRemoveEnv(t, "0.62.0")
	ctx := x.e.ctx
	tok := apiToken(t, x.admin, "viewer")

	// Without a token: product, version and features only.
	resp, err := x.e.ts.Client().Get(x.e.ts.URL + "/api/v1/zit/info")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var anon map[string]any
	if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &anon) != nil || anon["product"] != "backupzit" || anon["features"] == nil {
		t.Fatalf("zit/info without a token: %d %s", resp.StatusCode, b)
	}
	if _, ok := anon["instance_id"]; ok {
		t.Error("instance_id without a token")
	}
	// With the token: the instance and the token's own rights, the same
	// instance every time.
	var first string
	for range 2 {
		code, body := apiCall(t, x.e, tok, "GET", "/api/v1/zit/info")
		var info struct {
			InstanceID string `json:"instance_id"`
			Token      struct {
				Name   string   `json:"name"`
				Role   string   `json:"role"`
				Scopes []string `json:"scopes"`
			} `json:"token"`
		}
		if code != 200 || json.Unmarshal([]byte(body), &info) != nil || len(info.InstanceID) != 36 || info.Token.Role != "viewer" ||
			strings.Join(info.Token.Scopes, ",") != "read" || !strings.HasPrefix(info.Token.Name, "tool") {
			t.Fatalf("zit/info with a token: %d %s", code, body)
		}
		if first == "" {
			first = info.InstanceID
		} else if info.InstanceID != first {
			t.Errorf("instance_id changed: %s %s", first, info.InstanceID)
		}
		if strings.Contains(body, "bzt_") {
			t.Error("the token itself is in the answer")
		}
	}
	if code, _ := apiCall(t, x.e, "bzt_wrong", "GET", "/api/v1/zit/info"); code != 401 {
		t.Errorf("a wrong token: %d", code)
	}

	// last_test: null before any restore test, then the newest finished one.
	jobs, _ := x.e.store.ListJobs(ctx)
	job := jobs[0].ID
	lastTest := func() map[string]any {
		code, body := apiCall(t, x.e, tok, "GET", "/api/v1/jobs")
		var list []map[string]any
		if code != 200 || json.Unmarshal([]byte(body), &list) != nil {
			t.Fatalf("jobs: %d %s", code, body)
		}
		for _, j := range list {
			if j["id"].(float64) == float64(job) {
				if _, ok := j["last_test"]; !ok {
					t.Fatal("no last_test field")
				}
				m, _ := j["last_test"].(map[string]any)
				return m
			}
		}
		t.Fatal("job not listed")
		return nil
	}
	if lt := lastTest(); lt != nil {
		t.Fatalf("last_test before any test: %v", lt)
	}
	var older, newer int64
	if err := x.e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, status, queued_at, started_at, finished_at, message)
		VALUES($1,$2,'verify','schedule','','failed',now()-interval '2 day',now()-interval '2 day',now()-interval '2 day','old') RETURNING id`, x.agentID, job).Scan(&older); err != nil {
		t.Fatal(err)
	}
	if err := x.e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, status, queued_at, started_at, finished_at, message)
		VALUES($1,$2,'verify','schedule','','success',now()-interval '1 hour',now()-interval '1 hour',now()-interval '1 hour','Restored and verified 3 random files') RETURNING id`, x.agentID, job).Scan(&newer); err != nil {
		t.Fatal(err)
	}
	lt := lastTest()
	if lt == nil || lt["status"] != "success" || lt["run_id"].(float64) != float64(newer) || !strings.Contains(lt["detail"].(string), "verified") {
		t.Errorf("last_test: %v", lt)
	}
	code, body := apiCall(t, x.e, tok, "GET", "/api/v1/jobs/"+itoa(job))
	if code != 200 || !strings.Contains(body, `"last_test":{"run_id":`+itoa(newer)) {
		t.Errorf("job detail last_test: %d %s", code, body)
	}
	if code, body := apiCall(t, x.e, tok, "GET", "/api/v1/runs/"+itoa(older)); code != 200 || !strings.Contains(body, `"category":"restore_test"`) {
		t.Errorf("run category: %d %s", code, body)
	}
}
