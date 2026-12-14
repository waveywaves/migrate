package main

import (
	"encoding/json"
	"testing"
)

func TestEmptyTenantFlagCannotSelectFullMigration(t *testing.T) {
	if err := run([]string{"convex", "--from", "https://source.example", "--to", "localstack", "--tenant="}); err == nil {
		t.Fatal("an explicitly empty tenant must not fall through to a whole deployment migration")
	}
}

func TestBundleVerificationChecksContentWithoutLosingIntegerPrecision(t *testing.T) {
	b := func(row string) tenantBundle {
		return tenantBundle{"notes", []json.RawMessage{json.RawMessage(row)}, json.RawMessage(`{"revision":"r1"}`)}
	}
	a := b(`{"n":9007199254740993,"s":"note"}`)
	for _, tc := range []struct {
		row   string
		equal bool
	}{
		{`{"s":"note","n":9007199254740993}`, true},
		{`{"n":9007199254740992,"s":"note"}`, false},
	} {
		got, err := equalTenantBundles(a, b(tc.row))
		if err != nil || got != tc.equal {
			t.Fatalf("equal=%v err=%v", got, err)
		}
	}
}
