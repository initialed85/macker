package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeVolumeHelper writes a stand-in for a privileged mount utility that records
// each invocation, so volume mount plumbing can be tested without a kernel.
func fakeVolumeHelper(t *testing.T, name, body string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, name+".log")
	script := filepath.Join(dir, name)
	scriptBody := "#!/bin/sh\nfor arg in \"$@\"; do echo \"$arg\" >> " + strconv.Quote(logPath) + "; done\n" + body + "\n"
	if err := os.WriteFile(script, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, logPath
}

func readHelperLog(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil
	}
	return lines
}

// armNullfsNode makes this node look, to Macker, like one whose OS can grant a
// read-only nullfs mount, whatever OS is running the suite. Three things have to be
// true before Macker reaches the helper-resolution code at all: the null filesystem
// bundle exists (useNullfsBundle stands one up in a temp dir), a non-Darwin CI host
// has the documented seam armed, and mount(8)'s privilege wrapper is findable.
func armNullfsNode(t *testing.T) {
	t.Helper()
	useNullfsBundle(t, true)
	t.Setenv("MACKER_TEST_ALLOW_NULLFS", "1")
	armPassThroughSudo(t)
}

// armPassThroughSudo puts a sudo on PATH that drops its option arguments and execs
// what it is given. Tests that strip PATH to prove a helper is resolved by absolute
// path hide sudo as well, and runPrivileged then answers "root or passwordless sudo
// is required" on any host that is not already root - so the outcome would depend on
// the machine running the suite rather than on the behaviour under test. Helpers
// named by absolute path stay unreachable by name, which is the thing those tests are
// about.
func armPassThroughSudo(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	passThrough := "#!/bin/sh\nwhile [ \"${1#-}\" != \"$1\" ]; do shift; done\nexec \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "sudo"), []byte(passThrough), 0o755); err != nil {
		t.Fatalf("create the pass-through sudo: %v", err)
	}
	t.Setenv("PATH", bin)
}

func TestParseVolumeOptions(t *testing.T) {
	host := t.TempDir()
	tests := []struct {
		input    string
		readOnly bool
	}{
		{input: host + ":/data", readOnly: false},
		{input: host + ":/data:ro", readOnly: true},
		{input: host + ":/usr/share/nginx/html:ro", readOnly: true},
	}
	for _, test := range tests {
		mount, err := parseVolume(test.input)
		if err != nil {
			t.Fatalf("parseVolume(%q): %v", test.input, err)
		}
		if mount.hostPath() != host {
			t.Fatalf("parseVolume(%q) host = %q, want %q", test.input, mount.hostPath(), host)
		}
		if mount.containerPath() != strings.SplitN(strings.TrimSuffix(test.input, ":ro"), ":", 2)[1] {
			t.Fatalf("parseVolume(%q) container = %q", test.input, mount.containerPath())
		}
		if mount.ReadOnly != test.readOnly {
			t.Fatalf("parseVolume(%q) ReadOnly = %v, want %v", test.input, mount.ReadOnly, test.readOnly)
		}
	}
}

func TestParseVolumeRejectsUnsupportedOptions(t *testing.T) {
	host := t.TempDir()
	invalid := []string{
		host + ":/data:rw",
		host + ":/data:RO",
		host + ":/data:noexec",
		host + ":/data:ro:extra",
		host + ":/data:",
		"/data",
		":/data",
		host + ":data",
	}
	for _, input := range invalid {
		if _, err := parseVolume(input); err == nil {
			t.Fatalf("parseVolume(%q) accepted an unsupported volume spec", input)
		} else if !strings.Contains(err.Error(), "HOST:CONTAINER") && !strings.Contains(err.Error(), "only :ro") && !strings.Contains(err.Error(), "absolute") {
			t.Fatalf("parseVolume(%q) error = %q, want an actionable message", input, err)
		}
	}
}

func TestParseVolumeReadOnlyMessageMentionsRo(t *testing.T) {
	host := t.TempDir()
	_, err := parseVolume(host + ":/data:rw")
	if err == nil {
		t.Fatal("expected :rw to be rejected")
	}
	if !strings.Contains(err.Error(), "only :ro is supported") {
		t.Fatalf("error = %q, want it to name the supported option", err)
	}
}

func TestInstallVolumeReadOnlyMountsNullfsReadOnly(t *testing.T) {
	mountHelper, mountLog := fakeVolumeHelper(t, "mount_nullfs", "exit 0")
	umountHelper, umountLog := fakeVolumeHelper(t, "umount", "exit 0")
	t.Setenv("MACKER_MOUNT_NULLFS", mountHelper)
	t.Setenv("MACKER_UMOUNT", umountHelper)
	t.Setenv("MACKER_TEST_ALLOW_NULLFS", "1")
	// Both helpers are named by absolute path, so the only host fact this test needs
	// is a privilege wrapper to exec them through. Without it the suite passes as root
	// and fails as anything else.
	armPassThroughSudo(t)

	rootfs := t.TempDir()
	host := t.TempDir()
	mount := volume{HostPath: host, ContainerPath: "/data", ReadOnly: true}
	if err := installVolume(rootfs, mount); err != nil {
		t.Fatal(err)
	}

	// A writable volume must stay a live symlink; enforcement is opt-in only.
	writable := volume{HostPath: host, ContainerPath: "/rw"}
	if err := installVolume(rootfs, writable); err != nil {
		t.Fatal(err)
	}
	link, err := os.Readlink(filepath.Join(rootfs, "rw"))
	if err != nil || link != host {
		t.Fatalf("writable volume link = %q, want %q (err %v)", link, host, err)
	}

	calls := readHelperLog(t, mountLog)
	if len(calls) != 4 {
		t.Fatalf("mount invocation = %q, want exactly four arguments", calls)
	}
	want := []string{"-o", "ro", host, filepath.Join(rootfs, "data")}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("mount invocation = %q, want %q", calls, want)
	}
	info, err := os.Lstat(filepath.Join(rootfs, "data"))
	if err != nil {
		t.Fatalf("read-only mount point missing: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatal("a read-only volume must not be a live symlink")
	}
	if !info.IsDir() {
		t.Fatalf("read-only mount point mode = %v, want a directory", info.Mode())
	}

	if err := unmountReadOnlyVolumes(rootfs, []volume{mount, writable}); err != nil {
		t.Fatal(err)
	}
	unmountCalls := readHelperLog(t, umountLog)
	if !reflect.DeepEqual(unmountCalls, []string{filepath.Join(rootfs, "data")}) {
		t.Fatalf("umount calls = %q, want only the read-only target", unmountCalls)
	}
}

func TestInstallVolumeReadOnlyFailsWhenMountFails(t *testing.T) {
	mountHelper, _ := fakeVolumeHelper(t, "mount_nullfs", "echo 'mount: unknown filesystem type' >&2; exit 1")
	t.Setenv("MACKER_MOUNT_NULLFS", mountHelper)
	t.Setenv("MACKER_UMOUNT", "umount")
	t.Setenv("MACKER_TEST_ALLOW_NULLFS", "1")
	rootfs := t.TempDir()
	host := t.TempDir()
	err := installVolume(rootfs, volume{HostPath: host, ContainerPath: "/data", ReadOnly: true})
	if err == nil {
		t.Fatal("expected a failed mount to fail the volume install")
	}
	if !strings.Contains(err.Error(), "read-only") || !strings.Contains(err.Error(), "root or passwordless sudo") {
		t.Fatalf("error = %q, want it to name the read-only mount and the privilege requirement", err)
	}
}

func TestInstallVolumeReadOnlyRejectsFileHostPath(t *testing.T) {
	hostFile := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(hostFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MACKER_MOUNT_NULLFS", "/bin/true")
	t.Setenv("MACKER_UMOUNT", "umount")
	t.Setenv("MACKER_TEST_ALLOW_NULLFS", "1")
	err := installVolume(t.TempDir(), volume{HostPath: hostFile, ContainerPath: "/etc/config", ReadOnly: true})
	if err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("error = %q, want the single-file nullfs limitation", err)
	}
}

func TestReadOnlyVolumeRequiresDarwin(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("nullfs is native on Darwin")
	}
	t.Setenv("MACKER_MOUNT_NULLFS", "/bin/true")
	t.Setenv("MACKER_UMOUNT", "umount")
	err := installVolume(t.TempDir(), volume{HostPath: t.TempDir(), ContainerPath: "/data", ReadOnly: true})
	if err == nil {
		t.Fatal("expected :ro to be rejected on a non-Darwin node")
	}
	if !strings.Contains(err.Error(), "Darwin") {
		t.Fatalf("error = %q, want it to name the platform requirement", err)
	}
	if !strings.Contains(err.Error(), "mount_nullfs") {
		t.Fatalf("error = %q, want it to name the mechanism", err)
	}
}

func TestUnmountReadOnlyVolumesReportsFailure(t *testing.T) {
	umountHelper, _ := fakeVolumeHelper(t, "umount", "echo 'umount: Device busy' >&2; exit 1")
	t.Setenv("MACKER_UMOUNT", umountHelper)
	rootfs := t.TempDir()
	target := filepath.Join(rootfs, "data")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	err := unmountReadOnlyVolumes(rootfs, []volume{{HostPath: t.TempDir(), ContainerPath: "/data", ReadOnly: true}})
	if err == nil || !strings.Contains(err.Error(), "unmount read-only volume") {
		t.Fatalf("error = %q, want a reported unmount failure", err)
	}
}

func TestUnmountReadOnlyVolumesSkipsMissingTargets(t *testing.T) {
	umountHelper, umountLog := fakeVolumeHelper(t, "umount", "exit 0")
	t.Setenv("MACKER_UMOUNT", umountHelper)
	rootfs := t.TempDir()
	if err := unmountReadOnlyVolumes(rootfs, []volume{{HostPath: t.TempDir(), ContainerPath: "/gone", ReadOnly: true}}); err != nil {
		t.Fatal(err)
	}
	if calls := readHelperLog(t, umountLog); calls != nil {
		t.Fatalf("umount calls = %q, want none for a missing mount point", calls)
	}
}

func TestInspectJSONReportsVolumesAndReadOnlyState(t *testing.T) {
	home := t.TempDir()
	containerDir := filepath.Join(home, "containers", "demo")
	if err := os.MkdirAll(containerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	host := t.TempDir()
	created := time.Unix(10, 0).UTC()
	if err := writeContainerMetadata(containerDir, containerMetadata{
		Name:           "demo",
		Image:          "scratch",
		CreatedAt:      created,
		Volumes:        []volume{{HostPath: host, ContainerPath: "/data"}, {HostPath: host, ContainerPath: "/ro", ReadOnly: true}},
		MountedVolumes: []volume{{HostPath: host, ContainerPath: "/ro", ReadOnly: true}},
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MACKER_HOME", home)

	originalStdout := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = writer
	commandErr := commandInspect([]string{"--format", "json", "demo"})
	_ = writer.Close()
	os.Stdout = originalStdout
	output, readErr := io.ReadAll(reader)
	_ = reader.Close()
	if commandErr != nil {
		t.Fatal(commandErr)
	}
	if readErr != nil {
		t.Fatal(readErr)
	}
	var inspection containerInspection
	if err := json.Unmarshal(output, &inspection); err != nil {
		t.Fatalf("inspect output %q: %v", output, err)
	}
	wantVolumes := []volumeInspection{
		{HostPath: host, ContainerPath: "/data"},
		{HostPath: host, ContainerPath: "/ro", ReadOnly: true},
	}
	if !reflect.DeepEqual(inspection.Volumes, wantVolumes) {
		t.Fatalf("inspection volumes = %#v, want %#v", inspection.Volumes, wantVolumes)
	}
	if !reflect.DeepEqual(inspection.MountedVolumes, wantVolumes[1:]) {
		t.Fatalf("inspection mounted volumes = %#v, want %#v", inspection.MountedVolumes, wantVolumes[1:])
	}
	if !strings.Contains(string(output), `"read_only": true`) {
		t.Fatalf("inspect JSON = %s, want the read-only state reported", output)
	}
}

func TestInspectJSONReportsEmptyVolumes(t *testing.T) {
	home := t.TempDir()
	containerDir := filepath.Join(home, "containers", "demo")
	if err := os.MkdirAll(containerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	created := time.Unix(10, 0).UTC()
	if err := writeContainerMetadata(containerDir, containerMetadata{
		Name:      "demo",
		Image:     "scratch",
		CreatedAt: created,
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MACKER_HOME", home)
	originalStdout := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = writer
	commandErr := commandInspect([]string{"--format", "json", "demo"})
	_ = writer.Close()
	os.Stdout = originalStdout
	output, readErr := io.ReadAll(reader)
	_ = reader.Close()
	if commandErr != nil {
		t.Fatal(commandErr)
	}
	if readErr != nil {
		t.Fatal(readErr)
	}
	var inspection containerInspection
	if err := json.Unmarshal(output, &inspection); err != nil {
		t.Fatal(err)
	}
	if len(inspection.Volumes) != 0 || len(inspection.MountedVolumes) != 0 {
		t.Fatalf("inspection volumes = %#v, want empty lists", inspection.Volumes)
	}
}

func TestVolumeMetadataKeepsLegacyShapeReadable(t *testing.T) {
	// Metadata written before volume JSON tags existed used Go field names.
	raw := `{"HostPath":"/old/host","ContainerPath":"/old/ctr"}`
	var mount volume
	if err := json.Unmarshal([]byte(raw), &mount); err != nil {
		t.Fatal(err)
	}
	if mount.hostPath() != "/old/host" || mount.containerPath() != "/old/ctr" {
		t.Fatalf("legacy volume decoded as %#v", mount)
	}
	if got := volumeInspections([]volume{mount}); !reflect.DeepEqual(got, []volumeInspection{{HostPath: "/old/host", ContainerPath: "/old/ctr"}}) {
		t.Fatalf("legacy volume inspection = %#v", got)
	}
}

func TestRunHelpAdvertisesReadOnlyVolumes(t *testing.T) {
	// maclet decides whether to forward `:ro` by probing this help text, so the
	// literal shape is part of the interface between the two tools.
	originalStderr := os.Stderr
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = writer
	helpErr := commandRun([]string{"--help"})
	_ = writer.Close()
	os.Stderr = originalStderr
	output, readErr := io.ReadAll(reader)
	_ = reader.Close()
	if helpErr == nil {
		t.Fatal("expected run --help to report a usage error")
	}
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(output), "HOST:CONTAINER[:ro]") {
		t.Fatalf("run --help output = %s, want HOST:CONTAINER[:ro]", output)
	}
}

func TestUsageAdvertisesReadOnlyVolumes(t *testing.T) {
	originalStderr := os.Stderr
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = writer
	usage()
	_ = writer.Close()
	os.Stderr = originalStderr
	output, readErr := io.ReadAll(reader)
	_ = reader.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(output), "-v HOST:CONTAINER[:ro]") {
		t.Fatalf("usage output = %s, want -v HOST:CONTAINER[:ro]", output)
	}
}

func TestRemoveUnmountsLiveReadOnlyVolumesBeforeDeletingRootfs(t *testing.T) {
	umountHelper, umountLog := fakeVolumeHelper(t, "umount", "exit 0")
	t.Setenv("MACKER_UMOUNT", umountHelper)
	armPassThroughSudo(t)
	home := t.TempDir()
	t.Setenv("MACKER_HOME", home)
	containerDir := filepath.Join(home, "containers", "demo")
	rootfs := filepath.Join(containerDir, "rootfs")
	if err := os.MkdirAll(filepath.Join(rootfs, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	host := t.TempDir()
	created := time.Unix(10, 0).UTC()
	stopped := time.Unix(20, 0).UTC()
	if err := writeContainerMetadata(containerDir, containerMetadata{
		Name:           "demo",
		Image:          "scratch",
		CreatedAt:      created,
		StoppedAt:      &stopped,
		Volumes:        []volume{{HostPath: host, ContainerPath: "/data", ReadOnly: true}},
		MountedVolumes: []volume{{HostPath: host, ContainerPath: "/data", ReadOnly: true}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := commandRM([]string{"demo"}); err != nil {
		t.Fatal(err)
	}
	if calls := readHelperLog(t, umountLog); !reflect.DeepEqual(calls, []string{filepath.Join(rootfs, "data")}) {
		t.Fatalf("umount calls = %q, want the live read-only target", calls)
	}
	if _, err := os.Stat(containerDir); !os.IsNotExist(err) {
		t.Fatalf("container directory still present: %v", err)
	}
}

func TestVolumeInspectionsEmptyList(t *testing.T) {
	if got := volumeInspections(nil); got == nil || len(got) != 0 {
		t.Fatalf("volumeInspections(nil) = %#v, want an empty list so JSON reports []", got)
	}
}

// TestReadOnlyMountResolvesHelperWithoutSbinOnPath is maclet's measured failure
// on icarus-2.local: maclet launches Macker from a service context whose PATH
// does not include /sbin, and a mount helper looked up by name is then missing
// on a node that has it. Absolute candidates must be resolved before $PATH.
func TestReadOnlyMountResolvesHelperWithoutSbinOnPath(t *testing.T) {
	helper, helperLog := fakeVolumeHelper(t, "mount_nullfs", "exit 0")
	originalNullfs := mountNullfsCandidatePaths
	originalMount := mountHelperCandidatePaths
	defer func() {
		mountNullfsCandidatePaths = originalNullfs
		mountHelperCandidatePaths = originalMount
	}()
	// The helper exists at an absolute path only; $PATH cannot see it.
	mountNullfsCandidatePaths = []string{helper}
	mountHelperCandidatePaths = []string{"/nonexistent/mount"}
	armNullfsNode(t)

	rootfs := t.TempDir()
	host := t.TempDir()
	mount := volume{HostPath: host, ContainerPath: "/data", ReadOnly: true}
	if err := installVolume(rootfs, mount); err != nil {
		t.Fatalf("a helper reachable only by absolute path must still be used: %v", err)
	}
	want := []string{"-o", "ro", host, filepath.Join(rootfs, "data")}
	if got := readHelperLog(t, helperLog); !reflect.DeepEqual(got, want) {
		t.Fatalf("mount invocation = %q, want %q", got, want)
	}
}

// TestReadOnlyMountFallsBackToMountWithNullFilesystemType covers a node whose
// userland has no mount_nullfs helper but does have mount(8).
func TestReadOnlyMountFallsBackToMountWithNullFilesystemType(t *testing.T) {
	helper, helperLog := fakeVolumeHelper(t, "mount", "exit 0")
	originalNullfs := mountNullfsCandidatePaths
	originalMount := mountHelperCandidatePaths
	defer func() {
		mountNullfsCandidatePaths = originalNullfs
		mountHelperCandidatePaths = originalMount
	}()
	mountNullfsCandidatePaths = []string{"/nonexistent/mount_nullfs", "/usr/sbin/mount_nullfs"}
	mountHelperCandidatePaths = []string{helper}
	armNullfsNode(t)

	rootfs := t.TempDir()
	host := t.TempDir()
	mount := volume{HostPath: host, ContainerPath: "/data", ReadOnly: true}
	if err := installVolume(rootfs, mount); err != nil {
		t.Fatalf("mount(8) with the null filesystem type must be attempted: %v", err)
	}
	want := []string{"-t", "nullfs", "-o", "ro", host, filepath.Join(rootfs, "data")}
	if got := readHelperLog(t, helperLog); !reflect.DeepEqual(got, want) {
		t.Fatalf("mount invocation = %q, want %q", got, want)
	}
}

// TestReadOnlyMountNamesEveryHelperItTried: when nothing resolves, the error has
// to tell an operator what was searched and what to run on the node, rather than
// asserting that a utility ships with macOS. The searched paths are inside temp
// directories precisely because /sbin/mount exists on a Darwin host: naming real
// system paths would make whether this finds a helper a property of the runner, and
// the shape under test is a search that finds nothing.
func TestReadOnlyMountNamesEveryHelperItTried(t *testing.T) {
	absent := t.TempDir()
	absent2 := t.TempDir()
	originalNullfs := mountNullfsCandidatePaths
	originalMount := mountHelperCandidatePaths
	defer func() {
		mountNullfsCandidatePaths = originalNullfs
		mountHelperCandidatePaths = originalMount
	}()
	mountNullfsCandidatePaths = []string{filepath.Join(absent, "mount_nullfs"), filepath.Join(absent2, "mount_nullfs")}
	mountHelperCandidatePaths = []string{filepath.Join(absent, "mount"), filepath.Join(absent2, "mount")}
	armNullfsNode(t)
	t.Setenv("PATH", "/nonexistent")

	rootfs := t.TempDir()
	err := installVolume(rootfs, volume{HostPath: t.TempDir(), ContainerPath: "/data", ReadOnly: true})
	if err == nil {
		t.Fatal("expected a failure when no mount helper exists")
	}
	message := err.Error()
	for _, want := range []string{
		"no mount helper was found",
		"/sbin/mount_nullfs",
		"LookPath(mount_nullfs)",
		"/sbin/mount",
		"LookPath(mount)",
		"ls -l /sbin/mount_nullfs",
		"sudo /sbin/mount -t nullfs -o ro SOURCE TARGET",
		"MACKER_MOUNT_NULLFS",
	} {
		if !strings.Contains(message, want) {
			t.Fatalf("error = %q, want it to contain %q", message, want)
		}
	}
}

// macMount8MissingHelper is what a BSD mount(8) prints when the filesystem type's
// own helper is not on the node. Recorded verbatim on icarus-2 (macOS 26.6.2,
// go1.26.5 darwin/arm64, uid 501 edwardbeech, no nullfs bundle) running the tests at
// f77d3b3, for both -t nullfs and -t null, exiting 72 (EX_OSERR):
//
//	mount: exec /Library/Filesystems/nullfs.fs/Contents/Resources/mount_nullfs: No such file or directory
const macMount8MissingHelper = "mount: exec /Library/Filesystems/nullfs.fs/Contents/Resources/mount_nullfs: No such file or directory"

// TestReadOnlyMountRecognisesMount8ReportingAMissingHelper covers the second way a
// node runs out of helpers, the one icarus-2 hit at f77d3b3. Macker found mount(8)
// and ran it, so its own "no mount helper was found" sentence is never reached -
// while the kernel was still never asked anything, because mount(8) died trying to
// exec the type's helper. Asserting the OS's words classify as helper_unavailable
// rather than mount_refused is the point: mount_refused tells a node agent this node
// produced a verdict it did not produce.
func TestReadOnlyMountRecognisesMount8ReportingAMissingHelper(t *testing.T) {
	helper, _ := fakeVolumeHelper(t, "mount_nullfs", "echo "+strconv.Quote(macMount8MissingHelper)+" >&2; exit 72")
	mountHelper, _ := fakeVolumeHelper(t, "mount", "echo "+strconv.Quote(macMount8MissingHelper)+" >&2; exit 72")
	originalNullfs := mountNullfsCandidatePaths
	originalMount := mountHelperCandidatePaths
	defer func() {
		mountNullfsCandidatePaths = originalNullfs
		mountHelperCandidatePaths = originalMount
	}()
	mountNullfsCandidatePaths = []string{helper}
	mountHelperCandidatePaths = []string{mountHelper}
	armNullfsNode(t)

	rootfs := t.TempDir()
	host := t.TempDir()
	err := installVolume(rootfs, volume{HostPath: host, ContainerPath: "/data", ReadOnly: true})
	if err == nil {
		t.Fatal("expected a mount of a helper mount(8) cannot exec to fail")
	}
	message := err.Error()
	for _, want := range []string{
		// The node's own words, so an operator can see what actually happened...
		macMount8MissingHelper,
		mountHelper + " -t nullfs -o ro " + host,
		// ...and Macker's, because probe_status reads this sentence to tell "the
		// kernel refused" from "nothing here could ask the kernel".
		"no mount helper was found",
		helper,
		"LookPath(mount_nullfs)",
		"MACKER_MOUNT_NULLFS",
	} {
		if !strings.Contains(message, want) {
			t.Fatalf("error = %q, want it to contain %q", message, want)
		}
	}
	if strings.Contains(message, "read-only volumes require root or passwordless sudo") {
		t.Fatalf("a node with no helper must not be told its problem is privilege: %q", message)
	}
}

// TestReadOnlyProbeClassifiesHelperAbsenceWithoutDilutingARefusal pins which
// sentence carries the verdict. helper_unavailable comes from the mount path's own
// conclusion, stated only when every attempt failed to reach a filesystem type, so
// a node that got a real kernel answer cannot be talked into "no verdict".
func TestReadOnlyProbeClassifiesHelperAbsenceWithoutDilutingARefusal(t *testing.T) {
	absent := readOnlyProbeRun{
		MountForm:  "/sbin/mount -t nullfs -o ro /tmp/source /tmp/target",
		MountError: "/sbin/mount -t nullfs -o ro /tmp/source /tmp/target: exit status 72 (" + macMount8MissingHelper + "); no mount helper was found: tried /sbin/mount_nullfs, /usr/sbin/mount_nullfs",
	}
	if got := absent.classify(); got != "helper_unavailable" {
		t.Fatalf("classify() = %q, want helper_unavailable: mount(8) never reached a filesystem type, so this node has no kernel verdict to report", got)
	}
	// The OS prose on its own is not a helper-absence claim. It reaches here only via
	// a path that did not conclude one, and reading it as one would let a refusal be
	// reported as "no verdict".
	raw := readOnlyProbeRun{MountError: "/sbin/mount -t nullfs -o ro /tmp/source /tmp/target: exit status 72 (" + macMount8MissingHelper + ")"}
	if got := raw.classify(); got != "mount_refused" {
		t.Fatalf("classify() = %q, want mount_refused: only the mount path may declare every attempt a missing helper", got)
	}
	refused := readOnlyProbeRun{MountError: "/sbin/mount -t nullfs: null file system not supported"}
	if got := refused.classify(); got != "mount_refused" {
		t.Fatalf("classify() = %q, want mount_refused: that is the kernel answering", got)
	}
}

// TestReadOnlyMountKeepsAKernelRefusalWhenAHelperIsAlsoMissing is the other half of
// allFailuresReportMissingHelper: on a node where one attempt cannot exec the helper
// and another reaches a kernel that says no, the kernel's answer is the finding, and
// the helper-absence sentence must not be appended to bury it.
func TestReadOnlyMountKeepsAKernelRefusalWhenAHelperIsAlsoMissing(t *testing.T) {
	helper, _ := fakeVolumeHelper(t, "mount_nullfs", "echo "+strconv.Quote(macMount8MissingHelper)+" >&2; exit 72")
	mountHelper, _ := fakeVolumeHelper(t, "mount", "echo 'mount: null file system not supported' >&2; exit 1")
	originalNullfs := mountNullfsCandidatePaths
	originalMount := mountHelperCandidatePaths
	defer func() {
		mountNullfsCandidatePaths = originalNullfs
		mountHelperCandidatePaths = originalMount
	}()
	mountNullfsCandidatePaths = []string{helper}
	mountHelperCandidatePaths = []string{mountHelper}
	armNullfsNode(t)

	rootfs := t.TempDir()
	host := t.TempDir()
	err := installVolume(rootfs, volume{HostPath: host, ContainerPath: "/data", ReadOnly: true})
	if err == nil {
		t.Fatal("expected a kernel refusal to fail the volume")
	}
	message := err.Error()
	if !strings.Contains(message, "null file system not supported") {
		t.Fatalf("error = %q, want the kernel's own refusal in it", message)
	}
	if strings.Contains(message, "no mount helper was found") {
		t.Fatalf("error = %q, want no helper-absence claim when a kernel answered something: that verdict would be read as 'no verdict'", message)
	}
}

// TestReadOnlyMountReportsEveryAttemptItMade turns a failed mount into the list
// of commands the node actually rejected, which is what separates a missing
// helper from a missing sudo rule from a kernel without nullfs.
func TestReadOnlyMountReportsEveryAttemptItMade(t *testing.T) {
	helper, _ := fakeVolumeHelper(t, "mount_nullfs", "echo 'mount: null file system not supported' >&2; exit 1")
	mountHelper, _ := fakeVolumeHelper(t, "mount", "echo 'mount: unknown file system type null' >&2; exit 1")
	originalNullfs := mountNullfsCandidatePaths
	originalMount := mountHelperCandidatePaths
	defer func() {
		mountNullfsCandidatePaths = originalNullfs
		mountHelperCandidatePaths = originalMount
	}()
	mountNullfsCandidatePaths = []string{helper}
	mountHelperCandidatePaths = []string{mountHelper}
	armNullfsNode(t)

	rootfs := t.TempDir()
	host := t.TempDir()
	target := filepath.Join(rootfs, "data")
	err := installVolume(rootfs, volume{HostPath: host, ContainerPath: "/data", ReadOnly: true})
	if err == nil {
		t.Fatal("expected every failed mount attempt to fail the volume install")
	}
	message := err.Error()
	for _, want := range []string{
		helper + " -o ro " + host + " " + target,
		helper + " " + host + " " + target + " -o ro",
		mountHelper + " -t nullfs -o ro " + host + " " + target,
		mountHelper + " -t null -o ro " + host + " " + target,
		"null file system not supported",
		"root or passwordless sudo",
	} {
		if !strings.Contains(message, want) {
			t.Fatalf("error = %q, want it to contain %q", message, want)
		}
	}
}

func TestUmountBinaryResolvesAbsolutePathWithoutPathHelp(t *testing.T) {
	helper, _ := fakeVolumeHelper(t, "umount", "exit 0")
	original := umountCandidatePaths
	defer func() { umountCandidatePaths = original }()
	umountCandidatePaths = []string{"/nonexistent/umount", helper}
	t.Setenv("PATH", "/nonexistent")
	if got := umountBinary(); got != helper {
		t.Fatalf("umount binary = %q, want the absolute candidate %q", got, helper)
	}
	t.Setenv("MACKER_UMOUNT", "/custom/umount")
	if got := umountBinary(); got != "/custom/umount" {
		t.Fatalf("umount binary = %q, want the configured override", got)
	}
}

// TestNullfsMountAttemptsAskForTheRegisteredTypeNameFirst records that the order is
// not cosmetic. mount(2) run as root on macOS 26.6.2 draws the same errno for the type
// null that it draws for a made-up name, while the type nullfs reaches a mount entry
// point that answers EPERM. Asking mount(8) for null first would make a node that does
// have a bundle look unsupported for the wrong reason.
func TestNullfsMountAttemptsAskForTheRegisteredTypeNameFirst(t *testing.T) {
	helper, _ := fakeVolumeHelper(t, "mount", "exit 0")
	originalNullfs := mountNullfsCandidatePaths
	originalMount := mountHelperCandidatePaths
	defer func() {
		mountNullfsCandidatePaths = originalNullfs
		mountHelperCandidatePaths = originalMount
	}()
	mountNullfsCandidatePaths = []string{"/nonexistent/mount_nullfs"}
	mountHelperCandidatePaths = []string{helper}
	t.Setenv("PATH", "/nonexistent")
	t.Setenv("MACKER_MOUNT_NULLFS", "")

	attempts, err := nullfsMountAttempts("/host", "/target")
	if err != nil {
		t.Fatalf("mount attempts: %v", err)
	}
	var types []string
	for _, attempt := range attempts {
		types = append(types, attempt.Binary+" "+strings.Join(attempt.Args, " "))
	}
	if len(types) != 4 {
		t.Fatalf("attempts = %q, want the nullfs and null type names in both option placements", types)
	}
	if !strings.Contains(types[0], "-t nullfs -o ro /host /target") {
		t.Fatalf("first attempt = %q, want the type name this kernel registers", types[0])
	}
	if !strings.Contains(types[2], "-t null -o ro /host /target") {
		t.Fatalf("attempts = %q, want the older type name tried after it", types)
	}
	if got := nullfsBundleSearchText(); got != "nullfs.fs or null.fs" {
		t.Fatalf("bundle search text = %q, want the bundle names mount(8) looks for, in the order it looks for them", got)
	}
}
