package pgsql

import (
	"strings"
	"testing"
)

const dbScript = `--
-- PostgreSQL database dump
--
\restrict abc

SET statement_timeout = 0;
SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;
SELECT pg_catalog.set_config('search_path', '', false);

-- Name: app; Type: DATABASE; Schema: -; Owner: app_owner
CREATE DATABASE app WITH TEMPLATE = template0 ENCODING = 'LATIN1' LOCALE_PROVIDER = libc LOCALE = 'C';


ALTER DATABASE app OWNER TO "App Owner";

\connect app

COMMENT ON DATABASE app IS 'it''s; the
ALTER DATABASE postgres OWNER TO evil;
one';
ALTER DATABASE app SET search_path TO 'app', 'public';
ALTER DATABASE app SET my.value TO 'x
ALTER DATABASE postgres OWNER TO evil;
';
ALTER ROLE bob IN DATABASE app SET work_mem TO '64MB';
REVOKE CONNECT,TEMPORARY ON DATABASE app FROM PUBLIC;
GRANT CONNECT ON DATABASE app TO bob;
DROP DATABASE other;
CREATE TABLE "DATABASE" (x int);
`

func TestParseDatabaseSQL(t *testing.T) {
	create, settings := parseDatabaseSQL(dbScript, `new "name"`)
	if want := `CREATE DATABASE "new ""name""" WITH TEMPLATE = template0 ENCODING = 'LATIN1' LOCALE_PROVIDER = libc LOCALE = 'C'`; create != want {
		t.Errorf("create:\n%s\nwant\n%s", create, want)
	}
	n := `"new ""name"""`
	want := []string{
		`ALTER DATABASE ` + n + ` OWNER TO "App Owner"`,
		"COMMENT ON DATABASE " + n + " IS 'it''s; the\nALTER DATABASE postgres OWNER TO evil;\none'",
		`ALTER DATABASE ` + n + ` SET search_path TO 'app' , 'public'`,
		"ALTER DATABASE " + n + " SET my . value TO 'x\nALTER DATABASE postgres OWNER TO evil;\n'",
		`ALTER ROLE bob IN DATABASE ` + n + ` SET work_mem TO '64MB'`,
		`REVOKE CONNECT , TEMPORARY ON DATABASE ` + n + ` FROM PUBLIC`,
		`GRANT CONNECT ON DATABASE ` + n + ` TO bob`,
	}
	if strings.Join(settings, "\n|") != strings.Join(want, "\n|") {
		t.Errorf("settings:\n%s\nwant\n%s", strings.Join(settings, "\n|"), strings.Join(want, "\n|"))
	}
	// Strings with backslashes that end elsewhere: nothing is taken.
	if c, s := parseDatabaseSQL(strings.Replace(dbScript, "standard_conforming_strings = on", "standard_conforming_strings = off", 1), "x"); c != "" || len(s) != 0 {
		t.Errorf("taken without standard strings: %q %q", c, s)
	}
}

func TestDatabaseEntries(t *testing.T) {
	for l, want := range map[string]bool{
		"3372; 1262 16384 DATABASE - app app_owner":        true,
		"3373; 0 0 DATABASE PROPERTIES - app app_owner":    true,
		"3371; 0 0 ACL - DATABASE app app_owner":           true,
		"3370; 0 0 COMMENT - DATABASE app app_owner":       true,
		"215; 1259 16385 TABLE public t app_owner":         false,
		"3380; 0 0 ACL public TABLE t app_owner":           false,
		";     dbname: app":                                false,
		"3369; 0 16385 TABLE DATA public DATABASE someone": false,
	} {
		if dbEntry.MatchString(l) != want {
			t.Errorf("%q: %v", l, !want)
		}
	}
}
