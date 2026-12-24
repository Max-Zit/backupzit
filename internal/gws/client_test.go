package gws

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// testKey is a service account key file made for the tests.
func testKey(t testing.TB) []byte {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]string{"type": "service_account", "client_email": "backup@project-1.iam.gserviceaccount.com",
		"client_id": "100000000000000000001", "private_key_id": "abc123", "token_uri": "https://evil.example/token",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))})
	return b
}

// fakeHosts points every API at one test server.
func fakeHosts(t testing.TB, h http.Handler) {
	t.Helper()
	ts := httptest.NewServer(h)
	old := []string{TokenURL, DirectoryURL, GmailURL, DriveURL, CalendarURL, PeopleURL}
	oldWait := retryWait
	TokenURL, DirectoryURL, GmailURL, DriveURL, CalendarURL, PeopleURL = ts.URL+"/token", ts.URL+"/admin/directory/v1", ts.URL, ts.URL, ts.URL+"/calendar/v3", ts.URL+"/v1"
	retryWait = func(int, string) time.Duration { return time.Millisecond }
	t.Cleanup(func() {
		ts.Close()
		TokenURL, DirectoryURL, GmailURL, DriveURL, CalendarURL, PeopleURL = old[0], old[1], old[2], old[3], old[4], old[5]
		retryWait = oldWait
	})
}

func TestParseKey(t *testing.T) {
	good := testKey(t)
	k, err := ParseKey(good)
	if err != nil || k.ClientID != "100000000000000000001" {
		t.Fatalf("%+v %v", k, err)
	}
	for name, b := range map[string]string{
		"not JSON":     "hello",
		"another type": strings.Replace(string(good), "service_account", "authorized_user", 1),
		"bad email":    strings.Replace(string(good), "backup@project-1.iam.gserviceaccount.com", "a@evil.example", 1),
		"no key":       `{"type":"service_account","client_email":"a@b.iam.gserviceaccount.com","client_id":"123456"}`,
		"large":        strings.Repeat(" ", maxKeyFile) + string(good),
	} {
		if _, err := ParseKey([]byte(b)); err == nil {
			t.Errorf("%s accepted", name)
		} else if strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("%s: the error shows the key", name)
		}
	}
}

func TestUsersPagesRetriesAndDelegation(t *testing.T) {
	calls := 0
	fakeHosts(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			parts := strings.Split(r.FormValue("assertion"), ".")
			b, _ := base64.RawURLEncoding.DecodeString(parts[1])
			var c struct{ Sub, Aud, Scope string }
			_ = json.Unmarshal(b, &c)
			if c.Aud != "https://oauth2.googleapis.com/token" {
				t.Errorf("aud %q", c.Aud)
			}
			if c.Scope != ScopeUsers {
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, `{"error":"unauthorized_client","error_description":"Client is unauthorized"}`)
				return
			}
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("no token on %s", r.URL)
		}
		calls++
		switch {
		case calls == 1:
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error":{"code":403,"message":"slow","errors":[{"reason":"userRateLimitExceeded"}]}}`)
		case r.URL.Query().Get("pageToken") == "":
			fmt.Fprint(w, `{"users":[{"primaryEmail":"a@x.com"}],"nextPageToken":"p2"}`)
		default:
			fmt.Fprint(w, `{"users":[{"primaryEmail":"b@x.com","suspended":true}]}`)
		}
	}))
	k, err := ParseKey(testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(k)
	us, err := c.Users(context.Background(), "admin@x.com")
	if err != nil || len(us) != 2 || !us[1].Suspended {
		t.Fatalf("%+v %v", us, err)
	}
	if n, _ := c.Throttled(); n != 1 {
		t.Errorf("throttled %d", n)
	}
	if _, err := c.SharedDrives(context.Background(), "admin@x.com"); !IsNotDelegated(err) {
		t.Errorf("scope not delegated: %v", err)
	}
	if err := c.As("a@x.com", ScopeUsers).getJSON(context.Background(), "https://evil.example/x", &struct{}{}); err == nil || !strings.Contains(err.Error(), "not Google's") {
		t.Errorf("token sent to another host: %v", err)
	}
}
