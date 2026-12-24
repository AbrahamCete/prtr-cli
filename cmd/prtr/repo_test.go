package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readRepoFile(t *testing.T, parts ...string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(append([]string{"..", ".."}, parts...)...))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(raw), "\r\n", "\n")
}

// workflowStep returns the trimmed body of a named step, or "" when it is absent.
func workflowStep(workflow, name string) string {
	_, rest, found := strings.Cut(workflow, "- name: "+name+"\n")
	if !found {
		return ""
	}
	body, _, _ := strings.Cut(rest, "- name:")
	return strings.TrimSpace(body)
}

func TestReleaseVerifiesEverythingThatCIDoes(t *testing.T) {
	ci := readRepoFile(t, ".github", "workflows", "ci.yml")
	release := readRepoFile(t, ".github", "workflows", "release.yml")
	verify, publish, ok := strings.Cut(release, "\n  release:")
	if !ok || !strings.Contains(publish, "needs: verify") {
		t.Fatal("the release job must depend on a separate verify job")
	}
	for _, step := range []string{"Format check", "Vet", "Test with race detector", "Compile Windows test binaries", "Cross-compile all release targets"} {
		if want := workflowStep(ci, step); want == "" || workflowStep(verify, step) != want {
			t.Errorf("CI step %q is missing or differs in the release workflow", step)
		}
	}
	for _, workflow := range []string{ci, release} {
		for _, line := range strings.Split(workflow, "\n") {
			_, ref, uses := strings.Cut(line, "uses: ")
			if !uses {
				continue
			}
			_, sha, _ := strings.Cut(strings.Fields(ref)[0], "@")
			if len(sha) != 40 {
				t.Errorf("action is not pinned to a commit: %s", line)
			}
		}
	}
}

func TestModuleHasNoDependencies(t *testing.T) {
	if mod := readRepoFile(t, "go.mod"); mod != "module github.com/AbrahamCete/prtr-cli\n\ngo 1.24\n" {
		t.Fatalf("go.mod = %q", mod)
	}
}

func TestSpanishDocLength(t *testing.T) {
	if lines := strings.Count(readRepoFile(t, "docs", "reforma-digital-README.md"), "\n"); lines < 45 || lines > 58 {
		t.Fatalf("docs/reforma-digital-README.md has %d lines, want 45 to 58", lines)
	}
}
