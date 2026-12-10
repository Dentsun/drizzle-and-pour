// Package migrations_test checks every service and simulator migration directory without a database: goose refuses
// two files with the same version number, which two parallel branches can add without a merge conflict.
package migrations_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var versionRe = regexp.MustCompile(`^(\d+)_.*\.sql$`)

// duplicateVersions returns one message per version number used by more than one .sql file in dir.
func duplicateVersions(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	byVersion := map[string][]string{}
	for _, e := range entries {
		if m := versionRe.FindStringSubmatch(e.Name()); m != nil {
			v := strings.TrimLeft(m[1], "0")
			byVersion[v] = append(byVersion[v], e.Name())
		}
	}
	var out []string
	for v, files := range byVersion {
		if len(files) > 1 {
			out = append(out, "version "+v+" is used by "+strings.Join(files, ", "))
		}
	}
	return out
}

func TestDuplicateVersionsDetected(t *testing.T) {
	cases := []struct {
		name  string
		files []string
		dups  int
	}{
		{"unique", []string{"00001_a.sql", "00002_b.sql", "migrations.go"}, 0},
		{"same number", []string{"00004_x.sql", "00004_y.sql", "00005_z.sql"}, 1},
		{"padding differs", []string{"00004_x.sql", "4_y.sql"}, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range c.files {
				if err := os.WriteFile(filepath.Join(dir, f), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if got := len(duplicateVersions(t, dir)); got != c.dups {
				t.Fatalf("got %d duplicates, want %d", got, c.dups)
			}
		})
	}
}

func TestNoDuplicateMigrationVersions(t *testing.T) {
	var dirs []string
	for _, pattern := range []string{"../../services/*/db/migrations", "../../sims/*/db/migrations"} {
		m, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, m...)
	}
	if len(dirs) == 0 {
		t.Fatal("no migration directories found")
	}
	for _, dir := range dirs {
		for _, d := range duplicateVersions(t, dir) {
			t.Errorf("%s: %s", dir, d)
		}
	}
}
