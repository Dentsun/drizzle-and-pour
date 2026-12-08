package anviltest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Test binaries of one `go test -p N` run build the token image on one daemon at the same time. A shared tag is one that
// another binary's Terminate can remove, so each build gets its own.
func TestBuildTag_IsUniquePerBuild(t *testing.T) {
	first, second := buildTag(), buildTag()
	if first == second || first == "latest" || second == "latest" {
		t.Errorf("builds share the tag %q and %q", first, second)
	}
}

func TestImage_MatchesComposeAndDockerfile(t *testing.T) {
	for _, path := range []string{
		filepath.Join("..", "..", "deploy", "compose", "compose.chain.yml"),
		filepath.Join("..", "..", "contracts", "Dockerfile"),
	} {
		body, err := os.ReadFile(path) //nolint:gosec // G304: fixed repository paths
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), Image) {
			t.Errorf("%s does not use %s: a chain test and the stack would run different Foundry versions", path, Image)
		}
	}
}
