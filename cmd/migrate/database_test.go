package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNamedPlanNeedsNeitherSourceAccessNorDocker(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("PATH", "")
	t.Setenv("MIGRATE_SOURCE_KEY", "")
	for _, target := range []string{"localstack", "ministack"} {
		if err := run([]string{"convex", "--from", "https://sample.convex.cloud", "--to", target}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(".migrate"); !os.IsNotExist(err) {
		t.Fatalf("plan created local state: %v", err)
	}
}

func TestRejectChangedLocalCredentialFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("PG_PASSWORD=changed\nCOMPOSE_FILE=other.yaml\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := installConfig(path, "", false); err == nil {
		t.Fatal("accepted an untrusted Compose environment")
	}
}

func TestDatabasePlanRejectsUnsafeEndpoints(t *testing.T) {
	for _, pair := range [][2]string{
		{"https://source.example:443", "https://source.example/"},
		{"https://source.example", "https://other.convex.cloud"},
		{"https://source.example", "postgresql://rds.example"},
		{"https://source.example", "http://backend.example"},
		{"https://source.example", "https://user:password@backend.example"},
	} {
		if err := migrateDatabase(pair[0], pair[1], false); err == nil {
			t.Errorf("accepted unsafe endpoints %q", pair)
		}
	}
}
