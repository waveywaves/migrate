package main

import "testing"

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
