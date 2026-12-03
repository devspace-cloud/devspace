package util

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/loft-sh/devspace/pkg/devspace/config/versions/latest"
	"github.com/loft-sh/devspace/pkg/util/log"
	"gotest.tools/assert"
)

func gitCommit(t *testing.T, dir, content string) {
	t.Helper()
	assert.NilError(t, os.WriteFile(filepath.Join(dir, "devspace.yaml"), []byte(content), 0644))
	for _, args := range [][]string{
		{"add", "."},
		{"-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-q", "-m", content},
	} {
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		assert.NilError(t, err, string(out))
	}
}

func TestDownloadDependencyPullsOncePerProcess(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	oldFolder := DependencyFolderPath
	DependencyFolderPath = filepath.Join(t.TempDir(), "dependencies")
	ResetFetchedSources()
	defer func() {
		DependencyFolderPath = oldFolder
		ResetFetchedSources()
	}()

	origin := filepath.Join(t.TempDir(), "origin")
	assert.NilError(t, os.MkdirAll(origin, 0755))
	out, err := exec.Command("git", "-C", origin, "init", "-q", "-b", "main").CombinedOutput()
	assert.NilError(t, err, string(out))
	gitCommit(t, origin, "version: first\n")

	source := &latest.SourceConfig{Git: "file://" + filepath.ToSlash(origin), Branch: "main"}
	read := func() string {
		configPath, err := DownloadDependency(context.Background(), "", source, log.Discard)
		assert.NilError(t, err)
		content, err := os.ReadFile(configPath)
		assert.NilError(t, err)
		return string(content)
	}

	assert.Equal(t, read(), "version: first\n")

	// a new commit is not fetched again within the same process
	gitCommit(t, origin, "version: second\n")
	assert.Equal(t, read(), "version: first\n")

	// after a reset the source is pulled again
	ResetFetchedSources()
	assert.Equal(t, read(), "version: second\n")
}
