package pg

import "testing"

func TestLoadConfigDefaults(t *testing.T) {
	for _, k := range []string{"HOST", "PORT", "USER", "PASSWORD", "DATABASE"} {
		t.Setenv("DRIZZLE_PG_"+k, "")
	}
	got, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	want := Config{Host: "localhost", Port: 5432, User: "drizzle", Password: "drizzle", Database: "postgres"}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestLoadConfigOverrides(t *testing.T) {
	t.Setenv("DRIZZLE_PG_HOST", "db")
	t.Setenv("DRIZZLE_PG_PORT", "15432")
	t.Setenv("DRIZZLE_PG_USER", "u")
	t.Setenv("DRIZZLE_PG_PASSWORD", "p@ss/word")
	t.Setenv("DRIZZLE_PG_DATABASE", "ledger")
	got, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	want := Config{Host: "db", Port: 15432, User: "u", Password: "p@ss/word", Database: "ledger"}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestLoadConfigRejectsBadPort(t *testing.T) {
	for _, port := range []string{"abc", "0", "70000", "-1"} {
		t.Setenv("DRIZZLE_PG_PORT", port)
		if _, err := LoadConfig(); err == nil {
			t.Errorf("port %q: want error", port)
		}
	}
}

func TestDSNEscapesCredentials(t *testing.T) {
	c := Config{Host: "h", Port: 5432, User: "u@x", Password: "p@ss/w:rd", Database: "d"}
	want := "postgres://u%40x:p%40ss%2Fw%3Ard@h:5432/d"
	if got := c.DSN(); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}
