package main

import (
	"strings"
	"testing"
)

func TestStorageRejectsUnsafeScopeBeforeAccess(t *testing.T) {
	t.Setenv("M2SH_GCP_PROJECT", "test-project")
	t.Setenv("M2SH_GCP_REGION", "us-central1")
	t.Setenv("R2_BUCKET", "fixture-bucket")
	t.Setenv("R2_ACCOUNT_ID", "")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"verify", "--stage", "preview", "--apply"}, "flag provided but not defined"},
		{[]string{"verify", "--stage", "../bad"}, "valid --stage"},
		{[]string{"verify", "--stage", "preview", "--manifest", "ref", "--prefix", "uploads"}, "at most one"},
		{[]string{"migrate", "--stage", "preview", "--from", "r2", "--to", "gcs", "--prefix", "", "--apply"}, "empty storage scope"},
		{[]string{"migrate", "--stage", "preview", "--from", "r2", "--to", "gcs", "--manifest="}, "empty storage scope"},
		{[]string{"migrate", "--stage", "preview", "--from", "gcs", "--to", "r2"}, "usage:"},
		{[]string{"verify", "--stage", "preview"}, "R2_ACCOUNT_ID"},
	} {
		err := run(append([]string{"storage"}, tc.args...))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("expected %q, got %v", tc.want, err)
		}
	}
}
