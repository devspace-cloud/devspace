package util

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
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

// fileURL builds a file URL that is valid for both unix paths and windows drive paths.
func fileURL(dir string) string {
	p := filepath.ToSlash(dir)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return "file://" + p
}

// useTempDependencyFolder points the dependency cache at a fresh folder and starts
// with no source marked as fetched.
func useTempDependencyFolder(t *testing.T) {
	t.Helper()
	oldFolder := DependencyFolderPath
	DependencyFolderPath = filepath.Join(t.TempDir(), "dependencies")
	ResetFetchedSources()
	t.Cleanup(func() {
		DependencyFolderPath = oldFolder
		ResetFetchedSources()
	})
}

func newOrigin(t *testing.T, content string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	origin := filepath.Join(t.TempDir(), "origin")
	assert.NilError(t, os.MkdirAll(origin, 0755))
	out, err := exec.Command("git", "-C", origin, "init", "-q", "-b", "main").CombinedOutput()
	assert.NilError(t, err, string(out))
	gitCommit(t, origin, content)
	return origin
}

func readSource(t *testing.T, source *latest.SourceConfig) string {
	t.Helper()
	configPath, err := DownloadDependency(context.Background(), "", source, log.Discard)
	assert.NilError(t, err)
	if info, statErr := os.Stat(configPath); statErr == nil && info.IsDir() {
		configPath = filepath.Join(configPath, "devspace.yaml")
	}
	content, err := os.ReadFile(configPath)
	assert.NilError(t, err)
	return string(content)
}

func TestDownloadDependencyPullsOncePerProcess(t *testing.T) {
	useTempDependencyFolder(t)
	origin := newOrigin(t, "version: first\n")

	source := &latest.SourceConfig{Git: fileURL(origin), Branch: "main"}
	assert.Equal(t, readSource(t, source), "version: first\n")

	// a new commit is not fetched again within the same process
	gitCommit(t, origin, "version: second\n")
	assert.Equal(t, readSource(t, source), "version: first\n")

	// after a reset the source is pulled again
	ResetFetchedSources()
	assert.Equal(t, readSource(t, source), "version: second\n")
}

func TestDownloadDependencyDisablePullNeverPulls(t *testing.T) {
	useTempDependencyFolder(t)
	origin := newOrigin(t, "version: first\n")

	source := &latest.SourceConfig{Git: fileURL(origin), Branch: "main", DisablePull: true}
	assert.Equal(t, readSource(t, source), "version: first\n")

	gitCommit(t, origin, "version: second\n")
	ResetFetchedSources()
	assert.Equal(t, readSource(t, source), "version: first\n")
}

func TestDownloadDependencyFailedPullIsNotRetried(t *testing.T) {
	useTempDependencyFolder(t)
	origin := newOrigin(t, "version: first\n")

	source := &latest.SourceConfig{Git: fileURL(origin), Branch: "main"}
	assert.Equal(t, readSource(t, source), "version: first\n")

	// the failed pull falls back to the cached copy and is logged, not retried
	moved := origin + "-moved"
	assert.NilError(t, os.Rename(origin, moved))
	assert.Equal(t, readSource(t, source), "version: first\n")

	assert.NilError(t, os.Rename(moved, origin))
	gitCommit(t, origin, "version: second\n")
	assert.Equal(t, readSource(t, source), "version: first\n")
}

func TestDownloadDependencyURLDownloadsOncePerProcess(t *testing.T) {
	useTempDependencyFolder(t)

	var requests int32
	body := "version: first\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	source := &latest.SourceConfig{Path: server.URL + "/devspace.yaml"}
	assert.Equal(t, readSource(t, source), "version: first\n")

	body = "version: second\n"
	assert.Equal(t, readSource(t, source), "version: first\n")
	assert.Equal(t, atomic.LoadInt32(&requests), int32(1))

	ResetFetchedSources()
	assert.Equal(t, readSource(t, source), "version: second\n")
	assert.Equal(t, atomic.LoadInt32(&requests), int32(2))
}

func TestDownloadDependencyURLErrorKeepsCacheAndRetries(t *testing.T) {
	useTempDependencyFolder(t)

	var fail atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("version: good\n"))
	}))
	defer server.Close()

	source := &latest.SourceConfig{Path: server.URL + "/devspace.yaml"}
	assert.Equal(t, readSource(t, source), "version: good\n")

	// a failed download leaves the cached file intact and the source unfetched
	fail.Store(true)
	ResetFetchedSources()
	assert.Equal(t, readSource(t, source), "version: good\n")

	fail.Store(false)
	assert.Equal(t, readSource(t, source), "version: good\n")
}

func TestDownloadDependencyURLErrorWithoutCacheFails(t *testing.T) {
	useTempDependencyFolder(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer server.Close()

	_, err := DownloadDependency(context.Background(), "", &latest.SourceConfig{Path: server.URL + "/devspace.yaml"}, log.Discard)
	assert.ErrorContains(t, err, "500")
}
