package main

import (
	"testing"

	"market-terminal/internal/database"
)

func TestReportFailedRejectsUnreadableEndpoints(t *testing.T) {
	if reportFailed(&database.TrimReport{IntegrityOK: true}) {
		t.Fatal("clean report marked failed")
	}
	if !reportFailed(&database.TrimReport{
		IntegrityOK: true,
		Endpoints:   []database.TrimEndpoint{{Name: "classic_zero", Unreadable: 1}},
	}) {
		t.Fatal("unreadable rows were not treated as failure; --apply would swap a lossy copy")
	}
}
