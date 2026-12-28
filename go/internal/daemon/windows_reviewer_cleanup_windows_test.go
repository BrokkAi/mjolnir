//go:build windows

package daemon

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// The test executable acts as the SSH transport for this isolated fixture.
func init() {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(os.Args[0])), ".exe")
	if os.Getenv("MJ_TEST_REVIEW_CLEANUP_SSH") != "1" || name != "ssh" {
		return
	}
	line := strings.Join(os.Args[1:], " ")
	log, err := os.OpenFile(os.Getenv("MJ_TEST_REVIEW_CLEANUP_LOG"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		os.Exit(90)
	}
	if _, err := fmt.Fprintln(log, line); err != nil {
		os.Exit(96)
	}
	if err := log.Close(); err != nil {
		os.Exit(96)
	}
	if _, err := fmt.Print(core.SSHStartMarker); err != nil {
		os.Exit(96)
	}
	marker := os.Getenv("MJ_TEST_REVIEW_CLEANUP_PUBLISHED")
	switch {
	case strings.Contains(line, "PROCESSOR_ARCHITECTURE"):
		fmt.Println("AMD64")
	case strings.Contains(line, `"windows-store"`) && strings.Contains(line, `"ensure"`):
		if _, err := os.Stat(marker); err != nil {
			fmt.Fprint(os.Stderr, "hel-run-missing\r\n")
			os.Exit(1)
		}
		fmt.Fprint(os.Stderr, "hel-run-start\n\nhel-run-exit: 0\n")
	case strings.Contains(line, "tar.exe"):
		if n, err := io.Copy(io.Discard, os.Stdin); err != nil || n <= 65536 {
			os.Exit(96)
		}
	case strings.Contains(line, `"windows-store"`) && strings.Contains(line, `"publish"`):
		if !strings.Contains(line, os.Getenv("MJ_TEST_REVIEW_NEW_DIGEST")) {
			os.Exit(97)
		}
		if err := os.WriteFile(marker, []byte("published"), 0o600); err != nil {
			os.Exit(91)
		}
	case strings.Contains(line, `"windows-store"`) && strings.Contains(line, `"cleanup"`):
	case strings.Contains(line, `"worker" "stop"`):
	case strings.Contains(line, `"windows-cleanup"`):
		if _, err := os.Stat(marker); err != nil {
			os.Exit(92)
		}
		if strings.Count(line, os.Getenv("MJ_TEST_REVIEW_CHILD_ID")) < 3 || strings.Contains(line, os.Getenv("MJ_TEST_REVIEW_PARENT_ID")) {
			fmt.Fprintln(os.Stderr, "cleanup did not name only the child paths")
			os.Exit(95)
		}
		root := os.Getenv("MJ_TEST_REVIEW_CLEANUP_ROOT")
		if err := worker.WindowsCleanup(root, false, []string{root, os.Getenv("MJ_TEST_REVIEW_CLEANUP_PROFILE")}); err != nil {
			os.Exit(93)
		}
		fmt.Fprint(os.Stderr, "hel-run-start\n\nhel-run-exit: 0\n")
	default:
		fmt.Fprintln(os.Stderr, "unexpected fake SSH command", line)
		os.Exit(94)
	}
	os.Exit(0)
}

func TestReviewerClosePreparesChangedWindowsPinBeforeCleanup(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ssh.exe"), data, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(core.ControlMasterEnv, "off")
	t.Setenv("MJ_TEST_REVIEW_CLEANUP_SSH", "1")
	t.Setenv("MJ_TEST_REVIEW_CLEANUP_LOG", filepath.Join(dir, "ssh.log"))
	t.Setenv("MJ_TEST_REVIEW_CLEANUP_PUBLISHED", filepath.Join(dir, "new-pin"))
	root, profile := filepath.Join(dir, "child-worker"), filepath.Join(dir, "child-profile")
	t.Setenv("MJ_TEST_REVIEW_CLEANUP_ROOT", root)
	t.Setenv("MJ_TEST_REVIEW_CLEANUP_PROFILE", profile)
	for _, path := range []string{root, profile} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "owned"), []byte("old worker"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The remote has only an old build; the daemon's newly pinned build is absent.
	if err := os.WriteFile(filepath.Join(dir, "old-pin"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "new-worker.exe")
	payload := make([]byte, 150*1024)
	stateBits := uint32(0x9e3779b9)
	for i := range payload {
		stateBits ^= stateBits << 13
		stateBits ^= stateBits >> 17
		stateBits ^= stateBits << 5
		payload[i] = byte(stateBits)
	}
	if err := os.WriteFile(source, append(payload, core.WorkerBuildStamp()...), 0o600); err != nil {
		t.Fatal(err)
	}
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_TEST_REVIEW_NEW_DIGEST", digest)
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	workspace, err := store.CreateWorkspace("review cleanup")
	if err != nil {
		t.Fatal(err)
	}
	parentID, childID := "0123456789abcdef0123456789abcdef", "11111111111111111111111111111111"
	t.Setenv("MJ_TEST_REVIEW_PARENT_ID", parentID)
	t.Setenv("MJ_TEST_REVIEW_CHILD_ID", childID)
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "recorded.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`}
	settings := core.TargetRuntimeSettingsFromTemplate(template)
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	parent.TargetTemplateID = "winbox"
	parent.TargetRuntime = &settings
	parent.Target = core.TargetLocatorSshBare{Host: "recorded.test", Workspace: `.local\share\hel\workspaces\` + parentID}
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateError)
	child.TargetTemplateID = "winbox"
	child.TargetRuntime = &settings
	child.Target = core.TargetLocatorSshBare{Host: "recorded.test", Workspace: `.local\share\hel\workspaces\` + parentID, WorkerID: &childID}
	relation := runtimeTestSubagent(childID, parentID)
	relation.Kind = core.SubagentKindReviewer
	if err := store.SaveSubagentSession(&child, &relation); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err = state.destroyReviewerChild(ctx, childID)
	log, readErr := os.ReadFile(filepath.Join(dir, "ssh.log"))
	if err != nil || readErr != nil {
		t.Fatalf("close reviewer: %v; log error %v; commands:\n%s", err, readErr, log)
	}
	text := string(log)
	publish, cleanup := strings.Index(text, `"publish"`), strings.Index(text, `"windows-cleanup"`)
	if publish < 0 || cleanup < 0 || publish >= cleanup {
		t.Fatalf("publish must precede cleanup:\n%s", text)
	}
	for _, path := range []string{root, profile} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("child path %s: %v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "old-pin")); err != nil {
		t.Fatalf("old build unexpectedly removed: %v", err)
	}
}
