package db

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The attributes logged after connecting must name the server and never contain
// any part of the password, however the DSN spells it.
func TestConnectionAttrsLeaveOutPassword(t *testing.T) {
	const secret = "s3cr3t"
	for name, dsn := range map[string]string{
		"URL":                    "postgres://fantasy:s3cr3t@ff-pg:5432/ff",
		"URL, password only":     "postgres://:s3cr3t@ff-pg:5432/ff?user=fantasy",
		"URL, encoded # and ?":   "postgres://fantasy:s3cr3t%23s3cr3t%3Fs3cr3t@ff-pg:5432/ff",
		"URL, bare # in it":      "postgres://fantasy:s3cr3t#s3cr3t@ff-pg:5432/ff",
		"URL, bare ? in it":      "postgres://fantasy:s3cr3t?s3cr3t@ff-pg:5432/ff",
		"URL, query parameter":   "postgres://fantasy@ff-pg:5432/ff?password=s3cr3t",
		"key=value":              "host=ff-pg port=5432 user=fantasy dbname=ff password=s3cr3t",
		"spaces around the =":    "host=ff-pg port=5432 user=fantasy dbname=ff password = s3cr3t",
		"quoted":                 "host=ff-pg port=5432 user=fantasy dbname=ff password='s3cr3t s3cr3t'",
		"quoted, escaped quotes": `host=ff-pg port=5432 user=fantasy dbname=ff password = 's3cr3t\' s3cr3t'`,
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := pgxpool.ParseConfig(dsn)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			got := connectionAttrs(cfg.ConnConfig).String()
			if strings.Contains(got, secret) {
				t.Errorf("password leaked: %s", got)
			}
			if want := "[host=ff-pg port=5432 database=ff user=fantasy]"; got != want {
				t.Errorf("attrs = %s, want %s", got, want)
			}
		})
	}
}

// A DSN that cannot be parsed ends up in an error, which is logged too.
func TestParseDSNErrorLeavesOutPassword(t *testing.T) {
	for name, dsn := range map[string]string{
		"URL, bad port":           "postgres://fantasy:s3cr3t@ff-pg:port/ff",
		"URL, bare / in password": "postgres://fantasy:x/s3cr3t@ff-pg:5432/ff",
		"URL, bad escape":         "postgres://fantasy:%zzs3cr3t@ff-pg:5432/ff",
		"spaces around the =":     "host=ff-pg port=x password = s3cr3t",
		"quoted, escaped quote":   `host=ff-pg port=x password='a\' s3cr3t'`,
		"wrong scheme":            "postgre://fantasy:s3cr3t@ff-pg:5432/ff",
		"URL, quoted by pgx":      "postgres://fantasy:x/ab`: s3cr3t@ff-pg:5432/ff",
		"missing space":           "host=ff-pg target_session_attrs=any;password=s3cr3t",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := New(t.Context(), dsn)
			if err == nil {
				t.Fatal("DSN was accepted")
			}
			if strings.Contains(err.Error(), "s3cr3t") {
				t.Errorf("password leaked: %v", err)
			}
		})
	}
}
