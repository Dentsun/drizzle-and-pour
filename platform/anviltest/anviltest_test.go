package anviltest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
