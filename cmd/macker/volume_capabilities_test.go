// Tests for the read-only volume capability report. They ask the Darwin question
// on a Linux CI node by passing the host OS, and they never mount anything.
package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func useNullfsBundle(t *testing.T, exists bool) {
	t.Helper()
	original := nullfsBundlePaths
	t.Cleanup(func() { nullfsBundlePaths = original })
	if exists {
		bundle := filepath.Join(t.TempDir(), "nullfs.fs")
		if err := os.MkdirAll(bundle, 0o755); err != nil {
			t.Fatalf("create the stand-in null filesystem bundle: %v", err)
		}
		nullfsBundlePaths = []string{bundle}
		return
	}
	nullfsBundlePaths = []string{
		filepath.Join(t.TempDir(), "nullfs.fs"),
		filepath.Join(t.TempDir(), "null.fs"),
	}
}

func restrictMountSearch(t *testing.T, nullfsHelpers, mountHelpers []string) {
	t.Helper()
	originalNullfs := mountNullfsCandidatePaths
	originalMount := mountHelperCandidatePaths
	t.Cleanup(func() {
		mountNullfsCandidatePaths = originalNullfs
		mountHelperCandidatePaths = originalMount
	})
	mountNullfsCandidatePaths = nullfsHelpers
	mountHelperCandidatePaths = mountHelpers
	t.Setenv("PATH", "/nonexistent")
}

// TestResolvedHelperNamingGenericMountIsNotAMountRoute pins the reading maclet had
// to guard against when it consumed this field. On a macOS node with no nullfs
// bundle the nullfs helpers resolve to nothing and generic mount(8) resolves, so
// mount(8) sits first: a non-empty resolved_helper on exactly the node where a
// read-only nullfs mount cannot be made. A caller that read it as "a mount route
// exists" would outvote the kernel that answers EPERM at the nullfs entry point, so
// the pairing of a resolved helper with a refusal is the assertion, and the only
// claim that a read-only mount works here remains probe_status == "enforced".
func TestResolvedHelperNamingGenericMountIsNotAMountRoute(t *testing.T) {
	t.Setenv("MACKER_MOUNT_NULLFS", "")
	genericMount, _ := fakeVolumeHelper(t, "mount", "exit 72")
	absent := t.TempDir()
	restrictMountSearch(t,
		[]string{filepath.Join(absent, "mount_nullfs"), filepath.Join(absent, "mount_null")},
		[]string{genericMount})

	report := volumeCapabilities("darwin", "arm64")

	if report.ResolvedHelper != genericMount {
		t.Fatalf("resolved_helper = %q, want the generic mount(8) at %q: this is the shape where it resolves to something and still cannot mount", report.ResolvedHelper, genericMount)
	}
	if report.ReadOnlySupported {
		t.Errorf("a node whose only helper is generic mount(8) reported read_only_supported true, which is the outvoting maclet defended against")
	}
	if report.ProbeStatus != "not_requested" {
		t.Errorf("probe_status = %q, want not_requested: nothing has proved a read-only mount here", report.ProbeStatus)
	}
	for _, helper := range report.Helpers {
		if strings.Contains(filepath.Base(helper), "mount_null") {
			t.Errorf("helpers = %q, want no nullfs helper on this shape: %q is not one, and a caller narrowing on mount_null* must find nothing here", report.Helpers, helper)
		}
	}
}

// TestReadOnlyMountBlockageStaysShortAndMakesNoPromise states the contract maclet
// asked for: maclet copies this text into a Pod's status, so `kubectl describe pod`
// shows it, and a remedy that cannot work on this OS must not appear in it.
func TestReadOnlyMountBlockageStaysShortAndMakesNoPromise(t *testing.T) {
	useNullfsBundle(t, false)
	t.Setenv("MACKER_MOUNT_NULLFS", "")
	blockage := readOnlyMountBlockage("darwin")
	for _, want := range []string{
		"no null filesystem bundle",
		// Both bundle names mount(8) would look for, by name, so a reader can ls them.
		"nullfs.fs or null.fs",
		"no mount_nullfs helper exists",
		"EPERM for the type nullfs",
		"Run this workload without :ro",
	} {
		if !strings.Contains(blockage, want) {
			t.Fatalf("blockage = %q, want it to contain %q", blockage, want)
		}
	}
	for _, forbidden := range []string{
		// The unreachable override route and the entitlement discussion belong in
		// guidance, not in a Pod status a user reads.
		"MACKER_MOUNT_NULLFS",
		"com.apple.private.nullfs_allow",
		"macker volumes --probe",
	} {
		if strings.Contains(blockage, forbidden) {
			t.Fatalf("blockage = %q, want it to stay out of %q", blockage, forbidden)
		}
	}
	if length := len([]rune(blockage)); length > 450 {
		t.Fatalf("blockage is %d characters, want under 450 because a node agent puts it in a Pod status: %q", length, blockage)
	}

	useNullfsBundle(t, true)
	if got := readOnlyMountBlockage("darwin"); got != "" {
		t.Fatalf("blockage = %q, want no blockage when the null filesystem bundle exists", got)
	}

	// An explicit helper is exempt: it can call mount(2) without mount(8)'s bundle.
	useNullfsBundle(t, false)
	t.Setenv("MACKER_MOUNT_NULLFS", "/opt/local/bin/mount_null_probe")
	if got := readOnlyMountBlockage("darwin"); got != "" {
		t.Fatalf("blockage = %q, want an explicit helper override to be trusted to attempt the mount", got)
	}
}

// TestReadOnlyMountGuidanceCarriesTheOperatorChecklist keeps the long diagnosis
// available where a node operator will actually read it: `macker volumes`.
func TestReadOnlyMountGuidanceCarriesTheOperatorChecklist(t *testing.T) {
	useNullfsBundle(t, false)
	t.Setenv("MACKER_MOUNT_NULLFS", "")
	guidance := readOnlyMountGuidance("darwin")
	for _, want := range []string{
		// Three entries below are not prose preferences. home-ops greps the installed
		// binary's guidance for exactly these strings as a post-install acceptance check on
		// icarus-2 - "errno 19 is ENODEV on both Darwin and Linux", "EPROGMISMATCH (75,
		// which Linux numbers as EOVERFLOW) for nfs", and "the type name bindfs is not
		// registered at all" - and that list is recorded in macgrubernetes f02a460, which
		// pins build-41. Reword, requote or reflow any of the three and an install check
		// that used to pass silently stops passing, so they change only together with
		// home-ops and never inside an unrelated refactor.
		// Named exactly so a reader can check it against xnu's
		// bsd/miscfs/nullfs/null_vfsops.c.
		"com.apple.private.nullfs_allow",
		"no fallback for root",
		"registered under the type name nullfs, not null",
		"EPERM for nullfs",
		// Named as a constant, not a bare number, because 75 is EPROGMISMATCH on
		// Darwin and EOVERFLOW on Linux; a reader who compares integers across the two
		// OSes gets a different meaning.
		"EPROGMISMATCH (75, which Linux numbers as EOVERFLOW) for nfs",
		// The two traps that produced the wrong conclusion the first time this was
		// measured on this node. The first one names the errno correctly because an
		// earlier revision of this text called 19 ENOTSUP on Darwin, which is false:
		// xnu's errno.h has ENODEV 19 and ENOTSUP 45.
		"errno 19 is ENODEV on both Darwin and Linux",
		"ENOTSUP 45",
		"null is Linux's name for this filesystem while nullfs is Darwin's",
		"`sysctl vfs.generic` is not the registry",
		"MACKER_MOUNT_NULLFS",
		// bindfs is named because an operator told "no nullfs helper exists" reaches for the
		// other bind-mount VFS. home-ops measured it on icarus-2 with maclet's name probe and
		// the answer was the other branch: the type name bindfs draws ENODEV (19) in all three
		// mount-data shapes, identically to a made-up name, so this kernel registers no bindfs
		// even though Apple's source for the same generation carries the code and gates its
		// mount entry point behind com.apple.private.bindfs-allow. Both halves are pinned so
		// the text keeps the distinction a lone source reading collapsed.
		"com.apple.private.bindfs-allow",
		"the type name bindfs is not registered at all",
		"reading that file alone cannot tell you the shipping kernel does not expose the name",
		// A "bad spec" claim has to name the data shape it drew: apfs answers EFAULT for a
		// plain string or a nil spec and EINVAL once a conf and a target path are passed.
		"EFAULT (14) against apfs",
		"name the data shape it used",
		"macker volumes --probe",
		"ls -l /sbin/mount_nullfs",
		"/Library/Filesystems/nullfs.fs",
		"/sbin/mount -t nullfs -o ro SOURCE TARGET",
	} {
		if !strings.Contains(guidance, want) {
			t.Fatalf("guidance = %q, want it to contain %q", guidance, want)
		}
	}

	if got := readOnlyMountGuidance("linux"); !strings.Contains(got, "Darwin") || !strings.Contains(got, "MACKER_MOUNT_NULLFS") {
		t.Fatalf("guidance = %q, want it to name the platform requirement and the override route", got)
	}

	useNullfsBundle(t, true)
	if got := readOnlyMountGuidance("darwin"); !strings.Contains(got, "exists on this node") || !strings.Contains(got, "macker volumes --probe") {
		t.Fatalf("guidance = %q, want a node that has the bundle to get the confirmation commands rather than the macOS 26 story", got)
	}

	// The report carries both, so a caller can put one in a Pod status and log the
	// other on the node.
	report := volumeCapabilities("darwin", "arm64")
	if report.Guidance == "" || report.Reason == "" {
		t.Fatalf("report = %+v, want both a short reason and operator guidance", report)
	}
	text := renderVolumeCapabilities(report)
	if !strings.Contains(text, "guidance: "+report.Guidance) {
		t.Fatalf("rendered report = %q, want the guidance line", text)
	}
}

func TestReadOnlyMountBlockageRejectsOtherOperatingSystems(t *testing.T) {
	t.Setenv("MACKER_MOUNT_NULLFS", "")
	// This asks about linux from whatever host runs the suite, which is the point:
	// the answer comes from the argument, so the test states the same expectation on
	// a Linux runner and on the Darwin bundle agent. It used to consult the running
	// host's OS, and a Darwin agent then reported no blockage for linux.
	blockage := readOnlyMountBlockage("linux")
	if !strings.Contains(blockage, "Darwin") || !strings.Contains(blockage, "mount_nullfs") {
		t.Fatalf("blockage = %q, want it to name the platform requirement and the mechanism", blockage)
	}
	if !strings.Contains(blockage, "rather than pretending") {
		t.Fatalf("blockage = %q, want it to say refusal is deliberate", blockage)
	}
}

func TestVolumeCapabilitiesDarwinRefusesWhenTheNullFilesystemIsGone(t *testing.T) {
	useNullfsBundle(t, false)
	restrictMountSearch(t, []string{"/sbin/mount_nullfs", "/usr/sbin/mount_nullfs"}, []string{"/sbin/mount"})
	t.Setenv("MACKER_MOUNT_NULLFS", "")

	report := volumeCapabilities("darwin", "arm64")
	if report.ReadOnlySupported {
		t.Fatalf("report = %+v, want read-only refused when the null filesystem bundle is missing", report)
	}
	if report.NullfsBundleFound {
		t.Fatalf("report = %+v, want nullfs_bundle_found false", report)
	}
	if report.Mechanism != "none" {
		t.Fatalf("mechanism = %q, want none", report.Mechanism)
	}
	if !strings.Contains(report.Reason, "no null filesystem bundle") {
		t.Fatalf("reason = %q, want it to name the missing null filesystem bundle", report.Reason)
	}
	if report.WritableMechanism == "" {
		t.Fatal("report must still say how writable volumes are handled")
	}
}

func TestRenderedReportQualifiesAHelperThatCannotMountNullOnDarwin(t *testing.T) {
	useNullfsBundle(t, false)
	helper, _ := fakeVolumeHelper(t, "mount_nullfs", "exit 0")
	restrictMountSearch(t, []string{helper}, []string{"/nonexistent/mount"})
	t.Setenv("MACKER_MOUNT_NULLFS", "")

	// A Darwin node with no null filesystem bundle still has /sbin/mount, so the
	// helper line has to say what the helper cannot do on this OS.
	text := renderVolumeCapabilities(volumeCapabilities("darwin", "arm64"))
	for _, want := range []string{
		"mount helpers resolved: " + helper + " (found, but mount(8) needs ",
		"to mount the null type, so a found helper proves nothing here)",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("rendered report = %q, want it to contain %q", text, want)
		}
	}

	useNullfsBundle(t, true)
	qualified := renderVolumeCapabilities(volumeCapabilities("darwin", "arm64"))
	if strings.Contains(qualified, "proves nothing here") {
		t.Fatalf("rendered report = %q, want no warning when the null filesystem bundle exists", qualified)
	}
}

func TestVolumeCapabilitiesDarwinReportsSupportedWithHelperAndBundle(t *testing.T) {
	useNullfsBundle(t, true)
	helper, _ := fakeVolumeHelper(t, "mount_nullfs", "exit 0")
	restrictMountSearch(t, []string{helper}, []string{"/nonexistent/mount"})
	t.Setenv("MACKER_MOUNT_NULLFS", "")

	report := volumeCapabilities("darwin", "arm64")
	if !report.ReadOnlySupported {
		t.Fatalf("report = %+v, want read-only supported", report)
	}
	if !strings.Contains(report.Mechanism, "nullfs") {
		t.Fatalf("mechanism = %q, want the nullfs mount", report.Mechanism)
	}
	if len(report.MountForms) == 0 {
		t.Fatal("report must name the mount commands it would run")
	}
	want := helper + " -o ro HOST CONTAINER"
	if report.MountForms[0] != want {
		t.Fatalf("first mount form = %q, want %q", report.MountForms[0], want)
	}
	if !strings.Contains(report.Reason, "sudo") {
		t.Fatalf("reason = %q, want it to state the privilege requirement", report.Reason)
	}
}

func TestVolumeCapabilitiesLinuxRefuses(t *testing.T) {
	t.Setenv("MACKER_MOUNT_NULLFS", "")
	// No MACKER_TEST_ALLOW_NULLFS here, so the report answers for linux on its own
	// terms. A Darwin runner used to make it claim ReadOnlySupported true, because the
	// non-Darwin branch asked the running kernel instead of the named OS.
	report := volumeCapabilities("linux", "amd64")
	if report.ReadOnlySupported {
		t.Fatalf("report = %+v, want a Linux node to refuse :ro", report)
	}
	if !strings.Contains(report.Reason, "Darwin") {
		t.Fatalf("reason = %q, want it to name the platform requirement", report.Reason)
	}
	if len(report.Helpers) != 0 {
		t.Fatalf("helpers = %q, want no mount helpers consulted on a node that cannot use them", report.Helpers)
	}
}

func TestVolumesCommandReportsMarkerAndJSON(t *testing.T) {
	table := captureStdout(t, func() {
		if err := commandVolumes([]string{}); err != nil {
			t.Errorf("volumes: %v", err)
		}
	})
	firstLine := strings.Split(strings.TrimSpace(table), "\n")[0]
	if firstLine != "read-only volumes: supported" && firstLine != "read-only volumes: refused" {
		t.Fatalf("first line = %q, want a stable supported or refused marker", firstLine)
	}
	if !strings.Contains(table, "overrides: MACKER_MOUNT_NULLFS") {
		t.Fatalf("output = %q, want the override variables named", table)
	}

	encoded := captureStdout(t, func() {
		if err := commandVolumes([]string{"--format", "json"}); err != nil {
			t.Errorf("volumes --format json: %v", err)
		}
	})
	var report volumeCapabilityReport
	if err := json.Unmarshal([]byte(encoded), &report); err != nil {
		t.Fatalf("json output is not a volumeCapabilityReport: %v (%q)", err, encoded)
	}
	if report.HostOS != runtime.GOOS || report.HostArch != runtime.GOARCH {
		t.Fatalf("report host = %s/%s, want %s/%s", report.HostOS, report.HostArch, runtime.GOOS, runtime.GOARCH)
	}
	if report.ReadOnlySupported != volumeCapabilities(runtime.GOOS, runtime.GOARCH).ReadOnlySupported {
		t.Fatal("json output must agree with the table output")
	}

	if err := commandVolumes([]string{"/tmp"}); err == nil {
		t.Fatal("expected volumes to reject arguments; it reports this node, not a path")
	}
	if err := commandVolumes([]string{"--format", "yaml"}); err == nil {
		t.Fatal("expected an unknown format to be rejected")
	}
}

// TestUsageAdvertisesVolumesCommand keeps the diagnostic discoverable, the same
// way the platforms command is: a node agent must be able to find the probe.
func TestUsageAdvertisesVolumesCommand(t *testing.T) {
	originalStderr := os.Stderr
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = writer
	usage()
	_ = writer.Close()
	os.Stderr = originalStderr
	data, readErr := io.ReadAll(reader)
	_ = reader.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(data), "macker volumes") {
		t.Fatalf("usage must list the volumes capability command, got %q", string(data))
	}
}

func TestNullfsBlockageStaysAbsentWhenMountPlumbingIsTestedOnLinux(t *testing.T) {
	t.Setenv("MACKER_TEST_ALLOW_NULLFS", "1")
	t.Setenv("MACKER_MOUNT_NULLFS", "/bin/true")
	if got := readOnlyMountBlockage("linux"); got != "" {
		t.Fatalf("blockage = %q, want the documented test seam to allow mount plumbing tests", got)
	}
}

// useReadOnlyProbeSeam replaces the mount the probe would perform so a test can
// say what the kernel answered without asking a kernel to mount anything.
func useReadOnlyProbeSeam(t *testing.T, run readOnlyProbeRun) {
	t.Helper()
	original := readOnlyProbeRunner
	t.Cleanup(func() { readOnlyProbeRunner = original })
	readOnlyProbeRunner = func() readOnlyProbeRun { return run }
}

func TestReadOnlyProbeRunClassifiesEveryFailureMode(t *testing.T) {
	cases := []struct {
		name       string
		run        readOnlyProbeRun
		wantStatus string
	}{
		{"enforced", readOnlyProbeRun{MountPoint: "/tmp/mnt", WriteError: "read-only file system"}, "enforced"},
		{"kernel refused the mount", readOnlyProbeRun{MountPoint: "/tmp/mnt", MountError: "/sbin/mount -t null -o ro src dst: exit status 72"}, "mount_refused"},
		{"no helper exists", readOnlyProbeRun{MountError: "no mount helper was found: tried /sbin/mount_nullfs, /sbin/mount"}, "helper_unavailable"},
		{"nobody was allowed to try", readOnlyProbeRun{MountError: "mount src dst read-only: root or passwordless sudo is required"}, "mount_not_attempted_privilege"},
		{"sudo wants a password", readOnlyProbeRun{MountError: "exit status 1: sudo: a password is required"}, "mount_not_attempted_privilege"},
		// The other way sudo fails without a terminal. Both directions of this split are
		// load-bearing for a node agent that treats a privilege problem as "no verdict".
		{"sudo cannot read a password here", readOnlyProbeRun{MountError: "exit status 1: sudo: a terminal is required to read the password; either the media of your current directory is not a terminal, or a password is required"}, "mount_not_attempted_privilege"},
		// And the opposite direction: a helper that reached the kernel and drew EPERM is
		// a kernel verdict, never an excuse to report "nobody was allowed to try".
		{"kernel refused with EPERM after a real attempt", readOnlyProbeRun{MountPoint: "/tmp/mnt", MountError: "/sbin/mount_nullfs -o ro src dst: mount: nullfs: Operation not permitted"}, "mount_refused"},
		{"mount accepted a write", readOnlyProbeRun{MountPoint: "/tmp/mnt"}, "write_accepted"},
		{"mount could not be released", readOnlyProbeRun{MountPoint: "/tmp/mnt", WriteError: "read-only file system", UnmountError: "umount: /tmp/mnt: Resource busy"}, "unmount_failed"},
	}
	for _, tc := range cases {
		status := tc.run.classify()
		if status != tc.wantStatus {
			t.Errorf("%s: classify() = %q, want %q", tc.name, status, tc.wantStatus)
		}
		if enforced := tc.run.enforced(); enforced != (tc.wantStatus == "enforced") {
			t.Errorf("%s: enforced() = %t, want it to agree with the status %q", tc.name, enforced, tc.wantStatus)
		}
	}
}

func TestReadOnlyProbeRunVerdictAndReason(t *testing.T) {
	mountForm := "/sbin/mount_nullfs -o ro /tmp/src /tmp/mnt"

	supported := readOnlyProbeRun{
		MountForm:  mountForm,
		MountPoint: "/tmp/mnt",
		WriteError: "read-only file system",
	}
	if !supported.enforced() {
		t.Fatalf("probe = %+v, want enforced when the mount was accepted, the write was refused and the unmount succeeded", supported)
	}
	if !strings.Contains(supported.reason(), "enforced read-only") || !strings.Contains(supported.reason(), mountForm) {
		t.Fatalf("reason = %q, want it to name the mount form that enforced read-only", supported.reason())
	}

	mountRefused := readOnlyProbeRun{
		MountForm:  mountForm,
		MountPoint: "/tmp/mnt",
		MountError: "/sbin/mount -t null -o ro /tmp/src /tmp/mnt: exit status 72",
	}
	if mountRefused.enforced() {
		t.Fatalf("probe = %+v, want not enforced when the mount was refused", mountRefused)
	}
	if !strings.Contains(mountRefused.reason(), "probe mount was refused") || !strings.Contains(mountRefused.reason(), "exit status 72") {
		t.Fatalf("reason = %q, want it to carry the mount failure verbatim", mountRefused.reason())
	}

	writeAccepted := readOnlyProbeRun{MountForm: mountForm, MountPoint: "/tmp/mnt"}
	if writeAccepted.enforced() {
		t.Fatalf("probe = %+v, want a mount that accepts a write inside it to count as refusal", writeAccepted)
	}
	if !strings.Contains(writeAccepted.reason(), "was accepted") {
		t.Fatalf("reason = %q, want it to say the write was accepted", writeAccepted.reason())
	}

	unmountFailed := readOnlyProbeRun{
		MountForm:    mountForm,
		MountPoint:   "/tmp/mnt",
		WriteError:   "read-only file system",
		UnmountError: "umount: /tmp/mnt: Resource busy",
	}
	if unmountFailed.enforced() {
		t.Fatalf("probe = %+v, want a mount that could not be released to count as refusal", unmountFailed)
	}
	for _, want := range []string{"sudo", "/tmp/mnt", "Resource busy"} {
		if !strings.Contains(unmountFailed.reason(), want) {
			t.Fatalf("reason = %q, want it to contain %q so a human can release the mount", unmountFailed.reason(), want)
		}
	}
}

func TestProbeWriteRefusedReportsWhatAWritableDirectoryDoes(t *testing.T) {
	dir := t.TempDir()
	if got := probeWriteRefused(dir); got != "" {
		t.Fatalf("probeWriteRefused = %q, want an empty string when the write was accepted", got)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("directory = %v, want the probe file removed after a write that was accepted (err %v)", entries, err)
	}
}

func TestVolumeCapabilitiesWithProbeReportsWhatTheKernelAnswered(t *testing.T) {
	useNullfsBundle(t, true)
	t.Setenv("MACKER_MOUNT_NULLFS", "")

	useReadOnlyProbeSeam(t, readOnlyProbeRun{
		MountForm:  "/sbin/mount_nullfs -o ro src mnt",
		MountPoint: "/tmp/mnt",
		WriteError: "read-only file system",
	})
	report := volumeCapabilitiesWithProbe("darwin", "arm64")
	if !report.Probed || report.Probe == nil {
		t.Fatalf("report = %+v, want the probe record present", report)
	}
	if !report.ReadOnlySupported {
		t.Fatalf("report = %+v, want supported when the kernel mounted read-only and refused the write", report)
	}
	if !strings.Contains(report.Mechanism, "proven on this node") {
		t.Fatalf("mechanism = %q, want it to say the verdict was proven by a mount", report.Mechanism)
	}
	if report.ProbeStatus != "enforced" || report.Probe == nil || report.Probe.Status != "enforced" {
		t.Fatalf("report = %+v, want probe_status enforced in the report and the probe record", report)
	}

	// A helper that exists is not a kernel that mounts: the same node reports
	// refused once the probe says the mount was accepted but a write got through.
	useReadOnlyProbeSeam(t, readOnlyProbeRun{MountForm: "helper -o ro src mnt", MountPoint: "/tmp/mnt"})
	refused := volumeCapabilitiesWithProbe("darwin", "arm64")
	if refused.ReadOnlySupported {
		t.Fatalf("report = %+v, want refused when a write inside the mount was accepted", refused)
	}
	if refused.Mechanism != "none" {
		t.Fatalf("mechanism = %q, want none once the probe contradicts the helper", refused.Mechanism)
	}

	// On a macOS with no null filesystem the probe is not attempted: the OS fact
	// is enough, and no mount command is run.
	useNullfsBundle(t, false)
	useReadOnlyProbeSeam(t, readOnlyProbeRun{MountForm: "should not run"})
	blocked := volumeCapabilitiesWithProbe("darwin", "arm64")
	if blocked.Probe != nil {
		t.Fatalf("report = %+v, want no probe record when the OS blocks the mount", blocked)
	}
	if !strings.Contains(blocked.Reason, "probe not attempted") || !strings.Contains(blocked.Reason, "no null filesystem bundle") {
		t.Fatalf("reason = %q, want it to say the probe was skipped and why", blocked.Reason)
	}
	if blocked.ProbeStatus != "not_attempted_os" {
		t.Fatalf("probe_status = %q, want not_attempted_os so a gate can tell an OS blockage from a kernel refusal", blocked.ProbeStatus)
	}

	// A node whose user cannot mount anything must not be read as a node whose
	// kernel refused the mount.
	useNullfsBundle(t, true)
	useReadOnlyProbeSeam(t, readOnlyProbeRun{MountError: "mount src dst read-only: root or passwordless sudo is required"})
	unprivileged := volumeCapabilitiesWithProbe("darwin", "arm64")
	if unprivileged.ProbeStatus != "mount_not_attempted_privilege" {
		t.Fatalf("probe_status = %q, want the privilege failure classified apart from a kernel refusal (report %+v)", unprivileged.ProbeStatus, unprivileged)
	}
	if unprivileged.ReadOnlySupported {
		t.Fatalf("report = %+v, want an unprivileged probe to report refused", unprivileged)
	}
}

func TestVolumesCommandProbeFlagReportsTheProbeRecord(t *testing.T) {
	useNullfsBundle(t, true)
	t.Setenv("MACKER_MOUNT_NULLFS", "")
	// The command path asks about the host it is running on, so a Linux CI node
	// needs the documented seam to be allowed to reach the mount plumbing at all.
	t.Setenv("MACKER_TEST_ALLOW_NULLFS", "1")
	useReadOnlyProbeSeam(t, readOnlyProbeRun{
		MountForm:  "/sbin/mount_nullfs -o ro src mnt",
		MountPoint: "/tmp/mnt",
		WriteError: "read-only file system",
	})

	encoded := captureStdout(t, func() {
		if err := commandVolumes([]string{"--probe", "--format", "json"}); err != nil {
			t.Errorf("volumes --probe --format json: %v", err)
		}
	})
	var report volumeCapabilityReport
	if err := json.Unmarshal([]byte(encoded), &report); err != nil {
		t.Fatalf("json output is not a volumeCapabilityReport: %v (%q)", err, encoded)
	}
	if !report.Probed || report.Probe == nil || report.Probe.WriteError == "" {
		t.Fatalf("report = %+v, want the probe record in the json output", report)
	}
	if report.ProbeStatus != "enforced" {
		t.Fatalf("probe_status = %q, want enforced", report.ProbeStatus)
	}
	if !strings.Contains(encoded, `"probe_status": "enforced"`) || !strings.Contains(encoded, `"status": "enforced"`) {
		t.Fatalf("json output = %q, want probe_status and the probe record's status visible to a machine", encoded)
	}

	table := captureStdout(t, func() {
		if err := commandVolumes([]string{"--probe"}); err != nil {
			t.Errorf("volumes --probe: %v", err)
		}
	})
	for _, want := range []string{
		"read-only volumes: supported",
		"verdict source: probed on this node",
		"probe status: enforced",
		"probe mount: /sbin/mount_nullfs -o ro src mnt",
		"probe write inside the mount: refused with read-only file system",
	} {
		if !strings.Contains(table, want) {
			t.Fatalf("table output = %q, want it to contain %q", table, want)
		}
	}

	// Without --probe the command still answers the question, and says it did not
	// mount anything.
	plain := captureStdout(t, func() {
		if err := commandVolumes([]string{"--format", "json"}); err != nil {
			t.Errorf("volumes --format json: %v", err)
		}
	})
	var unprobed volumeCapabilityReport
	if err := json.Unmarshal([]byte(plain), &unprobed); err != nil {
		t.Fatalf("json output is not a volumeCapabilityReport: %v (%q)", err, plain)
	}
	if unprobed.Probed || unprobed.Probe != nil {
		t.Fatalf("report = %+v, want probed false and no probe record without --probe", unprobed)
	}
	if unprobed.ProbeStatus != "not_requested" {
		t.Fatalf("probe_status = %q, want not_requested when --probe was not passed", unprobed.ProbeStatus)
	}
}

func TestReadOnlyProbeRunnerIsTheRealMountProbe(t *testing.T) {
	if readOnlyProbeRunner == nil {
		t.Fatal("readOnlyProbeRunner must default to the real probe")
	}
}

// useQuickProbeUnmountRetry shortens the probe's release retries so a test that
// exercises them does not sit in backoff, and puts the defaults back afterwards.
func useQuickProbeUnmountRetry(t *testing.T, attempts int) {
	t.Helper()
	previousAttempts, previousDelay := probeUnmountAttempts, probeUnmountRetryDelay
	t.Cleanup(func() {
		probeUnmountAttempts, probeUnmountRetryDelay = previousAttempts, previousDelay
	})
	probeUnmountAttempts = attempts
	probeUnmountRetryDelay = time.Millisecond
}

// fakeUmountScript writes a script that answers as umount would, so a test can drive
// the release path without mounting anything.
func fakeUmountScript(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

// TestReleaseProbeMountDoesNotCallAMountStuckAfterOneBusy answers a macOS detail
// neither side can see from the other's description: a brand new local mount can be
// held by the node's own directory watchers, so one EBUSY must not decide the node's
// capability verdict while leaving a mount live under a temporary directory.
func TestReleaseProbeMountDoesNotCallAMountStuckAfterOneBusy(t *testing.T) {
	useQuickProbeUnmountRetry(t, 3)
	counter := filepath.Join(t.TempDir(), "attempts")
	// Busy for the first two attempts, released on the third.
	// Busy for the first two attempts, released on the third. The script uses only shell
	// builtins because the suite runs it with a PATH that deliberately holds no coreutils:
	// the same PATH that must hide a real mount helper, so an external `cat` would fail
	// and the test would measure the environment instead of the retry.
	script := fakeUmountScript(t, "umount-eventually", "#!/bin/sh\ncount=0\nif [ -f \""+counter+"\" ]; then IFS= read -r count < \""+counter+"\"; fi\ncount=$((count + 1))\necho \"$count\" > \""+counter+"\"\nif [ \"$count\" -lt 3 ]; then\n\tprintf 'umount: %s: Resource busy\\n' \"$1\" >&2\n\texit 1\nfi\nexit 0\n")
	t.Setenv("MACKER_UMOUNT", script)
	// The stand-in umount is named by absolute path; a non-root runner still needs a
	// privilege wrapper to exec it through, or the test measures the host instead.
	armPassThroughSudo(t)
	attempts, failure := releaseProbeMount("/tmp/macker-probe-mnt")
	if failure != "" {
		t.Fatalf("release after %d attempts = %q, want the third attempt to succeed", attempts, failure)
	}
	if attempts != 3 {
		t.Fatalf("release attempts = %d, want 3 so the report can say a transient hold was retried", attempts)
	}
}

func TestReleaseProbeMountReportsTheAttemptsItNeededToLearnAMountIsStuck(t *testing.T) {
	useQuickProbeUnmountRetry(t, 3)
	script := fakeUmountScript(t, "umount-stuck", "#!/bin/sh\nprintf 'umount: %s: Resource busy\\n' \"$1\" >&2\nexit 1\n")
	t.Setenv("MACKER_UMOUNT", script)
	armPassThroughSudo(t)
	attempts, failure := releaseProbeMount("/tmp/macker-probe-mnt")
	if attempts != 3 {
		t.Fatalf("release attempts = %d, want every attempt counted when none worked", attempts)
	}
	if !strings.Contains(failure, "Resource busy") {
		t.Fatalf("release failure = %q, want the last answer the node gave", failure)
	}

	// The verdict and the reason both carry the attempt count, so a node agent sees
	// a mount that was tried for rather than one that was asked once.
	probe := readOnlyProbeRun{
		MountForm: "/sbin/mount -t null -o ro /tmp/s /tmp/t", MountPoint: "/tmp/macker-probe-mnt",
		WriteError: "permission denied", UnmountAttempts: attempts, UnmountError: failure,
	}
	if got := probe.classify(); got != "unmount_failed" {
		t.Fatalf("classify = %q, want unmount_failed", got)
	}
	reason := probe.reason()
	// The reason names the umount the node actually used, which is the override this
	// test installed, not the word umount.
	if !strings.Contains(reason, "after 3 attempts") || !strings.Contains(reason, script+" /tmp/macker-probe-mnt") {
		t.Fatalf("reason = %q, want it to carry the attempt count and the release command using %s", reason, script)
	}
	text := renderVolumeCapabilities(volumeCapabilityReport{
		HostOS: runtime.GOOS, ReadOnlySupported: false,
		ProbeStatus: "unmount_failed", Probed: true, Probe: &probe, Reason: reason,
	})
	if !strings.Contains(text, "probe unmount: "+failure+" (attempted 3 times)") {
		t.Fatalf("rendered report = %q, want the unmount line to carry the attempt count", text)
	}
}

// TestWriteAcceptedProbeStillReportsALiveMount covers the pairing a verdict alone
// hides: a probe mount that accepted writes and then would not come off is a live
// mount on this node, and the reader has to be told how to release it.
func TestWriteAcceptedProbeStillReportsALiveMount(t *testing.T) {
	probe := readOnlyProbeRun{
		MountForm: "/sbin/mount -t null -o ro /tmp/s /tmp/t", MountPoint: "/tmp/macker-probe-mnt",
		UnmountAttempts: 3, UnmountError: "exit status 1: umount: /tmp/macker-probe-mnt: Resource busy",
	}
	if got := probe.classify(); got != "write_accepted" {
		t.Fatalf("classify = %q, want write_accepted: a mount that stayed writable is a refusal whatever the release did", got)
	}
	reason := probe.reason()
	for _, want := range []string{"was accepted", "still live at /tmp/macker-probe-mnt", "after 3 attempts", "umount /tmp/macker-probe-mnt"} {
		if !strings.Contains(reason, want) {
			t.Fatalf("reason = %q, want it to contain %q", reason, want)
		}
	}
	text := renderVolumeCapabilities(volumeCapabilityReport{
		HostOS: runtime.GOOS, ReadOnlySupported: false,
		ProbeStatus: "write_accepted", Probed: true, Probe: &probe, Reason: reason,
	})
	if !strings.Contains(text, "probe unmount: "+probe.UnmountError+" (attempted 3 times)") {
		t.Fatalf("rendered report = %q, want the live mount reported on its own line too", text)
	}
	if !strings.Contains(text, "guidance: ") {
		t.Fatalf("rendered report = %q, want the operator checklist alongside the verdict", text)
	}
}

// TestNullfsBundleTypeNameNamesTheTypeMountEightNeeds pins the pairing measured on
// macOS 26.6.2: the bundle nullfs.fs serves the type name nullfs through
// Contents/Resources/mount_nullfs, and null.fs serves null through mount_null. Asking
// for the other one exits 72 while looking for a helper, which reads like a kernel
// refusal and is not one.
func TestNullfsBundleTypeNameNamesTheTypeMountEightNeeds(t *testing.T) {
	for bundle, want := range map[string]string{
		"/Library/Filesystems/nullfs.fs": "nullfs",
		"/Library/Filesystems/null.fs":   "null",
	} {
		if got := nullfsBundleTypeName(bundle); got != want {
			t.Errorf("nullfsBundleTypeName(%q) = %q, want %q", bundle, got, want)
		}
	}

	original := nullfsBundlePaths
	t.Cleanup(func() { nullfsBundlePaths = original })
	bundle := filepath.Join(t.TempDir(), "null.fs")
	if err := os.MkdirAll(bundle, 0o755); err != nil {
		t.Fatalf("create the null.fs bundle stand-in: %v", err)
	}
	nullfsBundlePaths = []string{bundle}
	t.Setenv("MACKER_MOUNT_NULLFS", "")

	guidance := readOnlyMountGuidance("darwin")
	if !strings.Contains(guidance, "mount -t null -o ro SOURCE TARGET") {
		t.Fatalf("guidance = %q, want a node whose bundle is null.fs to be told to ask mount(8) for the type name null", guidance)
	}
	if strings.Contains(guidance, "mount -t nullfs") {
		t.Fatalf("guidance = %q, want no nullfs mount form on a node whose only bundle is null.fs", guidance)
	}
	if !strings.Contains(guidance, "/sbin/mount_null") {
		t.Fatalf("guidance = %q, want the helper name that bundle ships", guidance)
	}
}

// maclet's node agent used to hold its own list of nullfs helper candidates, which
// is how an OS reading goes stale without anyone noticing: Macker changes the order,
// the agent does not, and the agent then refuses on a node that can mount. The report
// publishes the order instead, so this test pins the published order to the order the
// mount path would really use.
func TestVolumeCapabilitiesPublishesTheHelperResolutionOrderItActuallyUses(t *testing.T) {
	t.Setenv("MACKER_MOUNT_NULLFS", "")

	report := volumeCapabilities("darwin", "arm64")

	if got, want := strings.Join(report.TypeNames, " "), strings.Join(nullfsTypeNames, " "); got != want {
		t.Errorf("nullfs_type_names = %q, want the order mount(8) is asked in: %q", got, want)
	}

	// The order the mount path would really use. A host with no mount helper of any kind
	// has no order to compare against, and publishing an empty resolution is the correct
	// answer there, so that case is asserted rather than failed.
	var reallyUsed []string
	attempts, err := nullfsMountAttempts("HOST", "CONTAINER")
	if err != nil {
		if report.ResolvedHelper != "" || len(report.AttemptBinaries) != 0 {
			t.Errorf("report resolves to %q with binaries %q, want an empty resolution on a node where %v", report.ResolvedHelper, report.AttemptBinaries, err)
		}
	} else {
		for _, attempt := range attempts {
			if len(reallyUsed) > 0 && reallyUsed[len(reallyUsed)-1] == attempt.Binary {
				continue
			}
			reallyUsed = append(reallyUsed, attempt.Binary)
		}
	}
	if got, want := strings.Join(report.AttemptBinaries, " "), strings.Join(reallyUsed, " "); got != want {
		t.Errorf("mount_attempt_binaries = %q, want the binaries Macker would exec in order: %q", got, want)
	}
	if len(report.AttemptBinaries) > 0 && report.ResolvedHelper != report.AttemptBinaries[0] {
		t.Errorf("resolved_helper = %q, want the first entry of mount_attempt_binaries (%q)", report.ResolvedHelper, report.AttemptBinaries[0])
	}

	// The point of publishing this on a refusing node is that a node agent reads the
	// report exactly when the answer is no, so the keys have to survive a refusal.
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal the darwin report: %v", err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &keys); err != nil {
		t.Fatalf("unmarshal the darwin report: %v", err)
	}
	for _, key := range []string{"nullfs_type_names", "mount_attempt_binaries", "resolved_helper", "search_paths"} {
		if _, ok := keys[key]; !ok {
			t.Errorf("a refusing darwin node reports no %q, so a node agent cannot read the resolution out of the answer it is given", key)
		}
	}

	text := renderVolumeCapabilities(report)
	if !strings.Contains(text, "helper resolution order:") {
		t.Fatalf("report text = %q, want the resolution order spelled out for a human reader", text)
	}
	if !report.ReadOnlySupported && !strings.Contains(text, "not what was run") {
		t.Errorf("report text = %q, want a refusal to say the order is what would be consulted rather than a plan being carried out", text)
	}

	// An operator-named helper replaces the candidate order rather than joining it,
	// and a caller has to be able to see that happened.
	const named = "/usr/local/bin/entitled-mount_nullfs"
	t.Setenv("MACKER_MOUNT_NULLFS", named)
	overridden := volumeCapabilities("darwin", "arm64")
	if got, want := strings.Join(overridden.AttemptBinaries, " "), named; got != want {
		t.Errorf("mount_attempt_binaries with MACKER_MOUNT_NULLFS set = %q, want only the named helper %q", got, want)
	}
	if overridden.HelperOverride != named || overridden.ResolvedHelper != named {
		t.Errorf("override fields = %q and %q, want both to name %q", overridden.HelperOverride, overridden.ResolvedHelper, named)
	}
	if !strings.Contains(renderVolumeCapabilities(overridden), "replaces the candidate order") {
		t.Errorf("report text = %q, want it to say the override replaced the candidate order rather than adding to it", renderVolumeCapabilities(overridden))
	}
}
