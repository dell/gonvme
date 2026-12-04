/*
 *
 * Copyright © 2022-2026 Dell Inc. or its subsidiaries. All Rights Reserved.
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
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dell/csmlog"
)

const (
	// ChrootDirectory allows the nvme commands to be run within a chrooted path, helpful for containerized services
	ChrootDirectory = "chrootDirectory"

	// NVMePort - port number
	NVMePort = "4420"

	// NVMeNoObjsFoundExitCode exit code indicates that no records/targets/sessions/portals
	// found to execute operation on
	NVMeNoObjsFoundExitCode = 21

	// NVMeCLIBinaryPath is the option key for an absolute nvme-cli binary path that is
	// checked before the default locations
	NVMeCLIBinaryPath = "nvmecli_binary_path"
)

var (
	// ErrNVMeCLIUnavailable is returned by nvme-cli operations when no valid binary was resolved
	ErrNVMeCLIUnavailable = errors.New("NVMe operations unavailable: nvme-cli binary not found at any path")

	// ErrNVMeCLIPathNotAbsolute rejects a configured nvme-cli path that does not start with "/"
	ErrNVMeCLIPathNotAbsolute = errors.New("Configured nvme-cli path must be an absolute path (starting with /)")

	// ErrNVMeCLIPathTraversal rejects a configured nvme-cli path containing a ".." component
	ErrNVMeCLIPathTraversal = errors.New("Configured nvme-cli path contains path traversal component (..)")

	// ErrNVMeCLIPathChrootEscape rejects a configured nvme-cli path that leaves the chroot root
	ErrNVMeCLIPathChrootEscape = errors.New("Configured nvme-cli path escapes chroot root after canonicalization")
)

// NVMeCLIResolution describes the outcome of nvme-cli binary path resolution
type NVMeCLIResolution struct {
	// ResolvedPath is the unprefixed binary path used for execution; empty when unavailable
	ResolvedPath string
	// Source is "configured" or "default"; empty when unavailable
	Source string
	// ConfiguredPath is the normalized configured path; empty when not configured
	ConfiguredPath string
	// PathsChecked lists the unprefixed candidates in the order they were evaluated
	PathsChecked []string
	// Err is nil when a binary was resolved, ErrNVMeCLIUnavailable when none was found,
	// or the configured-path validation error when HardRejected is true
	Err error
	// HardRejected reports that the configured path failed a security validation and
	// default paths were not tried
	HardRejected bool
}

var statPath = os.Stat

var lstatPath = os.Lstat

var evalSymlinksPath = filepath.EvalSymlinks

var (
	fcHostPath = "/sys/class/fc_host/host*"

	// DefaultInitiatorNameFile is the default file which contains the initiator nqn
	DefaultInitiatorNameFile = "/etc/nvme/hostnqn"

	// DefaultHostIDFile is the default file which contains the NVMe host ID
	DefaultHostIDFile = "/etc/nvme/hostid"
)

type command interface {
	Output() ([]byte, error)
	Start() error
	Wait() error
	StderrPipe() (io.ReadCloser, error)
}

var getCommand = func(name string, arg ...string) command {
	return exec.Command(name, arg...)
}

var getCommandContext = func(ctx context.Context, name string, arg ...string) command {
	return exec.CommandContext(ctx, name, arg...)
}

var getPaths = func() []string {
	return []string{"/sbin/nvme", "/usr/sbin/nvme", "/usr/local/sbin/nvme"}
}

const (
	nvmeCLISourceConfigured = "configured"
	nvmeCLISourceDefault    = "default"
)

// NVMe provides many nvme-specific functions
type NVMe struct {
	NVMeType
	sessionParser NVMeSessionParser
	NVMeCommand   string
	resolution    NVMeCLIResolution
}

// NVMeCLIResolution returns the nvme-cli binary path resolution outcome
func (nvme *NVMe) NVMeCLIResolution() NVMeCLIResolution {
	res := nvme.resolution
	res.PathsChecked = append([]string(nil), nvme.resolution.PathsChecked...)
	return res
}

// NewNVMe - returns a new NVMe client
func NewNVMe(opts map[string]string) *NVMe {
	nvme := NVMe{
		NVMeType: NVMeType{
			mock:    false,
			options: opts,
		},
	}
	nvme.sessionParser = &sessionParser{}
	nvme.resolveNVMeCLI()
	return &nvme
}

// resolveNVMeCLI selects the nvme-cli binary: the configured path first, then the defaults.
func (nvme *NVMe) resolveNVMeCLI() {
	res := &nvme.resolution
	type candidate struct{ path, source string }
	var candidates []candidate
	if configured := strings.TrimSpace(nvme.options[NVMeCLIBinaryPath]); configured != "" {
		normalized, err := nvme.validateConfiguredNVMeCLIPath(configured)
		if err != nil {
			res.ConfiguredPath = configured
			res.PathsChecked = []string{configured}
			res.Err = err
			res.HardRejected = true
			csmlog.WithFields(csmlog.Fields{
				"path":             configured,
				"source":           nvmeCLISourceConfigured,
				"rejection_reason": nvmeCLIRejectionReason(err),
			}).Error(err.Error())
			nvme.logNVMeCLIUnavailable()
			return
		}
		res.ConfiguredPath = normalized
		candidates = append(candidates, candidate{normalized, nvmeCLISourceConfigured})
	}
	for _, p := range getPaths() {
		candidates = append(candidates, candidate{p, nvmeCLISourceDefault})
	}

	for _, c := range candidates {
		res.PathsChecked = append(res.PathsChecked, c.path)
		check := nvme.checkNVMeCLICandidate(c.path, c.source)
		nvme.logNVMeCLICandidate(c.path, c.source, check)
		if check.reason == "" {
			nvme.NVMeCommand = c.path
			res.ResolvedPath = c.path
			res.Source = c.source
			csmlog.WithFields(csmlog.Fields{
				"resolved_path": c.path,
				"source":        c.source,
				"paths_checked": res.PathsChecked,
			}).Infof("NVMe-CLI path: %s (source: %s)", c.path, c.source)
			nvme.checkNVMeCLIIdentity()
			return
		}
	}
	res.Err = ErrNVMeCLIUnavailable
	nvme.logNVMeCLIUnavailable()
}

// nvmeCLIIdentityCheckTimeout bounds the startup "nvme version" check.
const nvmeCLIIdentityCheckTimeout = 5 * time.Second

// checkNVMeCLIIdentity runs "<path> version" as a warning-only sanity check.
func (nvme *NVMe) checkNVMeCLIIdentity() {
	ctx, cancel := context.WithTimeout(context.Background(), nvmeCLIIdentityCheckTimeout)
	defer cancel()
	exe := nvme.buildNVMeCommand([]string{nvme.NVMeCommand, "version"})
	out, err := getCommandContext(ctx, exe[0], exe[1:]...).Output() // #nosec G204
	if err != nil {
		csmlog.WithFields(csmlog.Fields{
			"path":  nvme.NVMeCommand,
			"error": err.Error(),
		}).Warnf("nvme-cli identity check failed for %s: %v", nvme.NVMeCommand, err)
		return
	}
	csmlog.WithFields(csmlog.Fields{
		"path":    nvme.NVMeCommand,
		"version": strings.TrimSpace(string(out)),
	}).Info("nvme-cli identity check succeeded")
}

func (nvme *NVMe) logNVMeCLIUnavailable() {
	message := "NVMe-CLI binary not found at any path"
	if nvme.resolution.HardRejected {
		message = "NVMe-CLI configured path rejected"
	}
	csmlog.WithFields(csmlog.Fields{
		"unavailable":   true,
		"paths_checked": nvme.resolution.PathsChecked,
		"error":         nvme.resolution.Err.Error(),
	}).Error(message)
}

// logNVMeCLICandidate emits the single structured trace entry for one checked candidate.
func (nvme *NVMe) logNVMeCLICandidate(candidate, source string, check nvmeCLICandidateCheck) {
	configured := source == nvmeCLISourceConfigured
	fields := csmlog.Fields{
		"path":             candidate,
		"source":           source,
		"exists":           check.exists,
		"is_dir":           check.isDir,
		"is_symlink":       check.isSymlink,
		"executable":       check.executable,
		"rejection_reason": check.reason,
	}
	if nvme.getChrootDirectory() != "/" {
		fields["chroot_path"] = check.fsPath
	}
	if check.statErr != nil {
		fields["error"] = check.statErr.Error()
	}
	log := csmlog.WithFields(fields)

	switch check.reason {
	case "":
		if configured {
			log.Infof("%s: found, executable, not symlink", candidate)
		} else {
			log.Infof("%s: found", candidate)
		}
	case "not_found":
		if configured {
			log.Errorf("Configured NVMe-CLI path %s not found", candidate)
		} else {
			log.Infof("%s: not found", candidate)
		}
	case "symlink":
		log.Errorf("Configured nvme-cli path %s is a symlink; rejected for security", candidate)
	case "directory":
		if configured {
			log.Errorf("Configured nvme-cli path %s is a directory, not a file", candidate)
		} else {
			log.Errorf("%s: is a directory, not an executable", candidate)
		}
	case "not_executable":
		log.Errorf("NVMe-CLI binary at %s is not executable (permission denied)", candidate)
	case "chroot_escape":
		log.Errorf("Configured NVMe-CLI path %s resolves outside the chroot", candidate)
	default:
		log.Errorf("Unable to access NVMe-CLI path %s", candidate)
	}
}

// nvmeCLIRejectionReason maps a hard-rejection validation error to its log reason.
func nvmeCLIRejectionReason(err error) string {
	switch {
	case errors.Is(err, ErrNVMeCLIPathNotAbsolute):
		return "not_absolute"
	case errors.Is(err, ErrNVMeCLIPathChrootEscape):
		return "chroot_escape"
	default:
		return "traversal"
	}
}

// validateConfiguredNVMeCLIPath enforces the security rules for a configured path and
// returns it normalized. Errors are hard rejections: default paths must not be tried.
func (nvme *NVMe) validateConfiguredNVMeCLIPath(configured string) (string, error) {
	if !strings.HasPrefix(configured, "/") {
		return "", ErrNVMeCLIPathNotAbsolute
	}
	// Check for path traversal components before chroot escape to match ER scenario
	for _, part := range strings.Split(configured, "/") {
		if part == ".." {
			return "", ErrNVMeCLIPathTraversal
		}
	}
	if chroot := nvme.getChrootDirectory(); chroot != "/" {
		root := filepath.Clean(chroot)
		if full := filepath.Clean(chroot + "/" + configured); full != root && !strings.HasPrefix(full, root+"/") {
			return "", ErrNVMeCLIPathChrootEscape
		}
	}
	return filepath.Clean(configured), nil
}

// nvmeCLICandidateCheck is the filesystem verdict for one nvme-cli candidate path.
type nvmeCLICandidateCheck struct {
	fsPath     string
	exists     bool
	isDir      bool
	isSymlink  bool
	executable bool
	statErr    error
	// reason is empty when the candidate is usable, otherwise a short rejection reason
	reason string
}

// checkNVMeCLICandidate inspects candidate under the chroot. Configured paths use lstat so
// symlinks can be rejected; default paths keep symlink-following stat semantics.
func (nvme *NVMe) checkNVMeCLICandidate(candidate, source string) nvmeCLICandidateCheck {
	configured := source == nvmeCLISourceConfigured
	check := nvmeCLICandidateCheck{fsPath: filepath.Join(nvme.getChrootDirectory(), candidate)}
	stat := statPath
	if configured {
		stat = lstatPath
	}
	info, err := stat(check.fsPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		check.reason = "not_found"
	case err != nil:
		check.statErr = err
		check.reason = "stat_error"
	default:
		check.exists = true
		check.isSymlink = info.Mode()&os.ModeSymlink != 0
		check.isDir = info.IsDir()
		check.executable = info.Mode().Perm()&0o111 != 0
		if configured && checkParentPathEscapesChroot(nvme, check.fsPath) {
			check.reason = "chroot_escape"
			return check
		}
		switch {
		case configured && check.isSymlink:
			check.reason = "symlink"
		case check.isDir:
			check.reason = "directory"
		case !check.executable:
			check.reason = "not_executable"
		}
	}
	return check
}

// checkParentPathEscapesChroot resolves configured-path parent directories before accepting
// the candidate. This prevents an intermediate symlink from redirecting the configured path
// outside the chroot.
func checkParentPathEscapesChroot(nvme *NVMe, fsPath string) bool {
	parent, err := evalSymlinksPath(filepath.Dir(fsPath))
	if err != nil {
		return true
	}
	root, err := evalSymlinksPath(filepath.Clean(nvme.getChrootDirectory()))
	if err != nil {
		return true
	}
	relative, err := filepath.Rel(root, parent)
	return err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// nvmeCLIUnavailableError returns nil when an nvme-cli binary was resolved, otherwise the
// error every nvme-cli backed operation must return.
func (nvme *NVMe) nvmeCLIUnavailableError() error {
	if nvme.NVMeCommand != "" {
		return nil
	}
	if nvme.resolution.HardRejected {
		return fmt.Errorf("NVMe operations unavailable: %w", nvme.resolution.Err)
	}
	return ErrNVMeCLIUnavailable
}

func (nvme *NVMe) getChrootDirectory() string {
	s := nvme.options[ChrootDirectory]
	if s == "" {
		s = "/"
	}
	return s
}

func (nvme *NVMe) buildNVMeCommand(cmd []string) []string {
	if nvme.getChrootDirectory() == "/" {
		return cmd
	}
	command := []string{"chroot", nvme.getChrootDirectory()}
	command = append(command, cmd...)
	return command
}

func (nvme *NVMe) getFCHostInfo() ([]FCHBAInfo, error) {
	match, err := filepath.Glob(fcHostPath)
	if err != nil {
		csmlog.WithFields(csmlog.Fields{
			"error": err,
		}).Error("Error gathering fc hosts")
		return []FCHBAInfo{}, err
	}
	if len(match) == 0 {
		csmlog.Error("The fc_host path doesn't exist")
		return []FCHBAInfo{}, err
	}

	var FCHostsInfo []FCHBAInfo
	for _, m := range match {

		var FCHostInfo FCHBAInfo
		portNamePath := path.Join(m, "port_name")
		data, err := os.ReadFile(filepath.Clean(portNamePath))
		if err != nil {
			csmlog.WithFields(csmlog.Fields{
				"match": match,
				"error": err.Error(),
			}).Error("failed to read port_name file")
			continue
		}
		FCHostInfo.PortName = strings.TrimSpace(string(data))

		nodeNamePath := path.Join(m, "node_name")
		data, err = os.ReadFile(filepath.Clean(nodeNamePath))
		if err != nil {
			csmlog.WithFields(csmlog.Fields{
				"match": match,
				"error": err.Error(),
			}).Error("failed to read node_name file")
			continue
		}
		FCHostInfo.NodeName = strings.TrimSpace(string(data))
		FCHostsInfo = append(FCHostsInfo, FCHostInfo)
	}

	if len(FCHostsInfo) == 0 {
		return []FCHBAInfo{}, err
	}
	return FCHostsInfo, nil
}

// DiscoverNVMeTCPTargets runs nvme discovery and returns a list of NVMeTCP targets.
func (nvme *NVMe) DiscoverNVMeTCPTargets(address string, login bool) ([]NVMeTarget, error) {
	return nvme.discoverNVMeTCPTargets(address, login)
}

// DiscoverNVMeTCPTargetsContext runs nvme discovery and stops the command when ctx is canceled.
func (nvme *NVMe) DiscoverNVMeTCPTargetsContext(ctx context.Context, address string, login bool) ([]NVMeTarget, error) {
	return nvme.discoverNVMeTCPTargetsContext(ctx, address, login)
}

func (nvme *NVMe) discoverNVMeTCPTargets(address string, login bool) ([]NVMeTarget, error) {
	return nvme.discoverNVMeTCPTargetsWithCommand(context.Background(), address, login,
		func(_ context.Context, name string, args ...string) command { return getCommand(name, args...) })
}

func (nvme *NVMe) discoverNVMeTCPTargetsContext(ctx context.Context, address string, login bool) ([]NVMeTarget, error) {
	return nvme.discoverNVMeTCPTargetsWithCommand(ctx, address, login, getCommandContext)
}

func (nvme *NVMe) discoverNVMeTCPTargetsWithCommand(ctx context.Context, address string, login bool, commandFactory func(context.Context, string, ...string) command) ([]NVMeTarget, error) {
	if err := nvme.nvmeCLIUnavailableError(); err != nil {
		return []NVMeTarget{}, err
	}
	// TODO: add injection check on address
	// nvme discovery is done via nvme cli
	// nvme discover -t tcp -a <NVMe interface IP> -s <port>
	exe := nvme.buildNVMeCommand([]string{nvme.NVMeCommand, "discover", "-t", "tcp", "-a", address, "-s", NVMePort})
	cmd := commandFactory(ctx, exe[0], exe[1:]...) // #nosec G204

	out, err := cmd.Output()
	if err != nil {
		csmlog.WithFields(csmlog.Fields{
			"address": address,
			"error":   err,
		}).Error("Error discovering NVMeTCP targets")
		return []NVMeTarget{}, err
	}

	targets := make([]NVMeTarget, 0)
	nvmeTarget := NVMeTarget{}
	entryCount := 0
	skipIteration := false

	for _, line := range strings.Split(string(out), "\n") {
		// Output should look like:

		// Discovery Log Number of Records 2, Generation counter 2
		// =====Discovery Log Entry 0======
		// trtype:  fc
		// adrfam:  fibre-channel
		// subtype: nvme subsystem
		// treq:    not specified
		// portid:  0
		// trsvcid: none
		// subnqn:  nqn.1111-11.com.dell:powerstore:00:a1a1a1a111a1111a111a
		// traddr:  nn-0x11aaa111a1111a11:aa-0x11aaa11111111a11
		//
		// =====Discovery Log Entry 1======
		// trtype:  tcp
		// adrfam:  ipv4
		// subtype: nvme subsystem
		// treq:    not specified
		// portid:  2304
		// trsvcid: 4420
		// subnqn:  nqn.1111-11.com.dell:powerstore:00:a1a1a1a111a1111a111a
		// traddr:  1.1.1.1
		// sectype: none

		tokens := strings.Fields(line)
		if len(tokens) < 2 {
			continue
		}
		key := tokens[0]
		value := strings.Join(tokens[1:], " ")
		switch key {

		case "=====Discovery":
			// add to array
			if entryCount != 0 && !skipIteration {
				targets = append(targets, nvmeTarget)
			}
			nvmeTarget = NVMeTarget{}
			skipIteration = false
			entryCount++
			continue

		case "trtype:":
			nvmeTarget.TargetType = value
			if value != NVMeTransportTypeTCP {
				skipIteration = true
			}
			break

		case "traddr:":
			nvmeTarget.Portal = value
			break

		case "subnqn:":
			nvmeTarget.TargetNqn = value
			break

		case "adrfam:":
			nvmeTarget.AdrFam = value
			break

		case "subtype:":
			nvmeTarget.SubType = value
			break

		case "treq:":
			nvmeTarget.Treq = value
			break

		case "portid:":
			nvmeTarget.PortID = value
			break

		case "trsvcid:":
			nvmeTarget.TrsvcID = value
			break

		case "sectype:":
			nvmeTarget.SecType = value
			break

		default:

		}
	}
	if !skipIteration && nvmeTarget.TargetNqn != "" {
		targets = append(targets, nvmeTarget)
	}

	// TODO: Add optional login
	// log into the target if asked
	if login {
		for _, t := range targets {
			err = nvme.NVMeTCPConnect(t, false)
			if err != nil {
				csmlog.WithFields(csmlog.Fields{
					"error": err,
				}).Error("Error during NVMeTCP connect")
			}
		}
	}

	return targets, nil
}

// DiscoverNVMeFCTargets - runs nvme discovery and returns a list of NVMeFC targets.
func (nvme *NVMe) DiscoverNVMeFCTargets(targetAddress string, login bool) ([]NVMeTarget, error) {
	return nvme.discoverNVMeFCTargets(targetAddress, login)
}

func (nvme *NVMe) discoverNVMeFCTargets(targetAddress string, login bool) ([]NVMeTarget, error) {
	// TODO: add injection check on address
	// nvme discovery is done via nvme cli
	// nvme discover -t fc -a traddr -w host_traddr
	// where traddr = nn-<Target_WWNN>:pn-<Target_WWPN> and host_traddr = nn-<Initiator_WWNN>:pn-<Initiator_WWPN>
	if err := nvme.nvmeCLIUnavailableError(); err != nil {
		return []NVMeTarget{}, err
	}

	var out []byte
	FCHostsInfo, err := nvme.getFCHostInfo()
	if err != nil || len(FCHostsInfo) == 0 {
		csmlog.WithFields(csmlog.Fields{
			"error": err,
		}).Error("Error gathering NVMe/FC Hosts on the host side")
		return []NVMeTarget{}, err
	}

	targets := make([]NVMeTarget, 0)
	for _, FCHostInfo := range FCHostsInfo {

		// host_traddr = nn-<Initiator_WWNN>:pn-<Initiator_WWPN>
		initiatorAddress := strings.Replace(fmt.Sprintf("nn-%s:pn-%s", FCHostInfo.NodeName, FCHostInfo.PortName), "\n", "", -1)
		exe := nvme.buildNVMeCommand([]string{nvme.NVMeCommand, "discover", "-t", "fc", "-a", targetAddress, "-w", initiatorAddress})
		cmd := getCommand(exe[0], exe[1:]...) // #nosec G204

		out, err = cmd.Output()
		if err != nil {
			continue
		}

		nvmeTarget := NVMeTarget{}
		entryCount := 0
		skipIteration := false

		for _, line := range strings.Split(string(out), "\n") {

			// Output should look like:

			// Discovery Log Number of Records 2, Generation counter 2
			// =====Discovery Log Entry 0======
			// trtype:  fc
			// adrfam:  fibre-channel
			// subtype: nvme subsystem
			// treq:    not specified
			// portid:  0
			// trsvcid: none
			// subnqn:  nqn.1111-11.com.dell:powerstore:00:a1a1a1a111a1111a111a
			// traddr:  nn-0x11aaa111a1111a11:aa-0x11aaa11111111a11
			//
			// =====Discovery Log Entry 1======
			// trtype:  tcp
			// adrfam:  ipv4
			// subtype: nvme subsystem
			// treq:    not specified
			// portid:  2304
			// trsvcid: 4420
			// subnqn:  nqn.1111-11.com.dell:powerstore:00:a1a1a1a111a1111a111a
			// traddr:  1.1.1.1
			// sectype: none

			tokens := strings.Fields(line)
			if len(tokens) < 2 {
				continue
			}
			key := tokens[0]
			value := strings.Join(tokens[1:], "")
			switch key {

			case "=====Discovery":
				// add to array
				if entryCount != 0 && !skipIteration && nvmeTarget.Portal == targetAddress {
					targets = append(targets, nvmeTarget)
				}
				nvmeTarget = NVMeTarget{}
				nvmeTarget.HostAdr = initiatorAddress
				skipIteration = false
				entryCount++
				continue

			case "trtype:":
				nvmeTarget.TargetType = value
				if value != NVMeTransportTypeFC {
					skipIteration = true
				}
				break

			case "traddr:":
				nvmeTarget.Portal = value
				break

			case "subnqn:":
				nvmeTarget.TargetNqn = value
				break

			case "adrfam:":
				nvmeTarget.AdrFam = value
				break

			case "subtype:":
				nvmeTarget.SubType = value
				break

			case "treq:":
				nvmeTarget.Treq = value
				break

			case "portid:":
				nvmeTarget.PortID = value
				break

			case "trsvcid:":
				nvmeTarget.TrsvcID = value
				break

			case "sectype:":
				nvmeTarget.SecType = value
				break

			}
		}
		if !skipIteration && nvmeTarget.TargetNqn != "" && nvmeTarget.Portal == targetAddress {
			targets = append(targets, nvmeTarget)
		}
	}

	if len(targets) == 0 {
		csmlog.WithFields(csmlog.Fields{
			"error": err,
		}).Error("Error discovering NVMe/FC targets")
		return []NVMeTarget{}, err
	}

	// TODO: Add optional login
	// log into the target if asked
	if login {
		for _, t := range targets {
			err = nvme.NVMeFCConnect(t, false)
			if err != nil {
				csmlog.WithFields(csmlog.Fields{
					"error": err,
				}).Error("Error during NVMeFC connect")
			}
		}
	}

	return targets, nil
}

// GetInitiators returns a list of initiators on the local system.
func (nvme *NVMe) GetInitiators(filename string) ([]string, error) {
	return nvme.getInitiators(filename)
}

// GetHostID returns the NVMe host ID from the local system.
func (nvme *NVMe) GetHostID() (string, error) {
	return nvme.getHostID()
}

func (nvme *NVMe) getInitiators(filename string) ([]string, error) {
	// a slice of filename, which might exist and define the nvme initiators
	initiatorConfig := []string{}
	nqns := []string{}

	if filename == "" {
		// add default filename(s) here
		// /etc/nvme/hostnqn is the proper file for CentOS, RedHat, Sles, Ubuntu
		if nvme.getChrootDirectory() != "/" {
			initiatorConfig = append(initiatorConfig, nvme.getChrootDirectory()+"/"+DefaultInitiatorNameFile)
		} else {
			initiatorConfig = append(initiatorConfig, DefaultInitiatorNameFile)
		}
	} else {
		initiatorConfig = append(initiatorConfig, filename)
	}

	var err error
	// for each initiatior config file
	for _, init := range initiatorConfig {
		// make sure the file exists
		_, err = os.Stat(init)
		if err != nil {
			continue
		}

		// get the contents of the initiator config file
		out, err := os.ReadFile(filepath.Clean(init))
		if err != nil {
			csmlog.WithFields(csmlog.Fields{
				"error": err,
			}).Error("Error gathering initiator names")
		}
		lines := strings.Split(string(out), "\n")

		for _, line := range lines {
			if line != "" {
				nqns = append(nqns, line)
			}
		}
	}

	if len(nqns) == 0 {
		return nqns, err
	}

	return nqns, nil
}

func (nvme *NVMe) getHostID() (string, error) {
	// /etc/nvme/hostid is the proper file for CentOS, RedHat, Sles, Ubuntu
	hostIDFile := filepath.Clean(nvme.getChrootDirectory() + "/" + DefaultHostIDFile)

	// Check if file exists
	_, err := os.Stat(hostIDFile)
	if err != nil {
		return "", fmt.Errorf("NVMe host ID file %s does not exist: %v", hostIDFile, err)
	}

	// Read the file contents
	out, err := os.ReadFile(hostIDFile)
	if err != nil {
		return "", fmt.Errorf("error reading NVMe host ID file %s: %v", hostIDFile, err)
	}

	// Get first non-empty line
	lines := strings.Split(string(out), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			return line, nil
		}
	}

	return "", fmt.Errorf("NVMe host ID file %s is empty", hostIDFile)
}

// NVMeTCPConnect will attempt to connect into a given NVMeTCP target
func (nvme *NVMe) NVMeTCPConnect(target NVMeTarget, duplicateConnect bool) error {
	return nvme.nvmeTCPConnect(target, duplicateConnect)
}

func (nvme *NVMe) nvmeTCPConnect(target NVMeTarget, duplicateConnect bool) error {
	// nvme connect is done via the nvme cli
	// nvme connect -t tcp -n <target NQN> -a <NVMe interface IP> -s 4420
	// D allows duplicate connections between same transport host and subsystem port
	if err := nvme.nvmeCLIUnavailableError(); err != nil {
		return err
	}
	var exe []string
	if duplicateConnect {
		exe = nvme.buildNVMeCommand([]string{nvme.NVMeCommand, "connect", "-t", "tcp", "-n", target.TargetNqn, "-a", target.Portal, "-s", NVMePort, "--ctrl-loss-tmo=-1", "-D"})
	} else {
		exe = nvme.buildNVMeCommand([]string{nvme.NVMeCommand, "connect", "-t", "tcp", "-n", target.TargetNqn, "-a", target.Portal, "-s", NVMePort, "--ctrl-loss-tmo=-1"})
	}
	cmd := getCommand(exe[0], exe[1:]...) // #nosec G204
	var Output string
	stderr, _ := cmd.StderrPipe()
	err := cmd.Start()
	if err != nil {
		return fmt.Errorf("starting nvme connect %s at %s: %v", target.TargetNqn, target.Portal, err)
	}

	scanner := bufio.NewScanner(stderr)
	for scanner.Scan() {
		Output = scanner.Text()
	}
	csmlog.Debugf("connect output: %s", Output)
	err = cmd.Wait()

	// NVMEAlreadyConnected contains output holder for nvme connect
	// TODO previous version of nvme lib contained a typo (connnected)
	NVMEAlreadyConnected := regexp.MustCompile(`already con+nected`)
	if err != nil {
		if exiterr, ok := err.(*exec.ExitError); ok {
			// nvme connect exited with an exit code != 0
			nvmeConnectResult := -1
			nvmeConnectResult = exiterr.ExitCode()

			if nvmeConnectResult == 114 || nvmeConnectResult == 70 {
				// session already exists
				// do not treat this as a failure
				// this is applicable if nvme cli version 1.16 or below
				if Output == "Failed to write to /dev/nvme-fabrics: Operation already in progress" || Output == "" {
					csmlog.WithFields(csmlog.Fields{
						"target_nqn": target.TargetNqn,
						"portal":     target.Portal,
					}).Info("NVMe connection already exists")
					err = nil
				} else {
					msg := fmt.Sprintf("error connecting to nvme target %s at %s: %v: %s", target.TargetNqn, target.Portal, err, Output)
					csmlog.WithFields(csmlog.Fields{
						"error": msg,
					}).Error("error connecting to nvme target")
					return fmt.Errorf("%s", msg)
				}
			} else if nvmeConnectResult == 1 && NVMEAlreadyConnected.MatchString(Output) {
				// session already exists
				// this is applicable if nvme cli version is 2.0 and above
				csmlog.WithFields(csmlog.Fields{
					"target_nqn": target.TargetNqn,
					"portal":     target.Portal,
				}).Info("NVMe connection already exists")
				err = nil
			} else {
				csmlog.WithFields(csmlog.Fields{
					"error": err.Error(),
				}).Error("nvme connect failure")
			}
		} else {
			csmlog.WithFields(csmlog.Fields{
				"target_nqn": target.TargetNqn,
				"portal":     target.Portal,
				"error":      err,
			}).Error("Error during nvme connect")
		}

		if err != nil {
			msg := fmt.Sprintf("error connecting to nvme target %s at %s: %v: %s", target.TargetNqn, target.Portal, err, Output)
			csmlog.WithFields(csmlog.Fields{
				"error": msg,
			}).Error("error connecting to nvme target")
			return fmt.Errorf("%s", msg)
		}
	} else {
		csmlog.WithFields(csmlog.Fields{
			"target_nqn": target.TargetNqn,
		}).Info("nvme connect successful")
	}

	return nil
}

// NVMeFCConnect will attempt to connect into a given NVMeFC target
func (nvme *NVMe) NVMeFCConnect(target NVMeTarget, duplicateConnect bool) error {
	return nvme.nvmeFCConnect(target, duplicateConnect)
}

func (nvme *NVMe) nvmeFCConnect(target NVMeTarget, duplicateConnect bool) error {
	// nvme connect is done via the nvme cli
	// nvme connect -t fc -a traddr -w host_traddr -n target_nqn
	// where traddr = nn-<Target_WWNN>:pn-<Target_WWPN> and host_traddr = nn-<Initiator_WWNN>:pn-<Initiator_WWPN>
	// D allows duplicate connections between same transport host and subsystem port
	if err := nvme.nvmeCLIUnavailableError(); err != nil {
		return err
	}
	var exe []string
	if duplicateConnect {
		exe = nvme.buildNVMeCommand([]string{nvme.NVMeCommand, "connect", "-t", "fc", "-a", target.Portal, "-w", target.HostAdr, "-n", target.TargetNqn, "--ctrl-loss-tmo=-1", "-D"})
	} else {
		exe = nvme.buildNVMeCommand([]string{nvme.NVMeCommand, "connect", "-t", "fc", "-a", target.Portal, "-w", target.HostAdr, "-n", target.TargetNqn, "--ctrl-loss-tmo=-1"})
	}
	cmd := getCommand(exe[0], exe[1:]...) // #nosec G204
	var Output string
	stderr, _ := cmd.StderrPipe()
	err := cmd.Start()
	if err != nil {
		return fmt.Errorf("starting nvme connect %s at %s: %v", target.TargetNqn, target.Portal, err)
	}

	scanner := bufio.NewScanner(stderr)
	for scanner.Scan() {
		Output = scanner.Text()
	}
	err = cmd.Wait()

	// NVMEAlreadyConnected contains output holder for nvme connect
	// TODO previous version of nvme lib contained a typo (connnected)
	NVMEAlreadyConnected := regexp.MustCompile(`already con+nected`)
	if err != nil {
		if exiterr, ok := err.(*exec.ExitError); ok {
			// nvme connect exited with an exit code != 0
			nvmeConnectResult := -1
			if status, ok := exiterr.Sys().(syscall.WaitStatus); ok {
				nvmeConnectResult = status.ExitStatus()
			}
			if nvmeConnectResult == 114 || nvmeConnectResult == 70 {
				// session already exists
				// do not treat this as a failure
				// this is applicable if nvme cli version 1.16 or below
				if Output == "Failed to write to /dev/nvme-fabrics: Operation already in progress" || Output == "" {
					csmlog.WithFields(csmlog.Fields{
						"target_nqn": target.TargetNqn,
						"portal":     target.Portal,
					}).Info("NVMe connection already exists")
					err = nil
				} else {
					csmlog.WithFields(csmlog.Fields{
						"target_nqn": target.TargetNqn,
						"portal":     target.Portal,
						"error":      err,
					}).Error("Error during nvme connect")
					return err
				}
			} else if nvmeConnectResult == 1 && NVMEAlreadyConnected.MatchString(Output) {
				// session already exists
				// this is applicable if nvme cli version is 2.0 and above
				csmlog.WithFields(csmlog.Fields{
					"target_nqn": target.TargetNqn,
					"portal":     target.Portal,
				}).Info("NVMe connection already exists")
				err = nil
			} else {
				csmlog.WithFields(csmlog.Fields{
					"error": err,
				}).Error("NVMe/FC connect failure")
			}
		} else {
			csmlog.WithFields(csmlog.Fields{
				"target_nqn": target.TargetNqn,
				"portal":     target.Portal,
				"host_adr":   target.HostAdr,
				"error":      err,
			}).Error("Error during NVMe/FC connect")
		}

		if err != nil {
			csmlog.WithFields(csmlog.Fields{
				"target_nqn": target.TargetNqn,
				"portal":     target.Portal,
				"host_adr":   target.HostAdr,
				"error":      err,
			}).Error("Error during NVMe/FC connect")
			return err
		}
	} else {
		csmlog.WithFields(csmlog.Fields{
			"target_nqn": target.TargetNqn,
		}).Info("NVMe/FC connect successful")
	}

	return nil
}

// NVMeDisconnect will attempt to disconnect from a given nvme target
func (nvme *NVMe) NVMeDisconnect(target NVMeTarget) error {
	return nvme.nvmeDisconnect(target)
}

func (nvme *NVMe) nvmeDisconnect(target NVMeTarget) error {
	// nvme disconnect is done via the nvme cli
	// nvme disconnect -n <target NQN>
	if err := nvme.nvmeCLIUnavailableError(); err != nil {
		return err
	}
	exe := nvme.buildNVMeCommand([]string{nvme.NVMeCommand, "disconnect", "-n", target.TargetNqn})
	cmd := getCommand(exe[0], exe[1:]...) // #nosec G204

	_, err := cmd.Output()

	if err != nil {
		csmlog.WithFields(csmlog.Fields{
			"target_nqn": target.TargetNqn,
			"portal":     target.Portal,
			"error":      err,
		}).Error("Error during NVMe disconnect")
	} else {
		csmlog.WithFields(csmlog.Fields{
			"target_nqn": target.TargetNqn,
		}).Info("nvme disconnect successful")
	}

	return err
}

// ListNVMeDeviceAndNamespace returns the NVMe device paths and namespace of each of the NVMe device.
func (nvme *NVMe) ListNVMeDeviceAndNamespace() ([]DevicePathAndNamespace, error) {
	if err := nvme.nvmeCLIUnavailableError(); err != nil {
		return []DevicePathAndNamespace{}, err
	}
	exe := nvme.buildNVMeCommand([]string{nvme.NVMeCommand, "list", "-o", "json"})
	cmd := getCommand(exe[0], exe[1:]...) // #nosec G204

	output, err := cmd.Output()
	if err != nil {
		return []DevicePathAndNamespace{}, err
	}

	type NvmeResult struct {
		Devices []interface{}
	}

	var nvmeResult NvmeResult
	err = json.Unmarshal(output, &nvmeResult)
	if err != nil {
		csmlog.WithFields(csmlog.Fields{
			"error":  err,
			"output": output,
		}).Error("Could not unmarshal nvme list output")
		return []DevicePathAndNamespace{}, err
	}

	var result []DevicePathAndNamespace
	for _, unknownDevice := range nvmeResult.Devices {
		// This format appears in nvme-cli 2.11. In this format the Namespace
		// field has the device ID and the NSID is the namespace ID.
		// See the UT for the different formats.
		//
		//
		// {
		// 	"Devices":[
		// 		{
		// 		"HostNQN":"nqn.2014-08.org.nvmexpress:uuid:a66f1c42-4bce-a619-9c59-9ae6ac2ccb8a",
		// 		"HostID":"a2d57d74-a198-4e6b-aa78-97af9cd00f31",
		// 		"Subsystems":[
		//          ...
		// 			"Namespaces":[
		// 				{
		// 				"NameSpace":"nvme0n1",
		// 				"Generic":"ng0n1",
		// 				"NSID":293,
		// 				"UsedBytes":620130304,
		// 				"MaximumLBA":6291456,
		// 				"PhysicalSize":3221225472,
		// 				"SectorSize":512
		// 				}
		// 			]
		// 			}
		// 		]
		// 		}
		// 	]
		// }
		subsystems, hasSubsystems := unknownDevice.(map[string]interface{})["Subsystems"].([]interface{})
		if hasSubsystems {
			for _, subsystem := range subsystems {
				subsystem := subsystem.(map[string]interface{})
				namespaces, hasNamespaces := subsystem["Namespaces"].([]interface{})
				if hasNamespaces {
					for _, namespace := range namespaces {
						namespace := namespace.(map[string]interface{})
						ns, hasNs := namespace["NameSpace"].(string)
						nsid, hasNsid := namespace["NSID"].(float64)

						if hasNs && hasNsid {
							devicePath := ns
							if !strings.HasPrefix(ns, "/dev/") {
								devicePath = "/dev/" + ns
							}
							pathAndNameSpace := DevicePathAndNamespace{
								Namespace:  strconv.FormatFloat(nsid, 'f', -1, 64),
								DevicePath: devicePath,
							}
							result = append(result, pathAndNameSpace)
						}
					}
				}
			}
		} else {
			// Releases prior to nvme-cli 2.11 use NameSpace and DevicePath.
			// {
			// 	"Devices" : [
			// 	  {
			// 		"NameSpace" : 9217,
			// 		"DevicePath" : "/dev/nvme0n1",
			// 		"Firmware" : "2.1.0.0",
			// 		"Index" : 0,
			// 		"ModelNumber" : "dellemc",
			// 		"SerialNumber" : "FP08RZ2",
			// 		"UsedBytes" : 0,
			// 		"MaximumLBA" : 10485760,
			// 		"PhysicalSize" : 5368709120,
			// 		"SectorSize" : 512
			// 	  }
			//  ]
			device := unknownDevice.(map[string]interface{})
			nameSpace, hasNameSpace := device["NameSpace"].(float64)
			devicePath, hasDevice := device["DevicePath"].(string)

			if hasNameSpace && hasDevice {
				pathAndNameSpace := DevicePathAndNamespace{
					Namespace:  strconv.FormatFloat(nameSpace, 'f', -1, 64),
					DevicePath: devicePath,
				}
				result = append(result, pathAndNameSpace)
			}
		}
	}

	return result, nil
}

// ListNVMeNamespaceID returns the namespace IDs for each NVME device path
func (nvme *NVMe) ListNVMeNamespaceID(NVMeDeviceAndNamespace []DevicePathAndNamespace) (map[DevicePathAndNamespace][]string, error) {
	/* ListNVMeNamespaceID Output
	{devicePath namespace} [namespaceId1 namespaceId2]
	{/dev/nvme0n1 54} [0x36 0x37]
	{/dev/nvme0n2 55} [0x36 0x37]
	{/dev/nvme1n1 54} [0x36 0x37]
	{/dev/nvme1n2 55} [0x36 0x37]
	*/
	if err := nvme.nvmeCLIUnavailableError(); err != nil {
		return map[DevicePathAndNamespace][]string{}, err
	}
	namespaceIDs := make(map[DevicePathAndNamespace][]string)

	var err error
	for _, devicePathAndNamespace := range NVMeDeviceAndNamespace {

		devicePath := devicePathAndNamespace.DevicePath

		exe := nvme.buildNVMeCommand([]string{nvme.NVMeCommand, "list-ns", devicePath})
		/* nvme list-ns /dev/nvme0n1
		[   0]:0x2401
		[   1]:0x2406
		*/
		cmd := getCommand(exe[0], exe[1:]...) // #nosec G204
		output, err := cmd.Output()
		if err != nil {
			continue
		}

		str := string(output)
		lines := strings.Split(str, "\n")

		var namespaceDevice []string
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if line != "" {
				if len(strings.Split(line, ":")) >= 2 {
					nsDevice := strings.Split(line, ":")[1]
					namespaceDevice = append(namespaceDevice, nsDevice)
				}
			}
		}
		namespaceIDs[devicePathAndNamespace] = namespaceDevice
	}

	if len(namespaceIDs) == 0 {
		return map[DevicePathAndNamespace][]string{}, err
	}

	return namespaceIDs, nil
}

// GetNVMeDeviceData returns the information (nguid and namespace) of an NVME device path
func (nvme *NVMe) GetNVMeDeviceData(path string) (string, string, error) {
	if err := nvme.nvmeCLIUnavailableError(); err != nil {
		return "", "", err
	}
	var nguid string
	var namespace string

	exe := nvme.buildNVMeCommand([]string{nvme.NVMeCommand, "id-ns", path})
	cmd := getCommand(exe[0], exe[1:]...) // #nosec G204

	/*
		nvme id-ns /dev/nvme3n1 0x95
		NVME Identify Namespace 149:
		nsze    : 0x1000000
		ncap    : 0x1000000
		nuse    : 0x223b8
		nsfeat  : 0xb
		nlbaf   : 0
		flbas   : 0
		mc      : 0
		dpc     : 0
		dps     : 0
		nmic    : 0x1
		rescap  : 0xff
		fpi     : 0
		dlfeat  : 9
		nawun   : 2047
		nawupf  : 2047
		nacwu   : 0
		nabsn   : 2047
		nabo    : 0
		nabspf  : 2047
		noiob   : 0
		nvmcap  : 0
		mssrl   : 0
		mcl     : 0
		msrc    : 0
		anagrpid: 2
		nsattr  : 0
		nvmsetid: 0
		endgid  : 0
		nguid   : 507911ecda65a2498ccf0968009a5d07
		eui64   : 0000000000000000
		lbaf  0 : ms:0   lbads:9  rp:0 (in use)
	*/

	output, err := cmd.Output()
	if err != nil {
		return "", "", err
	}
	str := string(output)
	lines := strings.Split(str, "\n")

	for _, line := range lines {
		if strings.HasPrefix(line, "nguid") {
			if len(strings.Split(line, ":")) >= 2 {
				nguid = strings.TrimSpace(strings.Split(line, ":")[1])
			}
		}
		if strings.HasPrefix(line, "NVME Identify Namespace") {
			if len(strings.Fields(line)) >= 4 {
				namespace = strings.ReplaceAll(strings.TrimSpace(strings.Fields(line)[3]), ":", "")
			}
		}

		if nguid != "" && namespace != "" {
			return nguid, namespace, nil
		}
	}
	return nguid, namespace, err
}

// GetSessions queries information about  NVMe sessions
func (nvme *NVMe) GetSessions() ([]NVMESession, error) {
	if err := nvme.nvmeCLIUnavailableError(); err != nil {
		return []NVMESession{}, err
	}
	exe := nvme.buildNVMeCommand([]string{nvme.NVMeCommand, "list-subsys", "-o", "json"})
	cmd := getCommand(exe[0], exe[1:]...) // #nosec G204

	/*
		[
		  {
		    "HostNQN":"nqn.2014-08.org.nvmexpress:uuid:1a11111a-aa11-11aa-1111-a10aa1a11111",
		    "HostID":"1a11111a-aa11-11aa-1111-a11aa1a1111",
		    "Subsystems":[
		      {
		        "Name":"nvme-subsys0",
		        "NQN":"nqn.1988-11.com.dell:mock:00:1a1111a1111aA11111A",
		        "IOPolicy":"numa",
		        "Paths":[
		          {
		            "Name":"nvme3",
		            "Transport":"tcp",
		            "Address":"traddr=10.1.1.1,trsvcid=4420,src_addr=10.1.1.2",
		            "State":"live"
		          },
		          {
		            "Name":"nvme2",
		            "Transport":"tcp",
		            "Address":"traddr=10.1.1.2,trsvcid=4420,src_addr=10.1.1.2",
		            "State":"live"
		          },
		        ]
		      }
		    ]
		  }
		]
	*/

	output, err := cmd.Output()
	if err != nil {
		if isNoObjsExitCode(err) {
			return []NVMESession{}, nil
		}
		return []NVMESession{}, err
	}
	return nvme.sessionParser.Parse(output), nil
}

func isNoObjsExitCode(err error) bool {
	if err != nil {
		if exitError, ok := err.(*exec.ExitError); ok {
			return exitError.ExitCode() == NVMeNoObjsFoundExitCode
		}
	}
	return false
}

// DeviceRescan rescan the NVMe controller device
func (nvme *NVMe) DeviceRescan(device string) error {
	if err := nvme.nvmeCLIUnavailableError(); err != nil {
		return err
	}
	exe := nvme.buildNVMeCommand([]string{nvme.NVMeCommand, "ns-rescan", device})
	cmd := getCommand(exe[0], exe[1:]...) // #nosec G204
	_, err := cmd.Output()
	if err != nil {
		return err
	}
	return nil
}
