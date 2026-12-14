//go:build !oci

package main

import (
	"net/url"
	"testing"
)

func TestBuildGoOraDSN(t *testing.T) {
	cfg, err := parseConnConfig(envFromMap(map[string]string{
		"ORACLE_USER":     "scott",
		"ORACLE_PASSWORD": "tiger",
		"ORACLE_HOST":     "db.example.com",
		"ORACLE_PORT":     "1521",
		"ORACLE_SERVICE":  "ORCLPDB1",
	}))
	if err != nil {
		t.Fatalf("parseConnConfig failed: %v", err)
	}
	if cfg.PrefetchRows != defaultPrefetchRows {
		t.Fatalf("expected default PrefetchRows=%d, got %d", defaultPrefetchRows, cfg.PrefetchRows)
	}
	if cfg.PrefetchRowsExplicit {
		t.Fatalf("expected PrefetchRowsExplicit=false")
	}

	dsn, err := buildGoOraDSN(cfg)
	if err != nil {
		t.Fatalf("buildGoOraDSN failed: %v", err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("url.Parse(%q) failed: %v", dsn, err)
	}
	if got := u.Query().Get("PREFETCH_ROWS"); got != "2000" {
		t.Fatalf("expected PREFETCH_ROWS=2000, got %q in %q", got, dsn)
	}

	// ORACLE_DSN injection when PREFETCH_ROWS is not set
	cfgDSN, err := parseConnConfig(envFromMap(map[string]string{
		"ORACLE_DSN":       "oracle://u:p@host:1521/svc",
		"ORACLE_LOB_FETCH": "stream",
	}))
	if err != nil {
		t.Fatalf("parseConnConfig DSN failed: %v", err)
	}
	dsn2, err := buildGoOraDSN(cfgDSN)
	if err != nil {
		t.Fatalf("buildGoOraDSN DSN failed: %v", err)
	}
	u2, _ := url.Parse(dsn2)
	if u2.Query().Get("PREFETCH_ROWS") != "2000" {
		t.Fatalf("expected injected PREFETCH_ROWS=2000, got %q", dsn2)
	}
	if u2.Query().Get("LOB FETCH") != "STREAM" {
		t.Fatalf("expected LOB FETCH=STREAM, got %q", dsn2)
	}

	// Reject > 65535 for go-ora
	cfgTooLarge, err := parseConnConfig(envFromMap(map[string]string{
		"ORACLE_DSN":           "oracle://u:p@host:1521/svc",
		"ORACLE_PREFETCH_ROWS": "70000",
	}))
	if err != nil {
		t.Fatalf("parseConnConfig failed: %v", err)
	}
	if _, err := buildGoOraDSN(cfgTooLarge); err == nil {
		t.Fatalf("expected buildGoOraDSN to reject PREFETCH_ROWS=70000")
	}
}
