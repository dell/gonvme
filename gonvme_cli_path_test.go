/*
 *
 * Copyright © 2026 Dell Inc. or its subsidiaries. All Rights Reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *      http://www.apache.org/licenses/LICENSE-2.0
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 */

package gonvme

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dell/csmlog"
	"github.com/stretchr/testify/assert"
)

const (
	modeExecutable    os.FileMode = 0o755
	modeNotExecutable os.FileMode = 0o644
	modeDirectory                 = os.ModeDir | 0o755
	modeSymlink                   = os.ModeSymlink | 0o777
)

// TestMain makes /sbin/nvme resolvable for tests that construct a client with
// NewNVMe but are not concerned with nvme-cli path resolution.
func TestMain(m *testing.M) {
	fs := newFakeFS(map[string]os.FileMode{"/sbin/nvme": modeExecutable})
	statPath = fs.stat
	lstatPath = fs.lstat
	os.Exit(m.Run())
}

type fakeFileInfo struct {
	name string
	mode os.FileMode
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() os.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() interface{}   { return nil }

// fakeFS models lstat (no symlink following) and stat (symlink following)
// results keyed by the full, chroot-prefixed path, and records every call.
type fakeFS struct {
	lstatModes map[string]os.FileMode
	statModes  map[string]os.FileMode
	errs       map[string]error
	calls      []string
}

func newFakeFS(entries map[string]os.FileMode) *fakeFS {
	fs := &fakeFS{lstatModes: map[string]os.FileMode{}, statModes: map[string]os.FileMode{}, errs: map[string]error{}}
	for p, m := range entries {
		fs.lstatModes[p] = m
		fs.statModes[p] = m
	}
	return fs
}

// symlink registers p as a symlink whose target has targetMode.
func (fs *fakeFS) symlink(p string, targetMode os.FileMode) *fakeFS {
	fs.lstatModes[p] = modeSymlink
	fs.statModes[p] = targetMode
	return fs
}

func (fs *fakeFS) lookup(p string, modes map[string]os.FileMode) (os.FileInfo, error) {
	fs.calls = append(fs.calls, p)
	if err, ok := fs.errs[p]; ok {
		return nil, err
	}
	if m, ok := modes[p]; ok {
		return fakeFileInfo{name: p, mode: m}, nil
	}
	return nil, os.ErrNotExist
}

func (fs *fakeFS) stat(p string) (os.FileInfo, error)  { return fs.lookup(p, fs.statModes) }
func (fs *fakeFS) lstat(p string) (os.FileInfo, error) { return fs.lookup(p, fs.lstatModes) }

// installFS replaces the filesystem seams for the duration of the test.
func installFS(t *testing.T, fs *fakeFS) {
	t.Helper()
	origStat, origLstat, origEval := statPath, lstatPath, evalSymlinksPath
	statPath, lstatPath = fs.stat, fs.lstat
	evalSymlinksPath = func(path string) (string, error) {
		return path, nil
	}
	t.Cleanup(func() {
		statPath, lstatPath, evalSymlinksPath = origStat, origLstat, origEval
	})
}

func TestNVMeCLIBinaryPathOptionKey(t *testing.T) {
	assert.Equal(t, "nvmecli_binary_path", NVMeCLIBinaryPath)
}

func TestNewNVMeConfiguredPathSelectedBeforeDefaults(t *testing.T) {
	fs := newFakeFS(map[string]os.FileMode{
		"/opt/nvme-cli/nvme": modeExecutable,
		"/sbin/nvme":         modeExecutable,
	})
	installFS(t, fs)

	nvme := NewNVMe(map[string]string{NVMeCLIBinaryPath: "/opt/nvme-cli/nvme"})

	assert.Equal(t, "/opt/nvme-cli/nvme", nvme.NVMeCommand)
	res := nvme.NVMeCLIResolution()
	assert.Equal(t, "/opt/nvme-cli/nvme", res.ResolvedPath)
	assert.Equal(t, "configured", res.Source)
	assert.NoError(t, res.Err)
	assert.Equal(t, []string{"/opt/nvme-cli/nvme"}, fs.calls, "default paths must not be checked after the configured path succeeds")
	assert.Equal(t, []string{"/opt/nvme-cli/nvme"}, res.PathsChecked)
}

func TestNewNVMeWithoutConfiguredPathUsesDefaultsOnly(t *testing.T) {
	tests := []struct {
		name string
		opts map[string]string
	}{
		{"absent option map", nil},
		{"absent option key", map[string]string{}},
		{"empty configured path", map[string]string{NVMeCLIBinaryPath: ""}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeFS(map[string]os.FileMode{"/usr/sbin/nvme": modeExecutable})
			installFS(t, fs)

			nvme := NewNVMe(tc.opts)

			assert.Equal(t, "/usr/sbin/nvme", nvme.NVMeCommand)
			res := nvme.NVMeCLIResolution()
			assert.Equal(t, "default", res.Source)
			assert.Empty(t, res.ConfiguredPath)
			assert.Equal(t, []string{"/sbin/nvme", "/usr/sbin/nvme"}, fs.calls)
		})
	}
}

func TestNewNVMeDefaultResolutionOrder(t *testing.T) {
	fs := newFakeFS(map[string]os.FileMode{"/usr/local/sbin/nvme": modeExecutable})
	installFS(t, fs)

	nvme := NewNVMe(nil)

	assert.Equal(t, "/usr/local/sbin/nvme", nvme.NVMeCommand)
	assert.Equal(t, []string{"/sbin/nvme", "/usr/sbin/nvme", "/usr/local/sbin/nvme"}, fs.calls)
	res := nvme.NVMeCLIResolution()
	assert.Equal(t, "default", res.Source)
	assert.Equal(t, []string{"/sbin/nvme", "/usr/sbin/nvme", "/usr/local/sbin/nvme"}, res.PathsChecked)
}

func TestNewNVMeFirstDefaultKeepsPriority(t *testing.T) {
	fs := newFakeFS(map[string]os.FileMode{
		"/sbin/nvme":           modeExecutable,
		"/usr/sbin/nvme":       modeExecutable,
		"/usr/local/sbin/nvme": modeExecutable,
	})
	installFS(t, fs)

	nvme := NewNVMe(nil)

	assert.Equal(t, "/sbin/nvme", nvme.NVMeCommand)
	assert.Equal(t, []string{"/sbin/nvme"}, fs.calls)
}

func TestNewNVMeNoValidPathIsUnavailable(t *testing.T) {
	tests := []struct {
		name        string
		opts        map[string]string
		wantChecked []string
	}{
		{
			"no configured path",
			nil,
			[]string{"/sbin/nvme", "/usr/sbin/nvme", "/usr/local/sbin/nvme"},
		},
		{
			"configured path missing",
			map[string]string{NVMeCLIBinaryPath: "/opt/nvme-cli/nvme"},
			[]string{"/opt/nvme-cli/nvme", "/sbin/nvme", "/usr/sbin/nvme", "/usr/local/sbin/nvme"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeFS(nil)
			installFS(t, fs)

			nvme := NewNVMe(tc.opts)

			assert.NotNil(t, nvme)
			assert.Empty(t, nvme.NVMeCommand)
			res := nvme.NVMeCLIResolution()
			assert.Empty(t, res.ResolvedPath)
			assert.Empty(t, res.Source)
			assert.ErrorIs(t, res.Err, ErrNVMeCLIUnavailable)
			assert.False(t, res.HardRejected)
			assert.Equal(t, tc.wantChecked, res.PathsChecked)
			assert.Equal(t, tc.wantChecked, fs.calls)
		})
	}
}

// recordedCommand captures one nvme-cli invocation made through the command hooks.
type recordedCommand struct {
	argv        []string
	hasDeadline bool
	deadline    time.Time
}

type commandRecorder struct {
	commands []recordedCommand
	out      []byte
	err      error
}

// installCommandRecorder replaces getCommand and getCommandContext with recorders.
func installCommandRecorder(t *testing.T, out []byte, err error) *commandRecorder {
	t.Helper()
	rec := &commandRecorder{out: out, err: err}
	origCommand, origCommandContext := getCommand, getCommandContext
	getCommand = func(name string, args ...string) command {
		rec.commands = append(rec.commands, recordedCommand{argv: append([]string{name}, args...)})
		return &mockCommand{out: rec.out, outErr: rec.err}
	}
	getCommandContext = func(ctx context.Context, name string, args ...string) command {
		deadline, ok := ctx.Deadline()
		rec.commands = append(rec.commands, recordedCommand{argv: append([]string{name}, args...), hasDeadline: ok, deadline: deadline})
		return &mockCommand{out: rec.out, outErr: rec.err}
	}
	t.Cleanup(func() { getCommand, getCommandContext = origCommand, origCommandContext })
	return rec
}

func (rec *commandRecorder) argvs() [][]string {
	var all [][]string
	for _, c := range rec.commands {
		all = append(all, c.argv)
	}
	return all
}

// nvmeCLIOperations returns one invocation per public nvme-cli backed method.
func nvmeCLIOperations(nvme *NVMe) []struct {
	name string
	run  func() error
} {
	target := NVMeTarget{Portal: "1.1.1.1", TargetNqn: "nqn.1988-11.com.mock:00:a1", HostAdr: "nn-0x1:pn-0x1"}
	return []struct {
		name string
		run  func() error
	}{
		{"discover tcp", func() error { _, err := nvme.DiscoverNVMeTCPTargets("1.1.1.1", false); return err }},
		{"discover tcp context", func() error {
			_, err := nvme.DiscoverNVMeTCPTargetsContext(context.Background(), "1.1.1.1", false)
			return err
		}},
		{"discover fc", func() error { _, err := nvme.DiscoverNVMeFCTargets("nn-0x2:pn-0x2", false); return err }},
		{"connect tcp", func() error { return nvme.NVMeTCPConnect(target, false) }},
		{"connect fc", func() error { return nvme.NVMeFCConnect(target, false) }},
		{"disconnect", func() error { return nvme.NVMeDisconnect(target) }},
		{"list", func() error { _, err := nvme.ListNVMeDeviceAndNamespace(); return err }},
		{"list-ns", func() error {
			_, err := nvme.ListNVMeNamespaceID([]DevicePathAndNamespace{{DevicePath: "/dev/nvme0n1", Namespace: "1"}})
			return err
		}},
		{"id-ns", func() error { _, _, err := nvme.GetNVMeDeviceData("/dev/nvme0n1"); return err }},
		{"list-subsys", func() error { _, err := nvme.GetSessions(); return err }},
		{"ns-rescan", func() error { return nvme.DeviceRescan("/dev/nvme0") }},
	}
}

func TestNewNVMeConfiguredPathHardRejection(t *testing.T) {
	tests := []struct {
		name       string
		chroot     string
		configured string
		wantErr    error
		wantText   string
	}{
		{
			"relative path", "", "bin/nvme",
			ErrNVMeCLIPathNotAbsolute, "Configured nvme-cli path must be an absolute path (starting with /)",
		},
		{
			"path traversal component", "", "/../../etc/passwd",
			ErrNVMeCLIPathTraversal, "Configured nvme-cli path contains path traversal component (..)",
		},
		{
			"traversal inside chroot", "/noderoot", "/opt/../sbin/nvme",
			ErrNVMeCLIPathTraversal, "Configured nvme-cli path contains path traversal component (..)",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeFS(map[string]os.FileMode{
				"/sbin/nvme":          modeExecutable,
				"/noderoot/sbin/nvme": modeExecutable,
			})
			installFS(t, fs)
			rec := installCommandRecorder(t, nil, nil)

			nvme := NewNVMe(map[string]string{NVMeCLIBinaryPath: tc.configured, ChrootDirectory: tc.chroot})

			assert.Empty(t, nvme.NVMeCommand)
			assert.Empty(t, fs.calls, "hard rejection must not touch the filesystem or fall back to defaults")
			res := nvme.NVMeCLIResolution()
			assert.True(t, res.HardRejected)
			assert.ErrorIs(t, res.Err, tc.wantErr)
			assert.EqualError(t, res.Err, tc.wantText)
			assert.Empty(t, res.ResolvedPath)
			assert.Empty(t, res.Source)
			assert.Equal(t, []string{tc.configured}, res.PathsChecked)

			for _, op := range nvmeCLIOperations(nvme) {
				err := op.run()
				assert.ErrorIs(t, err, tc.wantErr, op.name)
				assert.EqualError(t, err, "NVMe operations unavailable: "+tc.wantText, op.name)
			}
			assert.Empty(t, rec.commands, "no nvme-cli command may run after a hard rejection")
		})
	}
}

func TestNewNVMeConfiguredPathNormalization(t *testing.T) {
	fs := newFakeFS(map[string]os.FileMode{"/usr/sbin/nvme": modeExecutable})
	installFS(t, fs)

	nvme := NewNVMe(map[string]string{NVMeCLIBinaryPath: "/usr//sbin//nvme/"})

	assert.Equal(t, "/usr/sbin/nvme", nvme.NVMeCommand)
	res := nvme.NVMeCLIResolution()
	assert.Equal(t, "/usr/sbin/nvme", res.ConfiguredPath)
	assert.Equal(t, "configured", res.Source)
	assert.Equal(t, []string{"/usr/sbin/nvme"}, fs.calls)
}

func TestNewNVMeConfiguredPathSoftFailureFallsBack(t *testing.T) {
	tests := []struct {
		name  string
		setup func(fs *fakeFS)
	}{
		{"not found", func(_ *fakeFS) {}},
		{"symlink to executable", func(fs *fakeFS) { fs.symlink("/opt/nvme", modeExecutable) }},
		{"directory", func(fs *fakeFS) { fs.lstatModes["/opt/nvme"] = modeDirectory }},
		{"not executable", func(fs *fakeFS) { fs.lstatModes["/opt/nvme"] = modeNotExecutable }},
		{"stat error", func(fs *fakeFS) { fs.errs["/opt/nvme"] = os.ErrPermission }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeFS(map[string]os.FileMode{"/usr/sbin/nvme": modeExecutable})
			tc.setup(fs)
			installFS(t, fs)

			nvme := NewNVMe(map[string]string{NVMeCLIBinaryPath: "/opt/nvme"})

			assert.Equal(t, "/usr/sbin/nvme", nvme.NVMeCommand)
			res := nvme.NVMeCLIResolution()
			assert.Equal(t, "default", res.Source)
			assert.False(t, res.HardRejected)
			assert.NoError(t, res.Err)
			assert.Equal(t, []string{"/opt/nvme", "/sbin/nvme", "/usr/sbin/nvme"}, fs.calls)
		})
	}
}

func TestNewNVMeDefaultPathValidation(t *testing.T) {
	tests := []struct {
		name  string
		setup func(fs *fakeFS)
		want  string
	}{
		{"symlinked default to executable still resolves", func(fs *fakeFS) { fs.symlink("/sbin/nvme", modeExecutable) }, "/sbin/nvme"},
		{"symlinked default to directory is rejected", func(fs *fakeFS) { fs.symlink("/sbin/nvme", modeDirectory) }, "/usr/sbin/nvme"},
		{"default directory is rejected", func(fs *fakeFS) { fs.statModes["/sbin/nvme"] = modeDirectory }, "/usr/sbin/nvme"},
		{"non-executable default is rejected", func(fs *fakeFS) { fs.statModes["/sbin/nvme"] = modeNotExecutable }, "/usr/sbin/nvme"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeFS(map[string]os.FileMode{"/usr/sbin/nvme": modeExecutable})
			tc.setup(fs)
			installFS(t, fs)

			nvme := NewNVMe(nil)

			assert.Equal(t, tc.want, nvme.NVMeCommand)
			assert.Equal(t, "default", nvme.NVMeCLIResolution().Source)
		})
	}
}

func TestNewNVMeChrootPrefixHandling(t *testing.T) {
	tests := []struct {
		name       string
		chroot     string
		configured string
		entries    map[string]os.FileMode
		wantCmd    string
		wantCalls  []string
	}{
		{
			"configured path checked under chroot", "/noderoot", "/opt/nvme",
			map[string]os.FileMode{"/noderoot/opt/nvme": modeExecutable, "/opt/nvme": modeExecutable},
			"/opt/nvme", []string{"/noderoot/opt/nvme"},
		},
		{
			"chroot with trailing separator", "/noderoot/", "/opt/nvme",
			map[string]os.FileMode{"/noderoot/opt/nvme": modeExecutable},
			"/opt/nvme", []string{"/noderoot/opt/nvme"},
		},
		{
			"configured path missing under chroot falls back to chrooted defaults", "/noderoot", "/opt/nvme",
			map[string]os.FileMode{"/opt/nvme": modeExecutable, "/noderoot/usr/local/sbin/nvme": modeExecutable},
			"/usr/local/sbin/nvme",
			[]string{"/noderoot/opt/nvme", "/noderoot/sbin/nvme", "/noderoot/usr/sbin/nvme", "/noderoot/usr/local/sbin/nvme"},
		},
		{
			"root chroot behaves as no chroot", "/", "/opt/nvme",
			map[string]os.FileMode{"/opt/nvme": modeExecutable},
			"/opt/nvme", []string{"/opt/nvme"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeFS(tc.entries)
			installFS(t, fs)

			nvme := NewNVMe(map[string]string{NVMeCLIBinaryPath: tc.configured, ChrootDirectory: tc.chroot})

			assert.Equal(t, tc.wantCmd, nvme.NVMeCommand)
			assert.Equal(t, tc.wantCalls, fs.calls)
		})
	}
}

func TestNewNVMeConfiguredPathIntermediateSymlinkCannotEscapeChroot(t *testing.T) {
	fs := newFakeFS(map[string]os.FileMode{
		"/noderoot/opt/nvme":  modeExecutable,
		"/noderoot/sbin/nvme": modeExecutable,
	})
	installFS(t, fs)

	originalEval := evalSymlinksPath
	evalSymlinksPath = func(path string) (string, error) {
		switch path {
		case "/noderoot/opt":
			return "/outside", nil
		case "/noderoot":
			return path, nil
		default:
			return path, nil
		}
	}
	t.Cleanup(func() { evalSymlinksPath = originalEval })

	nvme := NewNVMe(map[string]string{
		NVMeCLIBinaryPath: "/opt/nvme",
		ChrootDirectory:   "/noderoot",
	})

	assert.Equal(t, "/sbin/nvme", nvme.NVMeCommand)
	res := nvme.NVMeCLIResolution()
	assert.Equal(t, []string{"/opt/nvme", "/sbin/nvme"}, res.PathsChecked)
	assert.Equal(t, "default", res.Source)
	assert.False(t, res.HardRejected)
}

func TestNewNVMERejectsConfiguredPathWhenSymlinkCanonicalizationFails(t *testing.T) {
	fs := newFakeFS(map[string]os.FileMode{
		"/noderoot/opt/nvme":  modeExecutable,
		"/noderoot/sbin/nvme": modeExecutable,
	})
	installFS(t, fs)

	originalEval := evalSymlinksPath
	evalSymlinksPath = func(string) (string, error) {
		return "", errors.New("canonicalization failed")
	}
	t.Cleanup(func() { evalSymlinksPath = originalEval })

	nvme := NewNVMe(map[string]string{
		NVMeCLIBinaryPath: "/opt/nvme",
		ChrootDirectory:   "/noderoot",
	})

	assert.Equal(t, "/sbin/nvme", nvme.NVMeCommand)
	assert.Equal(t, "default", nvme.NVMeCLIResolution().Source)
}

func TestNVMeCLIValidationErrorsAreDistinct(t *testing.T) {
	assert.False(t, errors.Is(ErrNVMeCLIPathNotAbsolute, ErrNVMeCLIUnavailable))
	assert.False(t, errors.Is(ErrNVMeCLIPathTraversal, ErrNVMeCLIPathChrootEscape))
}

// captureLogs redirects csmlog to an in-memory JSON sink for the duration of the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	originalFormat := os.Getenv("CSI_LOG_FORMAT")
	if originalFormat == "" {
		originalFormat = "json"
	}
	csmlog.SetFormat("json")
	csmlog.SetOutput(buf)
	t.Cleanup(func() {
		csmlog.SetFormat(originalFormat)
		csmlog.SetOutput(os.Stderr)
	})
	return buf
}

func logEntries(t *testing.T, buf *bytes.Buffer) []map[string]interface{} {
	t.Helper()
	var entries []map[string]interface{}
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		entry := map[string]interface{}{}
		assert.NoError(t, json.Unmarshal([]byte(line), &entry), line)
		entries = append(entries, entry)
	}
	return entries
}

// candidateEntries returns the per-candidate resolution entries in emission order.
func candidateEntries(t *testing.T, buf *bytes.Buffer) []map[string]interface{} {
	var out []map[string]interface{}
	for _, e := range logEntries(t, buf) {
		if _, ok := e["rejection_reason"]; ok {
			out = append(out, e)
		}
	}
	return out
}

// finalEntry returns the resolution summary entry.
func finalEntry(t *testing.T, buf *bytes.Buffer) map[string]interface{} {
	for _, e := range logEntries(t, buf) {
		if _, ok := e["paths_checked"]; ok {
			return e
		}
	}
	t.Fatalf("no final resolution entry in logs: %s", buf.String())
	return nil
}

func TestNewNVMeIdentityCheck(t *testing.T) {
	tests := []struct {
		name     string
		chroot   string
		fsPath   string
		wantArgv []string
	}{
		{"without chroot", "", "/sbin/nvme", []string{"/sbin/nvme", "version"}},
		{"with chroot", "/noderoot", "/noderoot/sbin/nvme", []string{"chroot", "/noderoot", "/sbin/nvme", "version"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			installFS(t, newFakeFS(map[string]os.FileMode{tc.fsPath: modeExecutable}))
			rec := installCommandRecorder(t, []byte("nvme version 2.11\n"), nil)
			logs := captureLogs(t)
			start := time.Now()

			nvme := NewNVMe(map[string]string{ChrootDirectory: tc.chroot})

			assert.Equal(t, "/sbin/nvme", nvme.NVMeCommand)
			if assert.Equal(t, [][]string{tc.wantArgv}, rec.argvs()) {
				assert.True(t, rec.commands[0].hasDeadline, "identity check must run with a timeout")
				assert.WithinDuration(t, start.Add(5*time.Second), rec.commands[0].deadline, time.Second)
			}
			var found bool
			for _, e := range logEntries(t, logs) {
				if e["msg"] == "nvme-cli identity check succeeded" {
					found = true
					assert.Equal(t, "info", e["level"])
					assert.Equal(t, "nvme version 2.11", e["version"])
					assert.Equal(t, "/sbin/nvme", e["path"])
				}
			}
			assert.True(t, found, logs.String())
		})
	}
}

func TestNewNVMeIdentityCheckFailureIsNonBlocking(t *testing.T) {
	installFS(t, newFakeFS(map[string]os.FileMode{"/sbin/nvme": modeExecutable}))
	rec := installCommandRecorder(t, []byte("[]"), errors.New("exit status 1"))
	logs := captureLogs(t)

	nvme := NewNVMe(nil)

	assert.Equal(t, "/sbin/nvme", nvme.NVMeCommand)
	res := nvme.NVMeCLIResolution()
	assert.NoError(t, res.Err)
	assert.Equal(t, "default", res.Source)
	var found bool
	for _, e := range logEntries(t, logs) {
		if e["msg"] == "nvme-cli identity check failed for /sbin/nvme: exit status 1" {
			found = true
			assert.Equal(t, "warn", e["level"])
		}
	}
	assert.True(t, found, logs.String())

	rec.err = nil
	assert.NoError(t, nvme.DeviceRescan("/dev/nvme0"), "operations must still run after a failed identity check")
}

func TestNewNVMeNoIdentityCheckWhenUnavailable(t *testing.T) {
	installFS(t, newFakeFS(nil))
	rec := installCommandRecorder(t, nil, nil)

	NewNVMe(nil)
	NewNVMe(map[string]string{NVMeCLIBinaryPath: "relative/nvme"})

	assert.Empty(t, rec.commands)
}

func TestNVMeCLIOperationsUseResolvedBinary(t *testing.T) {
	origFCHostPath := fcHostPath
	fcHostPath = "testdata/fc_host/host*"
	t.Cleanup(func() { fcHostPath = origFCHostPath })

	wantSubcommand := map[string]string{
		"discover tcp": "discover", "discover tcp context": "discover", "discover fc": "discover",
		"connect tcp": "connect", "connect fc": "connect", "disconnect": "disconnect",
		"list": "list", "list-ns": "list-ns", "id-ns": "id-ns", "list-subsys": "list-subsys", "ns-rescan": "ns-rescan",
	}
	tests := []struct {
		name       string
		chroot     string
		configured string
		fsPath     string
		wantPrefix []string
	}{
		{"configured without chroot", "", "/opt/nvme-cli/nvme", "/opt/nvme-cli/nvme", []string{"/opt/nvme-cli/nvme"}},
		{"configured with chroot", "/noderoot", "/opt/nvme-cli/nvme", "/noderoot/opt/nvme-cli/nvme", []string{"chroot", "/noderoot", "/opt/nvme-cli/nvme"}},
		{"default without chroot", "", "", "/usr/local/sbin/nvme", []string{"/usr/local/sbin/nvme"}},
		{"default with chroot", "/noderoot", "", "/noderoot/usr/local/sbin/nvme", []string{"chroot", "/noderoot", "/usr/local/sbin/nvme"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			installFS(t, newFakeFS(map[string]os.FileMode{tc.fsPath: modeExecutable}))
			rec := installCommandRecorder(t, []byte("[]"), nil)
			nvme := NewNVMe(map[string]string{NVMeCLIBinaryPath: tc.configured, ChrootDirectory: tc.chroot})

			for _, op := range nvmeCLIOperations(nvme) {
				rec.commands = nil
				_ = op.run()
				if !assert.NotEmpty(t, rec.commands, op.name) {
					continue
				}
				for _, argv := range rec.argvs() {
					assert.Equal(t, tc.wantPrefix, argv[:len(tc.wantPrefix)], op.name)
					assert.Equal(t, wantSubcommand[op.name], argv[len(tc.wantPrefix)], op.name)
					assert.NotContains(t, argv, "nvme", "%s must not invoke the literal executable name", op.name)
				}
			}
		})
	}
}

func TestNVMeCLIOperationsUnavailable(t *testing.T) {
	installFS(t, newFakeFS(nil))
	rec := installCommandRecorder(t, []byte("[]"), nil)
	nvme := NewNVMe(nil)

	for _, op := range nvmeCLIOperations(nvme) {
		err := op.run()
		assert.ErrorIs(t, err, ErrNVMeCLIUnavailable, op.name)
		assert.EqualError(t, err, "NVMe operations unavailable: nvme-cli binary not found at any path", op.name)
	}
	assert.Empty(t, rec.commands)
}

func TestNVMeCLIConfiguredPathNotInterpolatedIntoShell(t *testing.T) {
	const configured = "/opt/nvme;touch /tmp/pwned"
	installFS(t, newFakeFS(map[string]os.FileMode{configured: modeExecutable}))
	rec := installCommandRecorder(t, []byte("[]"), nil)
	nvme := NewNVMe(map[string]string{NVMeCLIBinaryPath: configured})

	assert.NoError(t, nvme.DeviceRescan("/dev/nvme0"))
	for _, argv := range rec.argvs() {
		assert.Equal(t, configured, argv[0], "configured path must be the executable argv[0], never a shell argument")
		assert.NotContains(t, []string{"sh", "bash", "/bin/sh", "-c"}, argv[0])
	}
}

func TestNVMeCLIResolutionTraceLogging(t *testing.T) {
	t.Run("configured path fails and default resolves", func(t *testing.T) {
		installFS(t, newFakeFS(map[string]os.FileMode{"/usr/sbin/nvme": modeExecutable}))
		installCommandRecorder(t, nil, nil)
		logs := captureLogs(t)

		NewNVMe(map[string]string{NVMeCLIBinaryPath: "/opt/nvme"})

		candidates := candidateEntries(t, logs)
		if assert.Len(t, candidates, 3, logs.String()) {
			assert.Equal(t, "error", candidates[0]["level"])
			assert.Equal(t, "Configured NVMe-CLI path /opt/nvme not found", candidates[0]["msg"])
			assert.Subset(t, candidates[0], map[string]interface{}{
				"path": "/opt/nvme", "source": "configured", "exists": false, "is_dir": false,
				"is_symlink": false, "executable": false, "rejection_reason": "not_found",
			})
			assert.Equal(t, "info", candidates[1]["level"])
			assert.Equal(t, "/sbin/nvme: not found", candidates[1]["msg"])
			assert.Subset(t, candidates[1], map[string]interface{}{
				"path": "/sbin/nvme", "source": "default", "exists": false, "is_dir": false,
				"executable": false, "rejection_reason": "not_found",
			})
			assert.Equal(t, false, candidates[1]["is_symlink"])
			assert.Equal(t, "info", candidates[2]["level"])
			assert.Equal(t, "/usr/sbin/nvme: found", candidates[2]["msg"])
			assert.Subset(t, candidates[2], map[string]interface{}{
				"path": "/usr/sbin/nvme", "source": "default", "exists": true, "is_dir": false,
				"executable": true, "rejection_reason": "",
			})
		}
		final := finalEntry(t, logs)
		assert.Equal(t, "info", final["level"])
		assert.Equal(t, "NVMe-CLI path: /usr/sbin/nvme (source: default)", final["msg"])
		assert.Equal(t, "/usr/sbin/nvme", final["resolved_path"])
		assert.Equal(t, "default", final["source"])
		assert.Equal(t, []interface{}{"/opt/nvme", "/sbin/nvme", "/usr/sbin/nvme"}, final["paths_checked"])
		assert.NotContains(t, final, "unavailable")
	})

	t.Run("configured path resolves", func(t *testing.T) {
		installFS(t, newFakeFS(map[string]os.FileMode{"/noderoot/opt/nvme": modeExecutable}))
		installCommandRecorder(t, nil, nil)
		logs := captureLogs(t)

		NewNVMe(map[string]string{NVMeCLIBinaryPath: "/opt/nvme", ChrootDirectory: "/noderoot"})

		candidates := candidateEntries(t, logs)
		if assert.Len(t, candidates, 1) {
			assert.Equal(t, "info", candidates[0]["level"])
			assert.Equal(t, "/opt/nvme: found, executable, not symlink", candidates[0]["msg"])
			assert.Equal(t, "/noderoot/opt/nvme", candidates[0]["chroot_path"])
			assert.Subset(t, candidates[0], map[string]interface{}{
				"path": "/opt/nvme", "source": "configured", "exists": true, "is_dir": false,
				"is_symlink": false, "executable": true, "rejection_reason": "",
			})
		}
		final := finalEntry(t, logs)
		assert.Equal(t, "NVMe-CLI path: /opt/nvme (source: configured)", final["msg"])
		assert.Equal(t, "configured", final["source"])
	})

	t.Run("configured soft rejections are logged at error", func(t *testing.T) {
		tests := []struct {
			reason string
			mode   os.FileMode
			msg    string
		}{
			{"symlink", modeSymlink, "Configured nvme-cli path /opt/nvme is a symlink; rejected for security"},
			{"directory", modeDirectory, "Configured nvme-cli path /opt/nvme is a directory, not a file"},
			{"not_executable", modeNotExecutable, "NVMe-CLI binary at /opt/nvme is not executable (permission denied)"},
		}
		for _, tc := range tests {
			fs := newFakeFS(map[string]os.FileMode{"/sbin/nvme": modeExecutable})
			fs.lstatModes["/opt/nvme"] = tc.mode
			installFS(t, fs)
			installCommandRecorder(t, nil, nil)
			logs := captureLogs(t)

			NewNVMe(map[string]string{NVMeCLIBinaryPath: "/opt/nvme"})

			candidates := candidateEntries(t, logs)
			if assert.NotEmpty(t, candidates, tc.reason) {
				assert.Equal(t, "error", candidates[0]["level"], tc.reason)
				assert.Equal(t, tc.reason, candidates[0]["rejection_reason"])
				assert.Equal(t, tc.msg, candidates[0]["msg"])
			}
		}
	})

	t.Run("no binary found", func(t *testing.T) {
		installFS(t, newFakeFS(nil))
		logs := captureLogs(t)

		NewNVMe(map[string]string{NVMeCLIBinaryPath: "/opt/nvme"})

		assert.Len(t, candidateEntries(t, logs), 4)
		final := finalEntry(t, logs)
		assert.Equal(t, "error", final["level"])
		assert.Equal(t, true, final["unavailable"])
		assert.Equal(t, []interface{}{"/opt/nvme", "/sbin/nvme", "/usr/sbin/nvme", "/usr/local/sbin/nvme"}, final["paths_checked"])
		assert.NotContains(t, final, "resolved_path")
		assert.Equal(t, "NVMe-CLI binary not found at any path", final["msg"])
	})

	t.Run("hard rejection", func(t *testing.T) {
		installFS(t, newFakeFS(nil))
		logs := captureLogs(t)

		NewNVMe(map[string]string{NVMeCLIBinaryPath: "bin/nvme"})

		candidates := candidateEntries(t, logs)
		if assert.Len(t, candidates, 1) {
			assert.Equal(t, "error", candidates[0]["level"])
			assert.Equal(t, "not_absolute", candidates[0]["rejection_reason"])
			assert.Equal(t, "configured", candidates[0]["source"])
			assert.Equal(t, ErrNVMeCLIPathNotAbsolute.Error(), candidates[0]["msg"])
		}
		final := finalEntry(t, logs)
		assert.Equal(t, "error", final["level"])
		assert.Equal(t, true, final["unavailable"])
		assert.Equal(t, []interface{}{"bin/nvme"}, final["paths_checked"])
		assert.Equal(t, "NVMe-CLI configured path rejected", final["msg"])
	})
}
