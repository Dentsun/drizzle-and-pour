package pgtest_test

import (
	"testing"

	"github.com/Dentsun/drizzle-and-pour/platform/pgtest"
)

func TestBeforeCommit_IsTheStatementBeforeTheLastCommit(t *testing.T) {
	for _, tc := range []struct {
		sql  []string
		want string
	}{
		{[]string{"begin", "a", "commit", "begin", "b", "c", "commit"}, "c"},
		{[]string{"begin", "a", "rollback"}, ""},
		{[]string{"commit"}, ""},
		{nil, ""},
	} {
		if got := pgtest.BeforeCommit(tc.sql); got != tc.want {
			t.Errorf("BeforeCommit(%q) = %q, want %q", tc.sql, got, tc.want)
		}
	}
}
