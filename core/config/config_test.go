package config

import (
	"strings"
	"testing"
)

var testDefaults = Defaults{
	DatabaseURL: "postgres://app:app@127.0.0.1:5432/app?sslmode=disable",
	AdminAddr:   ":8220",
	MediaAddr:   ":8240",
}

func TestLoadPrefixAndValidation(t *testing.T) {
	t.Setenv("TESEA_ADMIN_ADDR", ":9000")
	t.Setenv("TESEA_LOG_LEVEL", "DEBUG")
	c, err := Load("TESEA", testDefaults)
	if err != nil {
		t.Fatal(err)
	}
	if c.AdminAddr != ":9000" || c.LogLevel != "debug" || c.DBMaxConns != 10 {
		t.Fatalf("loaded = %+v", c)
	}
	// The other app's prefix must not leak in.
	t.Setenv("TESEO_ADMIN_ADDR", ":1111")
	c, err = Load("TESEA", testDefaults)
	if err != nil || c.AdminAddr != ":9000" {
		t.Fatalf("prefix leak: %+v %v", c, err)
	}
	t.Setenv("TESEA_MEDIA_ADDR", ":9000")
	if _, err := Load("TESEA", testDefaults); err == nil {
		t.Fatal("same admin/media addr should fail")
	}
}

func TestLoadErrorsNamePrefixedVarNoLeak(t *testing.T) {
	t.Setenv("TESEO_DATABASE_URL", "mysql://u:s3cret@h/db")
	_, err := Load("TESEO", testDefaults)
	if err == nil || !strings.Contains(err.Error(), "TESEO_DATABASE_URL") ||
		strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("err = %v", err)
	}
	t.Setenv("TESEO_DATABASE_URL", "")
	t.Setenv("TESEO_DB_MAX_CONNS", "0")
	if _, err := Load("TESEO", testDefaults); err == nil ||
		!strings.Contains(err.Error(), "TESEO_DB_MAX_CONNS") {
		t.Fatalf("err = %v", err)
	}
}

func TestRedactedDatabaseURL(t *testing.T) {
	c := Config{DatabaseURL: "postgres://tesea:s3cret@db:5432/tesea?sslmode=disable"}
	if got := c.RedactedDatabaseURL(); got != "postgres://tesea@db:5432/tesea" {
		t.Fatalf("redacted = %q", got)
	}
}
