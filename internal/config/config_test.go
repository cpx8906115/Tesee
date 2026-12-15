package config

import (
	"strings"
	"testing"
)

func TestDefaultsBesideTesee(t *testing.T) {
	c := Default()
	if c.AdminAddr != ":8220" || c.MediaAddr != ":8240" {
		t.Fatalf("defaults = %s/%s, want :8220/:8240", c.AdminAddr, c.MediaAddr)
	}
}

func TestLoadEnvAndValidation(t *testing.T) {
	t.Setenv("TESEA_ADMIN_ADDR", ":9000")
	t.Setenv("TESEA_LOG_LEVEL", "DEBUG")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.AdminAddr != ":9000" || c.LogLevel != "debug" {
		t.Fatalf("loaded = %+v", c)
	}

	t.Setenv("TESEA_MEDIA_ADDR", ":9000")
	if _, err := Load(); err == nil {
		t.Fatal("same admin/media addr should fail")
	}
}

func TestDatabaseURL(t *testing.T) {
	t.Setenv("TESEA_DATABASE_URL", "postgres://tesea:s3cret@db:5432/tesea?sslmode=disable")
	t.Setenv("TESEA_DB_MAX_CONNS", "6")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.DBMaxConns != 6 {
		t.Fatalf("DBMaxConns = %d", c.DBMaxConns)
	}
	redacted := c.RedactedDatabaseURL()
	if redacted != "postgres://tesea@db:5432/tesea" {
		t.Fatalf("redacted = %q", redacted)
	}
}

func TestDatabaseURLInvalidNoPasswordLeak(t *testing.T) {
	t.Setenv("TESEA_DATABASE_URL", "mysql://tesea:s3cret@db/tesea")
	_, err := Load()
	if err == nil {
		t.Fatal("non-postgres DSN should fail")
	}
	if got := err.Error(); len(got) > 0 && (strings.Contains(got, "s3cret")) {
		t.Fatalf("error leaks password: %q", got)
	}
	t.Setenv("TESEA_DATABASE_URL", "postgres://tesea:tesea@127.0.0.1:5432/tesea")
	t.Setenv("TESEA_DB_MAX_CONNS", "0")
	if _, err := Load(); err == nil {
		t.Fatal("DB_MAX_CONNS=0 should fail")
	}
}
