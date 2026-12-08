package pg

import "testing"

func TestStatementName_FromSqlcCommentOrFirstWord(t *testing.T) {
	for sql, want := range map[string]string{
		"-- name: ReserveDaily :one\ninsert into limit_usage values ($1)": "ReserveDaily",
		"begin isolation level read committed":                            "begin",
		"commit":                                                          "commit",
		"  SELECT 1":                                                      "select",
		"select(1)":                                                       "select",
		"":                                                                "query",
		"   \n":                                                           "query",
		"-- name: ":                                                       "query",
		"(select 1)":                                                      "query",
	} {
		if got := statementName(sql); got != want {
			t.Errorf("statementName(%q) = %q, want %q", sql, got, want)
		}
	}
}
