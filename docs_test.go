package integration_test

import (
	"os"
	"regexp"
	"testing"
)

// Every variable of .env.example is described in the table of the README.
func TestEnvVariablesAreDocumented(t *testing.T) {
	env, err := os.ReadFile(".env.example")
	if err != nil {
		t.Fatal(err)
	}
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?m)^#?\s*([A-Z][A-Z0-9_]+)=`)
	seen := 0
	for _, m := range re.FindAllStringSubmatch(string(env), -1) {
		seen++
		name := m[1]
		if name == "SERVICE_NAME" {
			continue // the name of the process, not a setting to explain
		}
		if !regexp.MustCompile("`"+name+"`").Match(readme) && !regexp.MustCompile("`"+name[:len(name)-len(regexp.MustCompile(`[A-Z0-9]+$`).FindString(name))]+`\*`).Match(readme) {
			t.Errorf("%s is in .env.example but not in the table of README.md", name)
		}
	}
	if seen < 20 {
		t.Fatalf("only %d variables found in .env.example", seen)
	}
}
