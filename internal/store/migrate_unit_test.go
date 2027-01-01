package store

import (
	"testing"
)

func TestSplitSQLEdgeCases(t *testing.T) {
	stmts := splitSQL("CREATE TABLE a(x INT); -- comment; with semicolon\nINSERT INTO a VALUES('a;b');\n\nSELECT 1")
	if len(stmts) != 3 {
		t.Fatalf("expected 3 statements, got %d: %#v", len(stmts), stmts)
	}
	if stmts[1] != "INSERT INTO a VALUES('a;b')" {
		t.Fatalf("quoted semicolon split wrong: %q", stmts[1])
	}
	if stmts[2] != "SELECT 1" {
		t.Fatalf("trailing statement wrong: %q", stmts[2])
	}
	if got := splitSQL("-- only comment\n"); len(got) != 0 {
		t.Fatalf("comment-only should produce no statements: %#v", got)
	}
}
